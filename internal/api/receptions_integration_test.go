//go:build integration

package api

import (
	"bytes"
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/http/httptest"
	"slices"
	"strconv"
	"strings"
	"testing"
	"testing/iotest"
	"time"
	"uuid"

	"github.com/majimtor/corinto/contract/contracttest"
	"github.com/majimtor/corinto/internal/auth"
	"github.com/majimtor/corinto/internal/limits"
	"github.com/majimtor/corinto/internal/link"
	"github.com/majimtor/corinto/internal/webhook"
)

// outpost is what a test of the reception stands on: a workspace with a
// link and a source, on a stage whose clock the test moves.
type outpost struct {
	*stage
	owner  string
	link   string
	source webhook.Source
	secret webhook.Secret
}

// The moment the clock of an outpost starts at.
var outpostStart = time.Date(2026, 11, 12, 10, 0, 0, 0, time.UTC)

func newOutpost(t *testing.T) *outpost {
	t.Helper()
	o := &outpost{stage: newStageAt(t, &clock{now: outpostStart})}
	o.owner = o.workspace(t, link.WorkspaceDraft{})
	o.link = o.linkOf(t, o.owner)
	o.source, o.secret = o.newSourceOf(t, o.owner, "Checkout")
	return o
}

// linkOf creates a link of a workspace and returns its identifier.
func (s *stage) linkOf(t *testing.T, workspaceID string) string {
	t.Helper()
	return s.newLink(t, s.key(t, workspaceID, auth.ScopeLinksWrite), map[string]string{"destination": "https://example.com/pricing"}).ID
}

// newSourceOf creates a source of a workspace and returns it with the
// secret its messages are signed with.
func (s *stage) newSourceOf(t *testing.T, workspaceID, name string) (webhook.Source, webhook.Secret) {
	t.Helper()
	source, secret, err := s.sources.Create(t.Context(), workspaceID, name)
	if err != nil {
		t.Fatal(err)
	}
	return source, secret
}

// event returns the payload of a conversion of a kind for a link.
func event(linkID, kind string, occurredAt time.Time, count int) []byte {
	return fmt.Appendf(nil,
		`{"type":"conversion.reported.v1","timestamp":%q,"data":{"link_id":%q,"kind":%q,"occurred_at":%q,"count":%d}}`,
		occurredAt.Format(time.RFC3339), linkID, kind, occurredAt.Format(time.RFC3339), count)
}

// envelope returns the headers of a message as the holder of a secret
// sends it at a moment.
func envelope(secret webhook.Secret, id string, sent time.Time, body []byte) http.Header {
	headers := http.Header{}
	headers.Set(webhook.HeaderID, id)
	headers.Set(webhook.HeaderTimestamp, strconv.FormatInt(sent.Unix(), 10))
	headers.Set(webhook.HeaderSignature, webhook.Sign(secret, id, sent, body))
	return headers
}

// post sends a request to a path with the headers it is given and no
// others, through the client that checks every response against the
// contract.
func (s *stage) post(t *testing.T, path string, headers http.Header, body io.Reader) (received, []byte) {
	t.Helper()
	request, err := http.NewRequestWithContext(t.Context(), http.MethodPost, "http://api.example"+path, body)
	if err != nil {
		t.Fatal(err)
	}
	request.Header = headers.Clone()
	if request.Header == nil {
		request.Header = http.Header{}
	}
	address := s.address
	if address == "" {
		address = "203.0.113.7:40000"
	}
	response, err := contracttest.Over(t, from{s.handler, address}).Do(request)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = response.Body.Close() }()
	answered, err := io.ReadAll(response.Body)
	if err != nil {
		t.Fatal(err)
	}
	return received{response.StatusCode, response.Header}, answered
}

// fill sends a number of requests to a path straight to the server, and
// checks nothing of their answers but the status: they are the requests a
// test sends only to use up a limit. The client that checks an answer
// against the contract reads the contract for each one.
func (s *stage) fill(t *testing.T, path string, requests int, body []byte, want int) {
	t.Helper()
	address := s.address
	if address == "" {
		address = "203.0.113.7:40000"
	}
	for i := range requests {
		request := httptest.NewRequestWithContext(t.Context(), http.MethodPost, path, bytes.NewReader(body))
		request.RemoteAddr = address
		recorder := httptest.NewRecorder()
		s.handler.ServeHTTP(recorder, request)
		if recorder.Code != want {
			t.Fatalf("request %d of %d to %s = %d %s, want %d", i+1, requests, path, recorder.Code, recorder.Body, want)
		}
	}
}

// report sends a message of the source of the outpost, signed now.
func (o *outpost) report(t *testing.T, id string, body []byte) (received, []byte) {
	t.Helper()
	return o.post(t, receptionPath(o.source.ID), envelope(o.secret, id, o.moved.read(), body), bytes.NewReader(body))
}

// receipts returns how many receipts the database holds of each outcome
// and reason, written "outcome" or "refused/reason".
func (s *stage) receipts(t *testing.T) map[string]int {
	t.Helper()
	rows, err := s.pool.Query(t.Context(),
		`SELECT outcome || coalesce('/' || reason, ''), count(*) FROM webhook_receipts GROUP BY 1`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	found := make(map[string]int)
	for rows.Next() {
		var (
			name string
			n    int
		)
		if err := rows.Scan(&name, &n); err != nil {
			t.Fatal(err)
		}
		found[name] = n
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	return found
}

// conversions returns what is counted for a link, on every day and of
// every kind.
func (s *stage) conversions(t *testing.T, linkID string) int64 {
	t.Helper()
	var counted int64
	if err := s.pool.QueryRow(t.Context(),
		`SELECT coalesce(sum(conversions), 0) FROM conversion_daily WHERE link_id = $1::uuid`, linkID).Scan(&counted); err != nil {
		t.Fatal(err)
	}
	return counted
}

// unreadCounts writes what the tally of the stage holds, as a process that
// stops does, and returns the counts of the receptions refused before
// their body was read, written "source/reason" with nothing for no source.
func (s *stage) unreadCounts(t *testing.T) map[string]int64 {
	t.Helper()
	stopped, cancel := context.WithCancel(t.Context())
	cancel()
	s.unread.Run(stopped)
	rows, err := s.pool.Query(t.Context(),
		`SELECT coalesce(source_id::text, '') || '/' || reason, sum(receptions)::bigint FROM webhook_reception_counts GROUP BY 1`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	found := make(map[string]int64)
	for rows.Next() {
		var (
			name string
			n    int64
		)
		if err := rows.Scan(&name, &n); err != nil {
			t.Fatal(err)
		}
		found[name] = n
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	return found
}

// unknownLength hides the length of a body, so that it is sent without one.
type unknownLength struct{ io.Reader }

// The table of PLAN.md section 6: what a message is answered, row by row,
// and that a message that fails several checks is answered by the first.
// What each leaves is at the end: a receipt, a count or nothing.
func TestAMessageIsAnsweredByTheFirstCheckItFails(t *testing.T) {
	o := newOutpost(t)
	now := o.moved.read()
	path := receptionPath(o.source.ID)
	valid := func(kind string) []byte { return event(o.link, kind, now.Add(-time.Minute), 1) }
	padded := func(body []byte, size int) []byte {
		return append(body, bytes.Repeat([]byte{' '}, size-len(body))...)
	}

	disabled, disabledSecret := o.newSourceOf(t, o.owner, "Paused")
	if _, err := o.sources.Disable(t.Context(), o.owner, disabled.ID); err != nil {
		t.Fatal(err)
	}
	blockedOwner := o.workspace(t, link.WorkspaceDraft{Name: "Blocked"})
	blocked, blockedSecret := o.newSourceOf(t, blockedOwner, "Checkout")
	if _, err := o.pool.Exec(t.Context(), `UPDATE workspaces SET state = 'blocked' WHERE id = $1::uuid`, blockedOwner); err != nil {
		t.Fatal(err)
	}
	stranger, err := webhook.NewSecret(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	nobody := uuid.NewV7().String()

	// without returns the headers of a message without one of them.
	without := func(name string, headers http.Header) http.Header {
		headers.Del(name)
		return headers
	}
	with := func(name, value string, headers http.Header) http.Header {
		headers.Set(name, value)
		return headers
	}
	invalid := []byte(`{"type":"click"}`)
	large := padded(valid("too_large"), limits.WebhookMaxBodyBytes+1)

	cases := []struct {
		name    string
		path    string
		headers http.Header
		body    io.Reader
		status  int
		code    Code
		errors  []rejection
	}{
		{name: "a signed conversion", path: path,
			headers: envelope(o.secret, "msg_accepted", now, valid("signup")), body: bytes.NewReader(valid("signup")),
			status: http.StatusAccepted},
		{name: "the same message again", path: path,
			headers: envelope(o.secret, "msg_accepted", now, valid("signup")), body: bytes.NewReader(valid("signup")),
			status: http.StatusOK},
		{name: "another message under its identifier", path: path,
			headers: envelope(o.secret, "msg_accepted", now, valid("purchase")), body: bytes.NewReader(valid("purchase")),
			status: http.StatusOK},
		{name: "a media type that is not JSON", path: path,
			headers: with("Content-Type", "text/plain", envelope(o.secret, "msg_text", now, valid("signup"))),
			body:    bytes.NewReader(valid("signup")), status: http.StatusAccepted},
		{name: "a body larger than the API takes anywhere else", path: path,
			headers: envelope(o.secret, "msg_20kb", now, padded(valid("signup"), 20_000)),
			body:    bytes.NewReader(padded(valid("signup"), 20_000)), status: http.StatusAccepted},
		{name: "the largest body", path: path,
			headers: envelope(o.secret, "msg_64kb", now, padded(valid("signup"), limits.WebhookMaxBodyBytes)),
			body:    bytes.NewReader(padded(valid("signup"), limits.WebhookMaxBodyBytes)), status: http.StatusAccepted},
		{name: "the largest body, sent without its length", path: path,
			headers: envelope(o.secret, "msg_no_length", now, padded(valid("signup"), limits.WebhookMaxBodyBytes)),
			body:    unknownLength{bytes.NewReader(padded(valid("signup"), limits.WebhookMaxBodyBytes))}, status: http.StatusAccepted},
		{name: "a timestamp at the edge of the tolerance, behind", path: path,
			headers: envelope(o.secret, "msg_edge_behind", now.Add(-webhook.Tolerance), valid("signup")),
			body:    bytes.NewReader(valid("signup")), status: http.StatusAccepted},
		{name: "a timestamp at the edge of the tolerance, ahead", path: path,
			headers: envelope(o.secret, "msg_edge_ahead", now.Add(webhook.Tolerance), valid("signup")),
			body:    bytes.NewReader(valid("signup")), status: http.StatusAccepted},
		{name: "a conversion at the edges of when it may have occurred", path: path,
			headers: envelope(o.secret, "msg_edge_occurred", now, event(o.link, "signup", now.Add(webhook.Tolerance), 1)),
			body:    bytes.NewReader(event(o.link, "signup", now.Add(webhook.Tolerance), 1)), status: http.StatusAccepted},
		{name: "a conversion thirty days old", path: path,
			headers: envelope(o.secret, "msg_edge_old", now, event(o.link, "signup", now.Add(-webhook.MaxConversionAge), 1)),
			body:    bytes.NewReader(event(o.link, "signup", now.Add(-webhook.MaxConversionAge), 1)), status: http.StatusAccepted},
		{name: "a link the workspace does not have", path: path,
			headers: envelope(o.secret, "msg_no_link", now, event(nobody, "signup", now, 1)),
			body:    bytes.NewReader(event(nobody, "signup", now, 1)), status: http.StatusAccepted},

		// The source: 404, whatever else is wrong with the request.
		{name: "a source that does not exist", path: receptionPath(nobody),
			headers: envelope(stranger, "msg_1", now, valid("signup")), body: bytes.NewReader(valid("signup")),
			status: http.StatusNotFound, code: CodeNotFound},
		{name: "a path that names no source", path: receptionsPath + "checkout",
			headers: envelope(o.secret, "msg_1", now, valid("signup")), body: bytes.NewReader(valid("signup")),
			status: http.StatusNotFound, code: CodeNotFound},
		{name: "the source written in capitals", path: receptionsPath + strings.ToUpper(o.source.ID),
			headers: envelope(o.secret, "msg_1", now, valid("signup")), body: bytes.NewReader(valid("signup")),
			status: http.StatusNotFound, code: CodeNotFound},
		{name: "the source written without its hyphens", path: receptionsPath + strings.ReplaceAll(o.source.ID, "-", ""),
			headers: envelope(o.secret, "msg_1", now, valid("signup")), body: bytes.NewReader(valid("signup")),
			status: http.StatusNotFound, code: CodeNotFound},
		{name: "the source of a blocked workspace", path: receptionPath(blocked.ID),
			headers: envelope(blockedSecret, "msg_1", now, valid("signup")), body: bytes.NewReader(valid("signup")),
			status: http.StatusNotFound, code: CodeNotFound},
		{name: "a disabled source", path: receptionPath(disabled.ID),
			headers: envelope(disabledSecret, "msg_1", now, valid("signup")), body: bytes.NewReader(valid("signup")),
			status: http.StatusNotFound, code: CodeNotFound},
		{name: "a disabled source, a body over the limit and no headers", path: receptionPath(disabled.ID),
			body: bytes.NewReader(large), status: http.StatusNotFound, code: CodeNotFound},

		// The size: 413, before anything of the message is looked at.
		{name: "a body one byte over the limit", path: path,
			headers: envelope(o.secret, "msg_large", now, large), body: bytes.NewReader(large),
			status: http.StatusRequestEntityTooLarge, code: CodePayloadTooLarge},
		{name: "a body over the limit, sent without its length", path: path,
			headers: envelope(o.secret, "msg_large", now, large), body: unknownLength{bytes.NewReader(large)},
			status: http.StatusRequestEntityTooLarge, code: CodePayloadTooLarge},
		{name: "a body over the limit and no headers", path: path, body: bytes.NewReader(large),
			status: http.StatusRequestEntityTooLarge, code: CodePayloadTooLarge},

		// The headers: 400.
		{name: "no headers at all", path: path, body: bytes.NewReader(valid("signup")),
			status: http.StatusBadRequest, code: CodeWebhookHeadersInvalid},
		{name: "no identifier", path: path,
			headers: without(webhook.HeaderID, envelope(o.secret, "msg_1", now, valid("signup"))), body: bytes.NewReader(valid("signup")),
			status: http.StatusBadRequest, code: CodeWebhookHeadersInvalid},
		{name: "no timestamp", path: path,
			headers: without(webhook.HeaderTimestamp, envelope(o.secret, "msg_1", now, valid("signup"))), body: bytes.NewReader(valid("signup")),
			status: http.StatusBadRequest, code: CodeWebhookHeadersInvalid},
		{name: "no signature", path: path,
			headers: without(webhook.HeaderSignature, envelope(o.secret, "msg_1", now, valid("signup"))), body: bytes.NewReader(valid("signup")),
			status: http.StatusBadRequest, code: CodeWebhookHeadersInvalid},
		{name: "an identifier with a full stop", path: path,
			headers: envelope(o.secret, "msg.1", now, valid("signup")), body: bytes.NewReader(valid("signup")),
			status: http.StatusBadRequest, code: CodeWebhookHeadersInvalid},
		{name: "a timestamp that is a date", path: path,
			headers: with(webhook.HeaderTimestamp, now.Format(time.RFC3339), envelope(o.secret, "msg_1", now, valid("signup"))),
			body:    bytes.NewReader(valid("signup")), status: http.StatusBadRequest, code: CodeWebhookHeadersInvalid},
		{name: "malformed headers and a payload that is not the event", path: path,
			headers: envelope(o.secret, "msg.1", now, invalid), body: bytes.NewReader(invalid),
			status: http.StatusBadRequest, code: CodeWebhookHeadersInvalid},

		// The signature: 401, and nothing is said of the payload.
		{name: "signed with another secret", path: path,
			headers: envelope(stranger, "msg_1", now, valid("signup")), body: bytes.NewReader(valid("signup")),
			status: http.StatusUnauthorized, code: CodeSignatureInvalid},
		{name: "signed over another body", path: path,
			headers: envelope(o.secret, "msg_1", now, valid("signup")), body: bytes.NewReader(valid("purchase")),
			status: http.StatusUnauthorized, code: CodeSignatureInvalid},
		{name: "a signature of another kind", path: path,
			headers: with(webhook.HeaderSignature, "v1a,"+strings.TrimPrefix(webhook.Sign(o.secret, "msg_1", now, valid("signup")), "v1,"),
				envelope(o.secret, "msg_1", now, valid("signup"))),
			body: bytes.NewReader(valid("signup")), status: http.StatusUnauthorized, code: CodeSignatureInvalid},
		{name: "not signed, and a payload that is not the event", path: path,
			headers: envelope(stranger, "msg_1", now, invalid), body: bytes.NewReader(invalid),
			status: http.StatusUnauthorized, code: CodeSignatureInvalid},
		{name: "not signed, and a timestamp out of the tolerance", path: path,
			headers: envelope(stranger, "msg_1", now.Add(-time.Hour), valid("signup")), body: bytes.NewReader(valid("signup")),
			status: http.StatusUnauthorized, code: CodeSignatureInvalid},

		// The timestamp: 401, of a message that is signed.
		{name: "a second past the tolerance, behind", path: path,
			headers: envelope(o.secret, "msg_1", now.Add(-webhook.Tolerance-time.Second), valid("signup")),
			body:    bytes.NewReader(valid("signup")), status: http.StatusUnauthorized, code: CodeTimestampOutOfTolerance},
		{name: "a second past the tolerance, ahead", path: path,
			headers: envelope(o.secret, "msg_1", now.Add(webhook.Tolerance+time.Second), valid("signup")),
			body:    bytes.NewReader(valid("signup")), status: http.StatusUnauthorized, code: CodeTimestampOutOfTolerance},
		{name: "out of the tolerance, and a payload that is not the event", path: path,
			headers: envelope(o.secret, "msg_1", now.Add(-time.Hour), invalid), body: bytes.NewReader(invalid),
			status: http.StatusUnauthorized, code: CodeTimestampOutOfTolerance},

		// The payload: 422, with every value that is wrong.
		{name: "an event of a type that is not known", path: path,
			headers: envelope(o.secret, "msg_1", now, bytes.Replace(valid("signup"), []byte("reported.v1"), []byte("reported.v2"), 1)),
			body:    bytes.NewReader(bytes.Replace(valid("signup"), []byte("reported.v1"), []byte("reported.v2"), 1)),
			status:  http.StatusUnprocessableEntity, code: CodePayloadInvalid, errors: []rejection{{inBody, "/type", ReasonInvalid}}},
		{name: "a payload that is not the event", path: path,
			headers: envelope(o.secret, "msg_1", now, invalid), body: bytes.NewReader(invalid),
			status: http.StatusUnprocessableEntity, code: CodePayloadInvalid,
			errors: []rejection{{inBody, "/data", ReasonRequired}, {inBody, "/timestamp", ReasonRequired}, {inBody, "/type", ReasonInvalid}}},
		{name: "a payload that is not JSON", path: path,
			headers: envelope(o.secret, "msg_1", now, []byte("kind=signup")), body: strings.NewReader("kind=signup"),
			status: http.StatusUnprocessableEntity, code: CodePayloadInvalid, errors: []rejection{{inBody, "", ReasonInvalid}}},
		{name: "no payload", path: path,
			headers: envelope(o.secret, "msg_1", now, nil), body: http.NoBody,
			status: http.StatusUnprocessableEntity, code: CodePayloadInvalid, errors: []rejection{{inBody, "", ReasonRequired}}},
		{name: "text after the event", path: path,
			headers: envelope(o.secret, "msg_1", now, append(valid("signup"), "{}"...)), body: bytes.NewReader(append(valid("signup"), "{}"...)),
			status: http.StatusUnprocessableEntity, code: CodePayloadInvalid, errors: []rejection{{inBody, "", ReasonInvalid}}},
		{name: "a member where personal data could travel", path: path,
			headers: envelope(o.secret, "msg_1", now, bytes.Replace(valid("signup"), []byte(`"count":1`), []byte(`"count":1,"email":"sentinel-of-a-person"`), 1)),
			body:    bytes.NewReader(bytes.Replace(valid("signup"), []byte(`"count":1`), []byte(`"count":1,"email":"sentinel-of-a-person"`), 1)),
			status:  http.StatusUnprocessableEntity, code: CodePayloadInvalid, errors: []rejection{{inBody, "/data/email", ReasonUnknown}}},
		{name: "a conversion a second further ahead than it may be", path: path,
			headers: envelope(o.secret, "msg_1", now, event(o.link, "signup", now.Add(webhook.Tolerance+time.Second), 1)),
			body:    bytes.NewReader(event(o.link, "signup", now.Add(webhook.Tolerance+time.Second), 1)),
			status:  http.StatusUnprocessableEntity, code: CodePayloadInvalid, errors: []rejection{{inBody, "/data/occurred_at", ReasonInTheFuture}}},
		{name: "a conversion a second older than it may be", path: path,
			headers: envelope(o.secret, "msg_1", now, event(o.link, "signup", now.Add(-webhook.MaxConversionAge-time.Second), 1)),
			body:    bytes.NewReader(event(o.link, "signup", now.Add(-webhook.MaxConversionAge-time.Second), 1)),
			status:  http.StatusUnprocessableEntity, code: CodePayloadInvalid, errors: []rejection{{inBody, "/data/occurred_at", ReasonTooOld}}},

		// After all the refusals under msg_1, the message itself.
		{name: "the message whose identifier was refused so often", path: path,
			headers: envelope(o.secret, "msg_1", now, valid("signup")), body: bytes.NewReader(valid("signup")),
			status: http.StatusAccepted},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			response, body := o.post(t, c.path, c.headers, c.body)
			if response.status != c.status {
				t.Fatalf("POST %s = %d %s, want %d", c.path, response.status, body, c.status)
			}
			if c.code == "" {
				// Accepted, or a duplicate: the answer says so and no more.
				if len(body) != 0 || response.header.Get("Content-Type") != "" {
					t.Errorf("the answer has a body: %q, sent as %q", body, response.header.Get("Content-Type"))
				}
				return
			}
			said := read[problem](t, body)
			if said.Code != c.code || !slices.Equal(said.Errors, c.errors) {
				t.Errorf("the error is %s with %v, want %s with %v", said.Code, said.Errors, c.code, c.errors)
			}
			// No answer of a reception asks for a key.
			if response.header.Get("WWW-Authenticate") != "" {
				t.Errorf("the answer asks for a credential: %q", response.header.Get("WWW-Authenticate"))
			}
			if strings.Contains(string(body), "sentinel-of-a-person") {
				t.Errorf("the answer repeats what was sent: %s", body)
			}
		})
	}

	// Eleven messages were accepted, ten of them for the link, and two
	// were duplicates. Each one refused after its body was read left a
	// receipt with its reason, and nothing else did.
	if counted := o.conversions(t, o.link); counted != 10 {
		t.Errorf("%d conversions are counted for the link, want 10", counted)
	}
	wantReceipts := map[string]int{
		"accepted": 11, "duplicate": 2,
		"refused/webhook_headers_invalid": 7, "refused/signature_invalid": 5,
		"refused/timestamp_out_of_tolerance": 3, "refused/payload_invalid": 8,
	}
	if got := o.receipts(t); !maps.Equal(got, wantReceipts) {
		t.Errorf("the receipts are %v, want %v", got, wantReceipts)
	}
	// What was refused before its body was read is counted, and only
	// counted: by its source, but for the ones that have none.
	wantUnread := map[string]int64{
		"/source_not_found":              5,
		disabled.ID + "/source_disabled": 2,
		o.source.ID + "/body_too_large":  3,
	}
	if got := o.unreadCounts(t); !maps.Equal(got, wantUnread) {
		t.Errorf("the counts of the receptions refused unread are %v, want %v", got, wantUnread)
	}
}

// The limit of a source counts every request to its endpoint, signed or
// not. The receptions over it are answered 429 and leave no receipt: they
// are counted, and nothing else. A message refused that way is accepted
// when it is sent again, and counts once.
func TestReceptionsOverTheLimitOfASourceAreOnlyCounted(t *testing.T) {
	o := newOutpost(t)
	now := o.moved.read()
	path := receptionPath(o.source.ID)
	other, otherSecret := o.newSourceOf(t, o.owner, "Billing")
	stranger, err := webhook.NewSecret(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	large := bytes.Repeat([]byte{' '}, limits.WebhookMaxBodyBytes+1)

	// A minute of a source, used up by whoever comes: conversions, a
	// duplicate, messages that nobody signed and bodies that are not read.
	const accepted, unsigned = 60, 40
	for i := range accepted + 1 + unsigned + 1 {
		var (
			response received
			body     []byte
			want     int
		)
		switch {
		case i < accepted:
			response, body = o.report(t, fmt.Sprintf("msg_%d", i), event(o.link, "signup", now, 1))
			want = http.StatusAccepted
		case i == accepted:
			response, body = o.report(t, "msg_0", event(o.link, "signup", now, 1))
			want = http.StatusOK
		case i <= accepted+unsigned:
			sent := event(o.link, "signup", now, 1000)
			response, body = o.post(t, path, envelope(stranger, fmt.Sprintf("msg_%d", i), now, sent), bytes.NewReader(sent))
			want = http.StatusUnauthorized
		default:
			response, body = o.post(t, path, nil, bytes.NewReader(large))
			want = http.StatusRequestEntityTooLarge
		}
		if response.status != want {
			t.Fatalf("request %d of the minute = %d %s, want %d", i+1, response.status, body, want)
		}
	}
	o.fill(t, path, limits.WebhookReceptionsPerMinute-(accepted+1+unsigned+1), large, http.StatusRequestEntityTooLarge)
	before := o.receipts(t)
	if want := map[string]int{"accepted": accepted, "duplicate": 1, "refused/signature_invalid": unsigned}; !maps.Equal(before, want) {
		t.Fatalf("the receipts of the minute are %v, want %v", before, want)
	}

	// The next one is over the limit, whatever it is, and is told when
	// there is room again: a tenth of a second from now.
	late := event(o.link, "purchase", now, 7)
	for i, send := range []func() (received, []byte){
		func() (received, []byte) { return o.report(t, "msg_late", late) },
		func() (received, []byte) { return o.report(t, "msg_0", event(o.link, "signup", now, 1)) },
		func() (received, []byte) { return o.post(t, path, nil, nil) },
		func() (received, []byte) { return o.post(t, path, nil, bytes.NewReader(large)) },
	} {
		response, body := send()
		if response.status != http.StatusTooManyRequests || read[problem](t, body).Code != CodeRateLimited ||
			response.header.Get("Retry-After") != "1" {
			t.Errorf("request %d over the limit = %d %s with Retry-After %q, want 429 rate_limited and 1",
				i+1, response.status, body, response.header.Get("Retry-After"))
		}
	}
	// Nothing of them is in the database but their count, and the limit of
	// one source is not that of another.
	if after := o.receipts(t); !maps.Equal(after, before) {
		t.Errorf("the receptions over the limit left receipts: %v, where there were %v", after, before)
	}
	if counted := o.conversions(t, o.link); counted != accepted {
		t.Errorf("%d conversions are counted, want %d", counted, accepted)
	}
	sent := event(o.link, "signup", now, 1)
	if response, body := o.post(t, receptionPath(other.ID), envelope(otherSecret, "msg_0", now, sent), bytes.NewReader(sent)); response.status != http.StatusAccepted {
		t.Errorf("a message to another source = %d %s, want 202", response.status, body)
	}
	wantUnread := map[string]int64{
		o.source.ID + "/rate_limited":   4,
		o.source.ID + "/body_too_large": int64(limits.WebhookReceptionsPerMinute - accepted - 1 - unsigned),
	}
	if got := o.unreadCounts(t); !maps.Equal(got, wantUnread) {
		t.Errorf("the counts of the receptions refused unread are %v, want %v", got, wantUnread)
	}

	// A disabled source has the limit of any other: what it is sent is
	// answered 404 until its minute is used up, and 429 after that.
	paused, _ := o.newSourceOf(t, o.owner, "Paused")
	if _, err := o.sources.Disable(t.Context(), o.owner, paused.ID); err != nil {
		t.Fatal(err)
	}
	o.fill(t, receptionPath(paused.ID), limits.WebhookReceptionsPerMinute, nil, http.StatusNotFound)
	if response, _ := o.post(t, receptionPath(paused.ID), nil, nil); response.status != http.StatusTooManyRequests {
		t.Errorf("the request over the limit of a disabled source = %d, want 429", response.status)
	}
	wantUnread[paused.ID+"/source_disabled"] = limits.WebhookReceptionsPerMinute
	wantUnread[paused.ID+"/rate_limited"] = 1
	if got := o.unreadCounts(t); !maps.Equal(got, wantUnread) {
		t.Errorf("with a disabled source, the counts of the receptions refused unread are %v, want %v", got, wantUnread)
	}

	// A tenth of a second later there is room for one: the message that
	// was refused is sent again and counts once. The one after it waits.
	o.moved.advance(time.Minute / limits.WebhookReceptionsPerMinute)
	if response, body := o.report(t, "msg_late", late); response.status != http.StatusAccepted {
		t.Fatalf("the message sent again = %d %s, want 202", response.status, body)
	}
	if response, _ := o.report(t, "msg_late", late); response.status != http.StatusTooManyRequests {
		t.Errorf("the request after it = %d, want 429", response.status)
	}
	// A minute later the source has its whole minute again, and the
	// message that arrived twice is a duplicate.
	o.moved.advance(time.Minute)
	if response, _ := o.report(t, "msg_late", late); response.status != http.StatusOK {
		t.Errorf("a minute later the message sent a third time = %d, want 200", response.status)
	}
	// The conversions of the minute, the one of the other source and the
	// seven of the message that was refused at first.
	if counted := o.conversions(t, o.link); counted != accepted+1+7 {
		t.Errorf("%d conversions are counted, want %d", counted, accepted+1+7)
	}
}

// The limit of a source holds when its requests come at once: with room
// for one, one is served, however many arrive together. A request is
// counted when the source is known to be one, after the database was asked,
// and each of them has seen room before that.
func TestTheLimitOfASourceHoldsUnderConcurrency(t *testing.T) {
	o := newOutpost(t)
	paused, _ := o.newSourceOf(t, o.owner, "Paused")
	if _, err := o.sources.Disable(t.Context(), o.owner, paused.ID); err != nil {
		t.Fatal(err)
	}
	// What each source answers while it has room: the message has no
	// headers, and the other source is disabled.
	for _, c := range []struct {
		name   string
		source string
		served int
	}{
		{"a source that takes messages", o.source.ID, http.StatusBadRequest},
		{"a disabled source", paused.ID, http.StatusNotFound},
	} {
		t.Run(c.name, func(t *testing.T) {
			path := receptionPath(c.source)
			o.fill(t, path, limits.WebhookReceptionsPerMinute-1, nil, c.served)
			const together = 40
			answers := make(chan int, together)
			start := make(chan struct{})
			for range together {
				go func() {
					request := httptest.NewRequestWithContext(t.Context(), http.MethodPost, path, nil)
					request.RemoteAddr = "203.0.113.7:40000"
					recorder := httptest.NewRecorder()
					<-start
					o.handler.ServeHTTP(recorder, request)
					answers <- recorder.Code
				}()
			}
			close(start)
			counted := make(map[int]int)
			for range together {
				counted[<-answers]++
			}
			if want := map[int]int{c.served: 1, http.StatusTooManyRequests: together - 1}; !maps.Equal(counted, want) {
				t.Errorf("%d requests at once, with room for one, were answered %v, want %v", together, counted, want)
			}
		})
	}
}

// A source that is over its limit, and an address that has asked too often
// for sources that do not exist, are answered without the database: that
// is what the two limits are for. Here the database is taken away, and
// they are answered all the same.
func TestWhatIsOverALimitIsRefusedWithoutTheDatabase(t *testing.T) {
	o := newOutpost(t)
	path := receptionPath(o.source.ID)
	o.fill(t, path, limits.WebhookReceptionsPerMinute, bytes.Repeat([]byte{' '}, limits.WebhookMaxBodyBytes+1), http.StatusRequestEntityTooLarge)
	o.address = "203.0.113.50:40000"
	for range limits.WebhookReceptionsToNoSourcePerMinute {
		if response, _ := o.post(t, receptionPath(uuid.NewV7().String()), nil, nil); response.status != http.StatusNotFound {
			t.Fatalf("a source that does not exist = %d, want 404", response.status)
		}
	}

	o.pool.Close()
	if response, _ := o.post(t, receptionPath(uuid.NewV7().String()), nil, nil); response.status != http.StatusTooManyRequests {
		t.Errorf("without the database, an address that is refused = %d, want 429", response.status)
	}
	o.address = "203.0.113.51:40000"
	if response, _ := o.post(t, path, nil, nil); response.status != http.StatusTooManyRequests {
		t.Errorf("without the database, a source over its limit = %d, want 429", response.status)
	}
	// And a path that names no source is answered without it too, as many
	// times as its address is allowed.
	if response, _ := o.post(t, receptionsPath+"checkout", nil, nil); response.status != http.StatusNotFound {
		t.Errorf("without the database, a path that names no source = %d, want 404", response.status)
	}
	// Anything else needs it.
	other := uuid.NewV7().String()
	if response, body := o.post(t, receptionPath(other), nil, nil); response.status != http.StatusServiceUnavailable && response.status != http.StatusInternalServerError {
		t.Errorf("without the database, a source that is asked for = %d %s, want a failure of the server", response.status, body)
	}
}

// Ten requests in a minute to sources that do not exist, and the address
// is refused at the endpoint of every source for the rest of that minute.
// It is counted apart from the requests without a valid key: neither
// closes the other.
func TestAnAddressThatAsksForSourcesThatDoNotExistIsRefused(t *testing.T) {
	o := newOutpost(t)
	now := o.moved.read()
	reader := o.key(t, o.owner, auth.ScopeWebhooksRead)
	const guesser, neighbour, sender = "203.0.113.20:40000", "203.0.113.21:40000", "203.0.113.22:40000"
	accept := func(id string) int {
		response, _ := o.report(t, id, event(o.link, "signup", now, 1))
		return response.status
	}

	// A disabled source is not a guess: its sender may send as often as
	// the source allows, and its address is not refused.
	paused, pausedSecret := o.newSourceOf(t, o.owner, "Paused")
	if _, err := o.sources.Disable(t.Context(), o.owner, paused.ID); err != nil {
		t.Fatal(err)
	}
	o.address = sender
	for i := range 3 * limits.WebhookReceptionsToNoSourcePerMinute {
		sent := event(o.link, "signup", now, 1)
		response, _ := o.post(t, receptionPath(paused.ID), envelope(pausedSecret, fmt.Sprintf("msg_%d", i), now, sent), bytes.NewReader(sent))
		if response.status != http.StatusNotFound {
			t.Fatalf("message %d to a disabled source = %d, want 404", i+1, response.status)
		}
	}
	if got := accept("msg_from_the_sender"); got != http.StatusAccepted {
		t.Fatalf("after them, a message from the same address to a source that takes it = %d, want 202", got)
	}

	// Ten guesses: sources that do not exist, and paths that name none.
	o.address = guesser
	for i := range limits.WebhookReceptionsToNoSourcePerMinute {
		// A request to a source that exists does not add to them.
		if got := accept(fmt.Sprintf("msg_between_%d", i)); got != http.StatusAccepted {
			t.Fatalf("between the guesses, a message to a source that exists = %d, want 202", got)
		}
		path := receptionPath(uuid.NewV7().String())
		if i%2 == 1 {
			path = receptionsPath + "source-" + strconv.Itoa(i)
		}
		if response, _ := o.post(t, path, nil, nil); response.status != http.StatusNotFound {
			t.Fatalf("guess %d = %d, want 404", i+1, response.status)
		}
	}
	// The eleventh is refused, and so is a message to a source that
	// exists: the address is refused, not the guess.
	response, body := o.post(t, receptionPath(uuid.NewV7().String()), nil, nil)
	if response.status != http.StatusTooManyRequests || read[problem](t, body).Code != CodeRateLimited || response.header.Get("Retry-After") != "6" {
		t.Errorf("the eleventh guess = %d %s with Retry-After %q, want 429 rate_limited and 6", response.status, body, response.header.Get("Retry-After"))
	}
	if got := accept("msg_refused"); got != http.StatusTooManyRequests {
		t.Errorf("a message from the refused address to a source that exists = %d, want 429", got)
	}
	// The API is not closed to that address: its keys are counted apart.
	if response, body := o.do(t, reader, http.MethodGet, sourcesPath, nil); response.status != http.StatusOK {
		t.Errorf("a request with a valid key from the refused address = %d %s, want 200", response.status, body)
	}
	// Another address is not refused.
	o.address = neighbour
	if got := accept("msg_from_the_neighbour"); got != http.StatusAccepted {
		t.Errorf("a message from another address = %d, want 202", got)
	}
	// And the other way: an address refused for its keys still reports.
	for range limits.APIFailedAuthenticationsPerMinute {
		if response, _ := o.do(t, "cor_nobody_nothing", http.MethodGet, sourcesPath, nil); response.status != http.StatusUnauthorized {
			t.Fatalf("a request without a valid key = %d, want 401", response.status)
		}
	}
	if response, _ := o.do(t, reader, http.MethodGet, sourcesPath, nil); response.status != http.StatusTooManyRequests {
		t.Errorf("a valid key from an address refused for its keys = %d, want 429", response.status)
	}
	if got := accept("msg_from_the_neighbour_again"); got != http.StatusAccepted {
		t.Errorf("a message from an address refused for its keys = %d, want 202", got)
	}

	// Six seconds later the guesser has room for one request, which is the
	// message it could not send. Its next guess takes that room again.
	o.address = guesser
	o.moved.advance(time.Minute / limits.WebhookReceptionsToNoSourcePerMinute)
	if got := accept("msg_refused"); got != http.StatusAccepted {
		t.Errorf("six seconds later the message that was refused = %d, want 202", got)
	}
	if response, _ := o.post(t, receptionPath(uuid.NewV7().String()), nil, nil); response.status != http.StatusNotFound {
		t.Errorf("a guess when there is room for one = %d, want 404", response.status)
	}
	if got := accept("msg_refused_again"); got != http.StatusTooManyRequests {
		t.Errorf("after it, a message from that address = %d, want 429", got)
	}

	// The guesses that were answered are counted, of no source. The
	// requests of an address that is refused are counted nowhere: nothing
	// says which source they were for.
	want := map[string]int64{
		"/source_not_found":            int64(limits.WebhookReceptionsToNoSourcePerMinute) + 1,
		paused.ID + "/source_disabled": int64(3 * limits.WebhookReceptionsToNoSourcePerMinute),
	}
	if got := o.unreadCounts(t); !maps.Equal(got, want) {
		t.Errorf("the counts of the receptions refused unread are %v, want %v", got, want)
	}
}

// The address that is counted is that of the client, as the proxies of
// the configuration say it: every sender behind one proxy is not one
// address.
func TestTheAddressOfAGuessIsTheOneBehindTheTrustedProxy(t *testing.T) {
	o := newOutpost(t)
	trusted, err := limits.ParseProxies("198.51.100.0/24")
	if err != nil {
		t.Fatal(err)
	}
	// The same API, told which proxy to believe.
	o.trusted = trusted
	o.handler = o.serving(t, o.sources, nil)
	o.address = "198.51.100.5:40000"
	guess := func(forwarded string) int {
		headers := http.Header{}
		headers.Set("X-Forwarded-For", forwarded)
		response, _ := o.post(t, receptionPath(uuid.NewV7().String()), headers, nil)
		return response.status
	}
	for i := range limits.WebhookReceptionsToNoSourcePerMinute {
		if got := guess("192.0.2.1"); got != http.StatusNotFound {
			t.Fatalf("guess %d = %d, want 404", i+1, got)
		}
	}
	if got := guess("192.0.2.1"); got != http.StatusTooManyRequests {
		t.Errorf("the eleventh guess of one client = %d, want 429", got)
	}
	if got := guess("192.0.2.2"); got != http.StatusNotFound {
		t.Errorf("a guess of another client behind the same proxy = %d, want 404", got)
	}
}

// A reception leaves one line in the log, with what became of it, why and
// for which source, and with nothing of its message: not its body, its
// identifier or its signature, and never a secret.
func TestAReceptionIsLoggedWithItsOutcomeAndNothingOfItsMessage(t *testing.T) {
	o := newOutpost(t)
	now := o.moved.read()
	path := receptionPath(o.source.ID)
	paused, _ := o.newSourceOf(t, o.owner, "Paused")
	if _, err := o.sources.Disable(t.Context(), o.owner, paused.ID); err != nil {
		t.Fatal(err)
	}
	stranger, err := webhook.NewSecret(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	sent := event(o.link, "sentinel_kind", now, 1)
	signature := webhook.Sign(o.secret, "sentinel-identifier", now, sent)
	nobody := uuid.NewV7().String()

	o.report(t, "sentinel-identifier", sent)
	o.report(t, "sentinel-identifier", sent)
	o.post(t, path, envelope(stranger, "sentinel-identifier", now, sent), bytes.NewReader(sent))
	o.post(t, path, nil, bytes.NewReader(sent))
	o.report(t, "sentinel-identifier-2", []byte(`{"type":"sentinel-type"}`))
	o.post(t, path, envelope(o.secret, "sentinel-identifier", now.Add(-time.Hour), sent), bytes.NewReader(sent))
	o.post(t, path, nil, bytes.NewReader(bytes.Repeat([]byte{' '}, limits.WebhookMaxBodyBytes+1)))
	o.post(t, receptionPath(paused.ID), nil, nil)
	o.post(t, receptionPath(nobody), nil, nil)
	o.post(t, receptionsPath+"sentinel-path", nil, nil)
	o.post(t, path, envelope(o.secret, "sentinel-identifier-3", now, sent), iotest.ErrReader(errors.New("sentinel-of-the-connection")))

	want := []struct {
		status          float64
		outcome, reason string
		source          string
	}{
		{http.StatusAccepted, "accepted", "", o.source.ID},
		{http.StatusOK, "duplicate", "", o.source.ID},
		{http.StatusUnauthorized, "refused", "signature_invalid", o.source.ID},
		{http.StatusBadRequest, "refused", "webhook_headers_invalid", o.source.ID},
		{http.StatusUnprocessableEntity, "refused", "payload_invalid", o.source.ID},
		{http.StatusUnauthorized, "refused", "timestamp_out_of_tolerance", o.source.ID},
		{http.StatusRequestEntityTooLarge, "refused", "body_too_large", o.source.ID},
		{http.StatusNotFound, "refused", "source_disabled", paused.ID},
		{http.StatusNotFound, "refused", "source_not_found", ""},
		{http.StatusNotFound, "refused", "source_not_found", ""},
		{http.StatusBadRequest, "refused", "body_not_received", o.source.ID},
	}
	var lines []map[string]any
	for _, line := range o.written.lines(t, "request") {
		if line["route"] == "POST "+receptionsPath+"{source_id}" {
			lines = append(lines, line)
		}
	}
	if len(lines) != len(want) {
		t.Fatalf("%d lines for %d receptions: %s", len(lines), len(want), o.written.String())
	}
	for i, line := range lines {
		source, _ := line["source"].(string)
		reason, _ := line["reason"].(string)
		if line["status"] != want[i].status || line["outcome"] != want[i].outcome || reason != want[i].reason || source != want[i].source {
			t.Errorf("line %d is %v, want %+v", i+1, line, want[i])
		}
	}
	logged := o.written.String()
	for _, secret := range []string{
		"sentinel", strings.TrimPrefix(signature, "v1,"), nobody,
		o.secret.Text(), strings.TrimPrefix(o.secret.Text(), "whsec_"),
	} {
		if strings.Contains(logged, secret) {
			t.Fatalf("the log carries something of a message, or a secret: %s", logged)
		}
	}
}

// counting counts what is read of a body.
type counting struct {
	io.Reader
	read int
}

func (c *counting) Read(p []byte) (int, error) {
	n, err := c.Reader.Read(p)
	c.read += n
	return n, err
}

// A body that says it is over the limit is refused by what it says: none
// of it is read.
func TestABodyThatDeclaresMoreThanTheLimitIsNotRead(t *testing.T) {
	o := newOutpost(t)
	for _, declared := range []int{limits.WebhookMaxBodyBytes + 1, 10 * limits.WebhookMaxBodyBytes} {
		body := &counting{Reader: bytes.NewReader(bytes.Repeat([]byte{' '}, declared))}
		request, err := http.NewRequestWithContext(t.Context(), http.MethodPost, "http://api.example"+receptionPath(o.source.ID), body)
		if err != nil {
			t.Fatal(err)
		}
		request.ContentLength = int64(declared)
		response, err := contracttest.Over(t, from{o.handler, "203.0.113.7:40000"}).Do(request)
		if err != nil {
			t.Fatal(err)
		}
		_ = response.Body.Close()
		if response.StatusCode != http.StatusRequestEntityTooLarge || body.read != 0 {
			t.Errorf("a body that declares %d bytes = %d after %d bytes were read, want 413 and none read", declared, response.StatusCode, body.read)
		}
	}
	// One that declares nothing is read up to the limit and a byte more,
	// which is how it is known to be over it.
	body := &counting{Reader: bytes.NewReader(bytes.Repeat([]byte{' '}, 10*limits.WebhookMaxBodyBytes))}
	if response, _ := o.post(t, receptionPath(o.source.ID), nil, body); response.status != http.StatusRequestEntityTooLarge ||
		body.read > limits.WebhookMaxBodyBytes+1024 {
		t.Errorf("a body that declares no length = %d after %d bytes were read, want 413 and little more than the limit read", response.status, body.read)
	}
}

// A request whose body does not arrive whole is no message: it is told
// that its body could not be read, and leaves nothing but what it took of
// the limit of its source.
func TestABodyThatDoesNotArriveWholeIsNoMessage(t *testing.T) {
	o := newOutpost(t)
	now := o.moved.read()
	sent := event(o.link, "signup", now, 1)
	broken := io.MultiReader(bytes.NewReader(sent[:len(sent)/2]), iotest.ErrReader(io.ErrUnexpectedEOF))

	response, body := o.post(t, receptionPath(o.source.ID), envelope(o.secret, "msg_1", now, sent), broken)
	said := read[problem](t, body)
	if response.status != http.StatusBadRequest || said.Code != CodeInvalidRequest ||
		!slices.Equal(said.Errors, []rejection{{inBody, "", ReasonInvalid}}) {
		t.Errorf("a body cut short = %d %s, want 400 invalid_request of the body", response.status, body)
	}
	if receipts, unread := o.receipts(t), o.unreadCounts(t); len(receipts) != 0 || len(unread) != 0 || o.conversions(t, o.link) != 0 {
		t.Errorf("a body cut short left the receipts %v and the counts %v", receipts, unread)
	}
	// The message itself, when it arrives, is accepted.
	if response, body := o.report(t, "msg_1", sent); response.status != http.StatusAccepted {
		t.Errorf("the message sent again = %d %s, want 202", response.status, body)
	}
}

// A secret that does not open under the key of the process is a failure of
// the server, and is said in its log with the source it is of: the key of
// the installation is not the one its sources were sealed under. Nothing
// is counted, and nothing is said to the sender but that it failed.
func TestASecretThatDoesNotOpenIsAFailureOfTheServer(t *testing.T) {
	o := newOutpost(t)
	now := o.moved.read()
	key := make([]byte, webhook.KeyBytes)
	if _, err := rand.Read(key); err != nil {
		t.Fatal(err)
	}
	another, err := webhook.NewSealer(key)
	if err != nil {
		t.Fatal(err)
	}
	o.handler = o.serving(t, webhook.NewSources(o.pool, another, rand.Reader), nil)

	response, body := o.report(t, "msg_1", event(o.link, "signup", now, 1))
	if response.status != http.StatusInternalServerError || read[problem](t, body).Code != CodeInternalError {
		t.Errorf("a message to a source whose secret does not open = %d %s, want 500 internal_error", response.status, body)
	}
	failures := o.written.lines(t, "an operation failed")
	if len(failures) != 1 || !strings.Contains(fmt.Sprint(failures[0]["error"]), webhook.ErrSealed.Error()) ||
		!strings.Contains(fmt.Sprint(failures[0]["error"]), o.source.ID) {
		t.Errorf("the log says %v, want once that the secret of the source %s does not open", failures, o.source.ID)
	}
	if receipts, unread := o.receipts(t), o.unreadCounts(t); len(receipts) != 0 || len(unread) != 0 {
		t.Errorf("it left the receipts %v and the counts %v", receipts, unread)
	}
}

// A source deleted while its message is being taken names no source any
// more: the answer is the one of a source that does not exist, not a
// failure of the server, and the address is not counted as guessing.
func TestAMessageToASourceDeletedMeanwhileIsAnsweredAsToNoSource(t *testing.T) {
	o := newOutpost(t)
	now := o.moved.read()
	ofTheContract, err := ConversionReader(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	// The reader runs after the source was found and its message verified:
	// the source is deleted there, before the receipt is written.
	deleted := 0
	o.handler = o.serving(t, o.sources, func(body []byte) (webhook.Conversion, error) {
		if err := o.sources.Delete(context.WithoutCancel(t.Context()), o.owner, o.source.ID); err == nil {
			deleted++
		}
		return ofTheContract(body)
	})

	response, body := o.report(t, "msg_1", event(o.link, "signup", now, 1))
	if response.status != http.StatusNotFound || read[problem](t, body).Code != CodeNotFound || deleted != 1 {
		t.Fatalf("a message to a source deleted meanwhile = %d %s after %d deletions, want 404 not_found after one", response.status, body, deleted)
	}
	if receipts := o.receipts(t); len(receipts) != 0 || o.conversions(t, o.link) != 0 {
		t.Errorf("it left the receipts %v", receipts)
	}
	if got, want := o.unreadCounts(t), map[string]int64{"/source_not_found": 1}; !maps.Equal(got, want) {
		t.Errorf("the counts of the receptions refused unread are %v, want %v", got, want)
	}
	// From then on the source does not exist, and that is a guess.
	for i := range limits.WebhookReceptionsToNoSourcePerMinute {
		if response, _ := o.report(t, "msg_1", event(o.link, "signup", now, 1)); response.status != http.StatusNotFound {
			t.Fatalf("message %d to the deleted source = %d, want 404", i+1, response.status)
		}
	}
	if response, _ := o.report(t, "msg_1", event(o.link, "signup", now, 1)); response.status != http.StatusTooManyRequests {
		t.Errorf("the eleventh message to the deleted source = %d, want 429: the one that found it deleted is no guess", response.status)
	}
}

// A source shows the path its messages are posted to, and a message
// posted there with the secret of the creation is accepted: the whole way
// that a workspace sets a source up.
func TestASourceShowsThePathItsMessagesArePostedTo(t *testing.T) {
	s := newStage(t)
	owner := s.workspace(t, link.WorkspaceDraft{})
	key := s.key(t, owner, auth.ScopeWebhooksRead, auth.ScopeWebhooksWrite)
	linkID := s.linkOf(t, owner)
	created := s.newSource(t, key, "Checkout")
	if created.ReceptionPath != "/v1/receptions/"+created.ID {
		t.Fatalf("the source shows the path %q, want /v1/receptions/ and its identifier", created.ReceptionPath)
	}
	_, shown := s.do(t, key, http.MethodGet, sourcesPath+"/"+created.ID, nil)
	_, listed := s.do(t, key, http.MethodGet, sourcesPath, nil)
	if got := read[shownSource](t, shown).ReceptionPath; got != created.ReceptionPath {
		t.Errorf("read again, the source shows the path %q", got)
	}
	if got := read[struct{ Items []shownSource }](t, listed).Items; len(got) != 1 || got[0].ReceptionPath != created.ReceptionPath {
		t.Errorf("the list shows %+v", got)
	}

	_, secrets, err := s.sources.Signing(t.Context(), created.ID)
	if err != nil || len(secrets) != 1 || secrets[0].Text() != created.Secret {
		t.Fatalf("the secret of the creation is not the one of the source: %v", err)
	}
	now := time.Now()
	sent := event(linkID, "signup", now, 3)
	response, body := s.post(t, created.ReceptionPath, envelope(secrets[0], "msg_1", now, sent), bytes.NewReader(sent))
	if response.status != http.StatusAccepted || s.conversions(t, linkID) != 3 {
		t.Errorf("a message posted to the path of the source = %d %s, with %d conversions counted; want 202 and 3",
			response.status, body, s.conversions(t, linkID))
	}
	// The other methods of the path are not operations.
	request, err := http.NewRequestWithContext(t.Context(), http.MethodGet, "http://api.example"+created.ReceptionPath, nil)
	if err != nil {
		t.Fatal(err)
	}
	answered, err := contracttest.Over(t, from{s.handler, "203.0.113.7:40000"}).Do(request)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = answered.Body.Close() }()
	if answered.StatusCode != http.StatusMethodNotAllowed || answered.Header.Get("Allow") != http.MethodPost {
		t.Errorf("GET %s = %d with Allow %q, want 405 and POST", created.ReceptionPath, answered.StatusCode, answered.Header.Get("Allow"))
	}
}
