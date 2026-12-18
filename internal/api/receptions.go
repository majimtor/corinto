package api

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/netip"
	"net/url"
	"regexp"
	"time"

	"github.com/getkin/kin-openapi/openapi3"
	"github.com/getkin/kin-openapi/openapi3filter"
	"github.com/getkin/kin-openapi/routers"

	"github.com/majimtor/corinto/contract"
	"github.com/majimtor/corinto/internal/limits"
	"github.com/majimtor/corinto/internal/webhook"
)

// receiving is the identifier the contract gives to the operation that
// takes the messages of the webhook sources.
const receiving = "receiveConversion"

// receptionsPath is the path of that operation, up to the identifier of
// the source.
const receptionsPath = "/v1/receptions/"

// identifier is how the API writes the identifier of a source. A path that
// writes one any other way names no source: a source has one address, and
// one name in what counts the requests to it.
var identifier = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$`)

// What the log line of a reception says became of it, besides the outcomes
// of a reception that left a receipt, and the reasons that are of no
// receipt and of no count.
const (
	outcomeRefused        = string(webhook.Refused)
	reasonAddressLimited  = "address_rate_limited"
	reasonBodyNotReceived = "body_not_received"
)

// reception serves the one operation that no key opens: a webhook source
// reports a conversion in a message it signs. It takes the request as it
// arrives and checks it in the order in which the contract answers: the
// limits, the source, the size of the body and then the message itself,
// which the store of the receptions verifies, counts once and records.
//
// What is refused before its body is read costs no write: it is counted in
// memory. Two limits bound what costs a read. The requests to one source,
// signed or not, and the requests of one client address to sources that do
// not exist: past either, the answer is given without the database.
type reception struct {
	sources    *webhook.Sources
	receptions *webhook.Receptions
	unread     *webhook.Tally
	trusted    []netip.Prefix
	now        func() time.Time

	// What begin makes: the hash an address is counted under, the count of
	// the requests of each address to sources that do not exist, and the
	// count of the requests to each source.
	addresses *limits.Addresses
	strangers *limits.Limiter
	perSource *limits.Limiter
}

func (h *reception) begin(ctx context.Context) error {
	hashed, err := limits.NewAddresses()
	if err != nil {
		return err
	}
	h.addresses = hashed
	h.strangers = perMinute(limits.WebhookReceptionsToNoSourcePerMinute, h.now)
	h.perSource = perMinute(limits.WebhookReceptionsPerMinute, h.now)
	go h.strangers.Sweep(ctx)
	go h.perSource.Sweep(ctx)
	return nil
}

func (h *reception) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	said := noteOf(ctx)
	at := h.now()
	id := r.PathValue("source_id")

	// An address that has just asked too often for sources that do not
	// exist is refused before the database is asked about another, at the
	// endpoint of a source that exists too: otherwise the limit would only
	// count the guesses and still answer each one.
	client := h.addresses.Key(limits.ClientAddress(r, h.trusted))
	if wait := h.strangers.Wait(client); wait > 0 {
		said.outcome, said.reason = outcomeRefused, reasonAddressLimited
		tooMany(w, wait)
		return
	}
	if !identifier.MatchString(id) {
		h.noSuchSource(w, said, client, at)
		return
	}
	// Only a source that exists is counted, so one that is over its limit
	// is known to be one, and is answered without the database.
	if wait := h.perSource.Wait(id); wait > 0 {
		h.overItsLimit(w, said, id, at, wait)
		return
	}

	source, secrets, err := h.sources.Signing(ctx, id)
	switch {
	case errors.Is(err, webhook.ErrSourceNotFound):
		h.noSuchSource(w, said, client, at)
		return
	case errors.Is(err, webhook.ErrSourceDisabled):
		// A source that its workspace paused is not a guess: it takes
		// from the limit of the source and counts nothing against the
		// address, which may well be that of the system that reports.
		if wait := h.perSource.Take(id); wait > 0 {
			h.overItsLimit(w, said, id, at, wait)
			return
		}
		said.source, said.outcome, said.reason = id, outcomeRefused, string(webhook.UnreadSourceDisabled)
		h.unread.Add(webhook.UnreadSourceDisabled, id, at)
		answerNoSource(w)
		return
	case err != nil:
		// The database did not answer, or the secret of the source does
		// not open under the key of this process.
		fail(w, r, err)
		return
	}
	if wait := h.perSource.Take(source.ID); wait > 0 {
		h.overItsLimit(w, said, source.ID, at, wait)
		return
	}
	said.source = source.ID

	if r.ContentLength > limits.WebhookMaxBodyBytes {
		h.tooLarge(w, said, source.ID, at)
		return
	}
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, limits.WebhookMaxBodyBytes))
	var cut *http.MaxBytesError
	switch {
	case errors.As(err, &cut):
		// It declared no length, or less than it sent.
		h.tooLarge(w, said, source.ID, at)
		return
	case err != nil:
		// The body did not arrive whole: the connection broke, or it took
		// longer than the server waits. There is no message to verify.
		said.outcome, said.reason = outcomeRefused, reasonBodyNotReceived
		writeRejected(w, rejection{In: inBody, Field: "", Code: ReasonInvalid})
		return
	}

	became, err := h.receptions.Receive(ctx, source, secrets, r.Header, body)
	switch {
	case errors.Is(err, webhook.ErrSourceNotFound):
		// The source was deleted while its message was being taken.
		said.outcome, said.reason = outcomeRefused, string(webhook.UnreadSourceNotFound)
		h.unread.Add(webhook.UnreadSourceNotFound, "", at)
		answerNoSource(w)
	case err != nil:
		fail(w, r, err)
	default:
		answerReception(w, said, became)
	}
}

// noSuchSource answers a request to a source that does not exist, and
// counts it against the address it comes from.
func (h *reception) noSuchSource(w http.ResponseWriter, said *note, client string, at time.Time) {
	h.strangers.Take(client)
	said.outcome, said.reason = outcomeRefused, string(webhook.UnreadSourceNotFound)
	h.unread.Add(webhook.UnreadSourceNotFound, "", at)
	answerNoSource(w)
}

// overItsLimit answers a request to a source that has had as many as its
// minute allows.
func (h *reception) overItsLimit(w http.ResponseWriter, said *note, sourceID string, at time.Time, wait time.Duration) {
	said.source, said.outcome, said.reason = sourceID, outcomeRefused, string(webhook.UnreadRateLimited)
	h.unread.Add(webhook.UnreadRateLimited, sourceID, at)
	tooMany(w, wait)
}

// tooLarge answers a message whose body is over the limit.
func (h *reception) tooLarge(w http.ResponseWriter, said *note, sourceID string, at time.Time) {
	said.outcome, said.reason = outcomeRefused, string(webhook.UnreadBodyTooLarge)
	h.unread.Add(webhook.UnreadBodyTooLarge, sourceID, at)
	writeProblem(w, http.StatusRequestEntityTooLarge, CodePayloadTooLarge, "The body of a message has at most 64 kB.")
}

// answerNoSource is the one answer for a source that does not exist, a
// disabled one and one of a workspace that is blocked.
func answerNoSource(w http.ResponseWriter) {
	writeProblem(w, http.StatusNotFound, CodeNotFound, "The path names no source that takes messages.")
}

// answerReception answers a message by what became of it (PLAN.md section
// 6). An accepted one and a duplicate have no body: the answer says that
// the message was accepted and no more, not even whether it was counted
// for the link it names (docs/delivery-semantics.md, statement C1).
func answerReception(w http.ResponseWriter, said *note, became webhook.Reception) {
	said.outcome, said.reason = string(became.Outcome), string(became.Reason)
	switch {
	case became.Outcome == webhook.Accepted:
		w.WriteHeader(http.StatusAccepted)
	case became.Outcome == webhook.Duplicate:
		w.WriteHeader(http.StatusOK)
	case became.Reason == webhook.ReasonHeaders:
		writeProblem(w, http.StatusBadRequest, CodeWebhookHeadersInvalid,
			"The message needs the headers webhook-id, webhook-timestamp and webhook-signature, once each and well formed.")
	case became.Reason == webhook.ReasonSignature:
		writeProblem(w, http.StatusUnauthorized, CodeSignatureInvalid,
			"No signature of the message is valid for its identifier, its timestamp and its body.")
	case became.Reason == webhook.ReasonTimestamp:
		writeProblem(w, http.StatusUnauthorized, CodeTimestampOutOfTolerance,
			"The timestamp of the message is more than five minutes from the clock of the server.")
	default:
		writeRejections(w, http.StatusUnprocessableEntity, CodePayloadInvalid,
			"The payload of the message is not the event the contract describes.", payloadFaults(became.Cause))
	}
}

// payloadFaults says which values of a payload were rejected, from the
// error that refused it: the one of the reader of this package, which
// names them, or a rule of a conversion that the store keeps.
func payloadFaults(cause error) []rejection {
	var unread *unreadable
	if errors.As(cause, &unread) {
		return unread.faults
	}
	if value, broken := rejectedFor(cause); broken {
		return []rejection{value}
	}
	// A cause that names no value: the whole payload is what is wrong.
	return []rejection{{In: inBody, Field: "", Code: ReasonInvalid}}
}

// unreadable is the error of a payload that is not the event of the
// contract, with the values that were rejected. It says nothing else: the
// errors of the library repeat what was sent.
type unreadable struct {
	faults []rejection
}

func (u *unreadable) Error() string {
	return fmt.Sprintf("the payload does not match the contract in %d values", len(u.faults))
}

// ConversionReader returns what reads the body of a message that reports a
// conversion: the reader that the store of the receptions is built with.
// It checks the body against the schema that the contract gives to the
// operation, with the same validation as every other request, so that what
// a source is told about its payload is what the contract says. The body
// reaches it after the signature was verified.
func ConversionReader(ctx context.Context) (webhook.Reader, error) {
	document, err := contract.Load(ctx)
	if err != nil {
		return nil, err
	}
	//nolint:contextcheck // the reader outlives this context, which is of the start, and nothing in it waits
	return conversionReader(document)
}

func conversionReader(document *openapi3.T) (webhook.Reader, error) {
	route := routeTo(document, receiving)
	if route == nil || route.Operation.RequestBody == nil || route.Operation.RequestBody.Value == nil {
		return nil, fmt.Errorf("the contract has no operation %q that takes a body", receiving)
	}
	taken := route.Operation.RequestBody.Value
	const mediaType = "application/json"
	if described := taken.Content[mediaType]; len(taken.Content) != 1 || described == nil || described.Schema == nil {
		return nil, fmt.Errorf("the operation %q does not take one body, of %s and with a schema", receiving, mediaType)
	}
	options := validation()
	return func(body []byte) (webhook.Conversion, error) {
		// The library validates the body of a request, and reads it by the
		// media type the request declares. A message does not have to
		// declare one: what counts is the body its signature covers, and
		// it is read as the JSON the contract takes.
		request := &http.Request{
			Method: route.Method, URL: &url.URL{Path: route.Path},
			Header:        http.Header{"Content-Type": {mediaType}},
			Body:          io.NopCloser(bytes.NewReader(body)),
			ContentLength: int64(len(body)),
		}
		// Nothing here waits: the body is in memory and the schema is too.
		err := openapi3filter.ValidateRequestBody(context.Background(), &openapi3filter.RequestValidationInput{
			Request: request, Route: route, Options: options,
		}, taken)
		if err != nil {
			return webhook.Conversion{}, &unreadable{faults: rejections(err)}
		}
		return decodeConversion(body)
	}, nil
}

// decodeConversion reads what a payload that matches the schema reports.
// The library reads the first value of a body and stops there, so a body
// with anything after its event has passed: here it is not one event.
func decodeConversion(body []byte) (webhook.Conversion, error) {
	var message struct {
		Data struct {
			LinkID     string  `json:"link_id"`
			Kind       string  `json:"kind"`
			OccurredAt string  `json:"occurred_at"`
			Count      float64 `json:"count"`
		} `json:"data"`
	}
	if err := json.Unmarshal(body, &message); err != nil {
		return webhook.Conversion{}, &unreadable{faults: []rejection{{In: inBody, Field: "", Code: ReasonInvalid}}}
	}
	// The format of the schema admits a moment that is not one, such as a
	// thirtieth of February.
	occurred, err := time.Parse(time.RFC3339, message.Data.OccurredAt)
	if err != nil {
		return webhook.Conversion{}, &unreadable{faults: []rejection{{In: inBody, Field: "/data/occurred_at", Code: ReasonInvalid}}}
	}
	return webhook.Conversion{
		LinkID: message.Data.LinkID, Kind: message.Data.Kind, OccurredAt: occurred,
		// The schema takes a whole number between its bounds, which may be
		// written as 1.0 or as 1e0.
		Count: int(message.Data.Count),
	}, nil
}

// routeTo returns the route of an operation of a document, by its
// identifier.
func routeTo(document *openapi3.T, operationID string) *routers.Route {
	for path, item := range document.Paths.Map() {
		for method, operation := range item.Operations() {
			if operation.OperationID == operationID {
				return &routers.Route{Spec: document, Path: path, PathItem: item, Method: method, Operation: operation}
			}
		}
	}
	return nil
}

// receptionPath returns the path a source posts its messages to.
func receptionPath(sourceID string) string {
	return receptionsPath + sourceID
}

// servesSchema serves the schema of a webhook event, byte for byte as the
// binary embeds it.
func servesSchema(file string) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		schema, err := contract.Schema(file)
		if err != nil {
			// A file the binary was built with cannot be missing.
			panic(err)
		}
		w.Header().Set("Content-Type", "application/schema+json; charset=utf-8")
		w.WriteHeader(http.StatusOK)
		// A client that went away cannot be told so.
		_, _ = w.Write(schema)
	})
}
