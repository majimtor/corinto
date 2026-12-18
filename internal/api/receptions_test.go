package api

import (
	"bytes"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"os"
	"path"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/getkin/kin-openapi/openapi3"

	"github.com/majimtor/corinto/contract"
	"github.com/majimtor/corinto/internal/auth"
	"github.com/majimtor/corinto/internal/limits"
	"github.com/majimtor/corinto/internal/webhook"
)

// The identifiers of these tests, written as the API writes one.
const (
	someLink   = "019a7a3e-0000-7000-8000-000000000001"
	someSource = "019a7a3e-0000-7000-8000-00000000000a"
)

// loadContract returns the contract, read anew for a test that may change
// what it was given.
func loadContract(t *testing.T) *openapi3.T {
	t.Helper()
	document, err := contract.Load(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	return document
}

// eventWith returns the payload of a conversion with some of its text
// replaced, for a test that breaks one thing of it.
func eventWith(replacements ...string) string {
	event := `{"type":"conversion.reported.v1","timestamp":"2026-11-12T10:00:00Z",` +
		`"data":{"link_id":"` + someLink + `","kind":"signup","occurred_at":"2026-11-12T09:58:41Z","count":1}}`
	return strings.NewReplacer(replacements...).Replace(event)
}

// The reader tells a source what the contract says of its payload: one
// entry for each value that is wrong, with its place and its reason, and
// all of them at once.
func TestThePayloadOfAConversionIsReadAsTheContractSays(t *testing.T) {
	document := loadContract(t)
	read, err := conversionReader(document)
	if err != nil {
		t.Fatal(err)
	}
	occurred := time.Date(2026, 11, 12, 9, 58, 41, 0, time.UTC)
	whole := rejection{In: inBody, Field: "", Code: ReasonInvalid}
	cases := []struct {
		name string
		body string
		want webhook.Conversion
		// faults is what is wrong with the body, when something is.
		faults []rejection
	}{
		{name: "the event of the plan", body: eventWith(),
			want: webhook.Conversion{LinkID: someLink, Kind: "signup", OccurredAt: occurred, Count: 1}},
		{name: "with space around it", body: " \n" + eventWith() + "\n\t ",
			want: webhook.Conversion{LinkID: someLink, Kind: "signup", OccurredAt: occurred, Count: 1}},
		{name: "a moment written in another zone", body: eventWith("09:58:41Z", "04:58:41-05:00"),
			want: webhook.Conversion{LinkID: someLink, Kind: "signup", OccurredAt: occurred, Count: 1}},
		{name: "the longest kind and the largest count",
			body: eventWith(`"signup"`, `"`+strings.Repeat("k", 40)+`"`, `"count":1`, `"count":1000`),
			want: webhook.Conversion{LinkID: someLink, Kind: strings.Repeat("k", 40), OccurredAt: occurred, Count: 1000}},
		{name: "every character a kind may have", body: eventWith(`"signup"`, `"az_09"`),
			want: webhook.Conversion{LinkID: someLink, Kind: "az_09", OccurredAt: occurred, Count: 1}},
		{name: "a whole number written with a fraction", body: eventWith(`"count":1`, `"count":2.0`),
			want: webhook.Conversion{LinkID: someLink, Kind: "signup", OccurredAt: occurred, Count: 2}},
		{name: "a whole number written with an exponent", body: eventWith(`"count":1`, `"count":1e2`),
			want: webhook.Conversion{LinkID: someLink, Kind: "signup", OccurredAt: occurred, Count: 100}},

		{name: "an event of another type", body: eventWith("reported.v1", "reported.v2"),
			faults: []rejection{{inBody, "/type", ReasonInvalid}}},
		{name: "a type that is not text", body: eventWith(`"conversion.reported.v1"`, `1`),
			faults: []rejection{{inBody, "/type", ReasonInvalid}}},
		{name: "a kind one character too long", body: eventWith(`"signup"`, `"`+strings.Repeat("k", 41)+`"`),
			faults: []rejection{{inBody, "/data/kind", ReasonInvalid}}},
		{name: "an empty kind", body: eventWith(`"signup"`, `""`),
			faults: []rejection{{inBody, "/data/kind", ReasonInvalid}}},
		{name: "a kind in capitals", body: eventWith(`"signup"`, `"Signup"`),
			faults: []rejection{{inBody, "/data/kind", ReasonInvalid}}},
		{name: "a kind with a space", body: eventWith(`"signup"`, `"sign up"`),
			faults: []rejection{{inBody, "/data/kind", ReasonInvalid}}},
		{name: "a kind with a line break after it", body: eventWith(`"signup"`, `"signup\n"`),
			faults: []rejection{{inBody, "/data/kind", ReasonInvalid}}},
		{name: "no conversions", body: eventWith(`"count":1`, `"count":0`),
			faults: []rejection{{inBody, "/data/count", ReasonInvalid}}},
		{name: "one conversion too many", body: eventWith(`"count":1`, `"count":1001`),
			faults: []rejection{{inBody, "/data/count", ReasonInvalid}}},
		{name: "half a conversion", body: eventWith(`"count":1`, `"count":1.5`),
			faults: []rejection{{inBody, "/data/count", ReasonInvalid}}},
		{name: "a count that is text", body: eventWith(`"count":1`, `"count":"1"`),
			faults: []rejection{{inBody, "/data/count", ReasonInvalid}}},
		{name: "a link in capitals", body: eventWith(someLink, strings.ToUpper(someLink)),
			faults: []rejection{{inBody, "/data/link_id", ReasonInvalid}}},
		{name: "a link without its hyphens", body: eventWith(someLink, strings.ReplaceAll(someLink, "-", "")),
			faults: []rejection{{inBody, "/data/link_id", ReasonInvalid}}},
		{name: "a link that is its short identifier", body: eventWith(someLink, "k7m2xq9d"),
			faults: []rejection{{inBody, "/data/link_id", ReasonInvalid}}},
		{name: "a day and no time", body: eventWith("2026-11-12T09:58:41Z", "2026-11-12"),
			faults: []rejection{{inBody, "/data/occurred_at", ReasonInvalid}}},
		{name: "a moment without its zone", body: eventWith("2026-11-12T09:58:41Z", "2026-11-12T09:58:41"),
			faults: []rejection{{inBody, "/data/occurred_at", ReasonInvalid}}},
		{name: "a day the month does not have", body: eventWith("2026-11-12T09:58:41Z", "2026-11-31T09:58:41Z"),
			faults: []rejection{{inBody, "/data/occurred_at", ReasonInvalid}}},
		{name: "a second the minute does not have", body: eventWith("2026-11-12T09:58:41Z", "2026-11-12T09:58:60Z"),
			faults: []rejection{{inBody, "/data/occurred_at", ReasonInvalid}}},
		{name: "a timestamp that is not a moment", body: eventWith("2026-11-12T10:00:00Z", "yesterday"),
			faults: []rejection{{inBody, "/timestamp", ReasonInvalid}}},
		{name: "a member the data does not have", body: eventWith(`"count":1`, `"count":1,"email":"sentinel-of-a-person"`),
			faults: []rejection{{inBody, "/data/email", ReasonUnknown}}},
		{name: "a member the event does not have", body: eventWith(`{"type"`, `{"note":"x","type"`),
			faults: []rejection{{inBody, "/note", ReasonUnknown}}},
		{name: "no link", body: eventWith(`"link_id":"`+someLink+`",`, ``),
			faults: []rejection{{inBody, "/data/link_id", ReasonRequired}}},
		{name: "no data", body: `{"type":"conversion.reported.v1","timestamp":"2026-11-12T10:00:00Z"}`,
			faults: []rejection{{inBody, "/data", ReasonRequired}}},
		{name: "data that is a list", body: `{"type":"conversion.reported.v1","timestamp":"2026-11-12T10:00:00Z","data":[]}`,
			faults: []rejection{{inBody, "/data", ReasonInvalid}}},
		{name: "everything wrong at once",
			body: `{"type":"click","data":{"link_id":"x","kind":"A","occurred_at":"now","count":0,"email":"e"},"more":1}`,
			faults: []rejection{
				{inBody, "/data/count", ReasonInvalid}, {inBody, "/data/email", ReasonUnknown},
				{inBody, "/data/kind", ReasonInvalid}, {inBody, "/data/link_id", ReasonInvalid},
				{inBody, "/data/occurred_at", ReasonInvalid}, {inBody, "/more", ReasonUnknown},
				{inBody, "/timestamp", ReasonRequired}, {inBody, "/type", ReasonInvalid},
			}},
		{name: "an empty object", body: `{}`,
			faults: []rejection{{inBody, "/data", ReasonRequired}, {inBody, "/timestamp", ReasonRequired}, {inBody, "/type", ReasonRequired}}},

		{name: "no body", body: ``, faults: []rejection{{inBody, "", ReasonRequired}}},
		{name: "a list", body: `[` + eventWith() + `]`, faults: []rejection{whole}},
		{name: "text", body: `"conversion.reported.v1"`, faults: []rejection{whole}},
		{name: "what is not JSON", body: `type=conversion.reported.v1`, faults: []rejection{whole}},
		{name: "an event cut short", body: eventWith(`}}`, `}`), faults: []rejection{whole}},
		// The library that validates reads one value and stops: these have
		// passed it.
		{name: "text after the event", body: eventWith() + ` trailing`, faults: []rejection{whole}},
		{name: "two events", body: eventWith() + eventWith(`"count":1`, `"count":1000`), faults: []rejection{whole}},
		// Which of the two would be counted is not for a decoder to choose.
		{name: "a member twice", body: eventWith(`"count":1`, `"count":1,"count":1000`), faults: []rejection{whole}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got, err := read([]byte(c.body))
			if c.faults == nil {
				if err != nil || !got.OccurredAt.Equal(c.want.OccurredAt) || got.LinkID != c.want.LinkID ||
					got.Kind != c.want.Kind || got.Count != c.want.Count {
					t.Fatalf("read = %+v, %v; want %+v", got, err, c.want)
				}
				return
			}
			var unread *unreadable
			if !errors.As(err, &unread) || got != (webhook.Conversion{}) {
				t.Fatalf("read = %+v, %v; want no conversion and the values that are wrong", got, err)
			}
			faults := payloadFaults(err)
			slices.SortFunc(faults, func(a, b rejection) int { return strings.Compare(a.Field+string(a.Code), b.Field+string(b.Code)) })
			if !slices.Equal(faults, c.faults) {
				t.Errorf("the values that are wrong are %v, want %v", faults, c.faults)
			}
			// Nothing of what was sent is in the error.
			for _, sentinel := range []string{"sentinel-of-a-person", "yesterday", "trailing"} {
				if strings.Contains(err.Error(), sentinel) {
					t.Errorf("the error repeats what was sent: %v", err)
				}
			}
		})
	}
}

// PLAN.md section 9 is the only source of the limits of a reception.
// Whoever changes one changes it there, and here.
func TestTheLimitsOfAReceptionAreTheOnesThePlanStates(t *testing.T) {
	if limits.WebhookReceptionsPerMinute != 600 || limits.WebhookReceptionsToNoSourcePerMinute != 10 ||
		limits.WebhookMaxBodyBytes != 64_000 || limits.APIMaxBodyBytes != 16_000 {
		t.Errorf("a source takes %d requests a minute, an address guesses %d times, and a body has %d bytes, or %d anywhere else",
			limits.WebhookReceptionsPerMinute, limits.WebhookReceptionsToNoSourcePerMinute, limits.WebhookMaxBodyBytes, limits.APIMaxBodyBytes)
	}
	plan, err := os.ReadFile("../../PLAN.md")
	if err != nil {
		t.Fatal(err)
	}
	for _, row := range []string{
		"| Webhook reception, per source | 600 a minute |",
		"| Webhook receptions to sources that do not exist, per client address | 10 a minute; then `429` |",
		"| Request body | 16 kB for the API; 64 kB for webhooks |",
	} {
		if !strings.Contains(string(plan), row) {
			t.Errorf("PLAN.md does not have the row %q", row)
		}
	}
}

// The contract states how many kinds an answer about the conversions of a
// link names, and how many a link keeps for a day; the reads and the store
// keep the same numbers, and so does PLAN.md section 5, which is where the
// bound of a day is decided.
func TestTheBoundsOfTheContractAreTheBoundsOfTheKindsOfALink(t *testing.T) {
	document := loadContract(t)
	var limit *openapi3.Schema
	for _, parameter := range document.Paths.Find("/v1/links/{id}/metrics/conversions").Get.Parameters {
		if parameter.Value != nil && parameter.Value.Name == "limit" {
			limit = parameter.Value.Schema.Value
		}
	}
	if limit == nil || limit.Min == nil || limit.Max == nil {
		t.Fatal("the contract leaves the kinds of an answer without a bound")
	}
	if *limit.Min != 1 || *limit.Max != webhook.MaxKinds || fmt.Sprint(limit.Default) != fmt.Sprint(webhook.DefaultKinds) {
		t.Errorf("an answer names from %v to %v kinds in the contract, %v unless asked; the reads take up to %d, and %d",
			*limit.Min, *limit.Max, limit.Default, webhook.MaxKinds, webhook.DefaultKinds)
	}
	// The operation is one of the metrics of a link and asks for what they
	// ask, and a point of a series has a place for the conversions of a day.
	operation := document.Paths.Find("/v1/links/{id}/metrics/conversions").Get
	if asked, err := requirementOf(operation); err != nil || asked.scope != auth.ScopeMetricsRead {
		t.Errorf("the conversions of a link ask for %q (%v), want %s", asked.scope, err, auth.ScopeMetricsRead)
	}
	documented := false
	for _, part := range document.Components.Schemas["MetricsPoint"].Value.AllOf {
		if of := part.Value.Properties["reported_conversions"]; of != nil {
			documented = !slices.Contains(part.Value.Required, "reported_conversions")
		}
	}
	if !documented {
		t.Error("a point of a series does not have the conversions of a day as something it may carry")
	}
	answer := document.Components.Schemas["MetricsConversions"].Value
	if items := answer.Properties["items"].Value.MaxItems; items == nil || *items != webhook.MaxKinds {
		t.Errorf("an answer has up to %v items in the contract and %d in the reads", items, webhook.MaxKinds)
	}
	if webhook.MaxKindsPerLinkAndDay != 20 || webhook.OtherKinds != "(other)" {
		t.Errorf("a link keeps %d kinds for a day and counts the rest under %s", webhook.MaxKindsPerLinkAndDay, webhook.OtherKinds)
	}
	oneLine := func(text string) string { return strings.Join(strings.Fields(text), " ") }
	event := document.Paths.Find(receptionsPath + "{source_id}").Post.RequestBody.Value.Content["application/json"].Schema.Value
	plan, err := os.ReadFile("../../PLAN.md")
	if err != nil {
		t.Fatal(err)
	}
	for where, c := range map[string]struct{ text, said string }{
		"the answer":             {answer.Properties["other"].Value.Description, "the kinds past the 20 a link keeps for a day"},
		"the schema of an event": {event.Properties["data"].Value.Properties["kind"].Value.Description, "A link keeps 20 kinds for a day: the conversions of a kind that comes after them are counted under `(other)`"},
		"PLAN.md":                {string(plan), "at most 20 kinds per link and day, the rest under `(other)`"},
	} {
		if !strings.Contains(oneLine(c.text), c.said) {
			t.Errorf("%s does not say %q", where, c.said)
		}
	}
	// No source can report the name the others are counted under: the
	// schema of a kind does not match it.
	if pattern := event.Properties["data"].Value.Properties["kind"].Value.Pattern; regexp.MustCompile(pattern).MatchString(webhook.OtherKinds) {
		t.Errorf("the kind of an event, %s, takes %s", pattern, webhook.OtherKinds)
	}
}

// The contract states how much of what a source was sent an answer
// carries, and what a receipt and a day say became of a message; the reads
// keep the same bounds and the store the same names. PLAN.md section 7 has
// the days.
func TestTheBoundsOfTheContractAreTheBoundsOfTheReceiptsOfASource(t *testing.T) {
	document := loadContract(t)
	schemas := document.Components.Schemas
	bound := func(path, name string) *openapi3.Schema {
		t.Helper()
		operation := document.Paths.Find(path).Get
		if asked, err := requirementOf(operation); err != nil || asked.scope != auth.ScopeWebhooksRead {
			t.Errorf("%s asks for %q (%v), want %s", operation.OperationID, asked.scope, err, auth.ScopeWebhooksRead)
		}
		for _, parameter := range operation.Parameters {
			if parameter.Value != nil && parameter.Value.Name == name {
				return parameter.Value.Schema.Value
			}
		}
		t.Fatalf("%s has no %s", operation.OperationID, name)
		return nil
	}
	limit := bound("/v1/webhook-sources/{id}/receipts", "limit")
	items := schemas["WebhookReceiptPage"].Value.Properties["items"].Value.MaxItems
	if limit.Min == nil || *limit.Min != 1 || limit.Max == nil || *limit.Max != webhook.MaxReceiptsPage ||
		items == nil || *items != webhook.MaxReceiptsPage {
		t.Errorf("a page has from %v to %v receipts in the contract, and up to %v items; the reads take up to %d",
			limit.Min, limit.Max, items, webhook.MaxReceiptsPage)
	}
	days := bound("/v1/webhook-sources/{id}/receptions", "days")
	entries := schemas["WebhookReceptionDays"].Value.Properties["days"].Value.MaxItems
	if days.Min == nil || *days.Min != 1 || days.Max == nil || *days.Max != webhook.MaxReceptionDays ||
		fmt.Sprint(days.Default) != fmt.Sprint(webhook.DefaultReceptionDays) || entries == nil || *entries != webhook.MaxReceptionDays {
		t.Errorf("the receptions are of %v to %v days in the contract, %v unless asked, and up to %v entries; the reads take up to %d, and %d",
			days.Min, days.Max, days.Default, entries, webhook.MaxReceptionDays, webhook.DefaultReceptionDays)
	}
	plan, err := os.ReadFile("../../PLAN.md")
	if err != nil {
		t.Fatal(err)
	}
	if said := fmt.Sprintf("%d unless asked and %d at the most, which are the days whose receipts are all kept",
		webhook.DefaultReceptionDays, webhook.MaxReceptionDays); !strings.Contains(strings.Join(strings.Fields(string(plan)), " "), said) {
		t.Errorf("PLAN.md does not say %q", said)
	}

	// What became of a message, and why, by the names the store gives.
	receipt := schemas["WebhookReceipt"].Value
	outcomes := []any{string(webhook.Accepted), string(webhook.Duplicate), string(webhook.Refused)}
	if got := receipt.Properties["outcome"].Value.Enum; !slices.Equal(got, outcomes) {
		t.Errorf("a receipt is %v in the contract and %v in the store", got, outcomes)
	}
	reasons := []string{
		string(webhook.ReasonHeaders), string(webhook.ReasonSignature), string(webhook.ReasonTimestamp), string(webhook.ReasonPayload),
	}
	var refused []any
	for _, reason := range reasons {
		refused = append(refused, reason)
	}
	if got := receipt.Properties["reason"].Value.Enum; !slices.Equal(got, append(refused, nil)) {
		t.Errorf("a receipt is refused for %v in the contract and for %v, or for nothing, in the store", got, reasons)
	}
	day := schemas["WebhookReceptionDay"].Value
	members := func(property string) []string {
		of := day.Properties[property].Value
		names := slices.Sorted(maps.Keys(of.Properties))
		if required := slices.Sorted(slices.Values(of.Required)); !slices.Equal(required, names) {
			t.Errorf("a day does not always have every member of %s: %v of %v", property, required, names)
		}
		return names
	}
	slices.Sort(reasons)
	if got := members("refused"); !slices.Equal(got, reasons) {
		t.Errorf("a day counts the refused by %v in the contract and by %v in the store", got, reasons)
	}
	// The receptions to a source that does not exist are of no source, and
	// of no day of one.
	unread := []string{string(webhook.UnreadBodyTooLarge), string(webhook.UnreadRateLimited), string(webhook.UnreadSourceDisabled)}
	if got := members("refused_unread"); !slices.Equal(got, unread) {
		t.Errorf("a day counts the refused unread by %v in the contract and by %v in the store", got, unread)
	}
}

// A rule of a conversion that the store keeps is told with its value too,
// and a cause that names none is of the payload as a whole.
func TestARuleOfAConversionIsToldWithItsValue(t *testing.T) {
	cases := []struct {
		cause error
		want  rejection
	}{
		{webhook.ErrConversionLink, rejection{inBody, "/data/link_id", ReasonInvalid}},
		{webhook.ErrConversionKind, rejection{inBody, "/data/kind", ReasonInvalid}},
		{webhook.ErrConversionCount, rejection{inBody, "/data/count", ReasonInvalid}},
		{webhook.ErrConversionAhead, rejection{inBody, "/data/occurred_at", ReasonInTheFuture}},
		{webhook.ErrConversionOld, rejection{inBody, "/data/occurred_at", ReasonTooOld}},
		{fmt.Errorf("checked: %w", webhook.ErrConversionOld), rejection{inBody, "/data/occurred_at", ReasonTooOld}},
		{errors.New("a reader of another kind"), rejection{inBody, "", ReasonInvalid}},
		{nil, rejection{inBody, "", ReasonInvalid}},
	}
	for _, c := range cases {
		if got := payloadFaults(c.cause); len(got) != 1 || got[0] != c.want {
			t.Errorf("payloadFaults(%v) = %v, want %v", c.cause, got, c.want)
		}
	}
}

// The contract states the bounds of a conversion, and the store of the
// receptions keeps them: neither can move alone. The identifier of a
// source in the path and that of a link in the payload are written the
// same way, the one the server reads a source by.
func TestTheBoundsOfTheContractAreTheBoundsOfAConversion(t *testing.T) {
	document := loadContract(t)
	operation := document.Paths.Find(receptionsPath + "{source_id}").Post
	event := operation.RequestBody.Value.Content["application/json"].Schema.Value
	data := event.Properties["data"].Value

	if got, want := data.Properties["kind"].Value.Pattern, fmt.Sprintf("^[a-z0-9_]{1,%d}$", webhook.MaxConversionKindLength); got != want {
		t.Errorf("the contract writes a kind as %s, and the store as %s", got, want)
	}
	count := data.Properties["count"].Value
	if count.Min == nil || *count.Min != 1 || count.Max == nil || *count.Max != webhook.MaxConversionCount {
		t.Errorf("the contract bounds a count by %v and %v, and the store by 1 and %d", count.Min, count.Max, webhook.MaxConversionCount)
	}
	if got := data.Properties["link_id"].Value.Pattern; got != identifier.String() {
		t.Errorf("the contract writes the identifier of a link as %s, and the server as %s", got, identifier)
	}
	var source *openapi3.Parameter
	for _, parameter := range operation.Parameters {
		if parameter.Value.In == openapi3.ParameterInPath {
			source = parameter.Value
		}
	}
	if source == nil || source.Name != "source_id" || source.Schema.Value.Pattern != identifier.String() {
		t.Errorf("the contract does not write the identifier of a source in the path as the server reads it, %s", identifier)
	}
	// The three headers of a message are parameters of the operation.
	var headers []string
	for _, parameter := range operation.Parameters {
		if parameter.Value.In == openapi3.ParameterInHeader && parameter.Value.Required {
			headers = append(headers, parameter.Value.Name)
		}
	}
	if want := []string{webhook.HeaderID, webhook.HeaderTimestamp, webhook.HeaderSignature}; !slices.Equal(headers, want) {
		t.Errorf("the contract asks a message for the headers %v, want %v", headers, want)
	}
	// What the operation says of its limits is what the limits are. Its
	// description is read as one line, whatever width it is wrapped at.
	description := strings.Join(strings.Fields(operation.Description), " ")
	for _, said := range []string{
		fmt.Sprintf("at most %d kB", limits.WebhookMaxBodyBytes/1000),
		fmt.Sprintf("takes %d requests a minute", limits.WebhookReceptionsPerMinute),
		fmt.Sprintf("After %d requests in a minute to sources that do not exist", limits.WebhookReceptionsToNoSourcePerMinute),
		"within five minutes of the clock of the server (`401`)",
	} {
		if !strings.Contains(description, said) {
			t.Errorf("the description of the operation does not say %q", said)
		}
	}
	if webhook.Tolerance != 5*time.Minute {
		t.Errorf("the tolerance is %s, and the contract says five minutes", webhook.Tolerance)
	}
	if got, want := data.Properties["occurred_at"].Value.Description, fmt.Sprintf(
		"no more than five minutes ahead of the clock of the server and no more than %d days behind it",
		int(webhook.MaxConversionAge.Hours()/24)); !strings.Contains(got, want) {
		t.Errorf("the schema says of when a conversion occurred %q, want it to say %q", got, want)
	}
	// The path of a source is the path of the operation with its
	// identifier.
	if got, want := receptionPath(someSource), receptionsPath+someSource; got != want {
		t.Errorf("receptionPath = %s, want %s", got, want)
	}
	if document.Paths.Find(receptionsPath+"{source_id}").Post.OperationID != receiving {
		t.Errorf("the operation of %s{source_id} is not %s", receptionsPath, receiving)
	}
}

// The schema of the event is one file, which the contract refers to, the
// binary embeds and the server serves where the reference resolves to
// from the path of the document: a client that follows the reference from
// the document it was served finds the schema the server validates with.
func TestTheSchemaOfTheEventIsServedWhereItsReferenceResolves(t *testing.T) {
	document := loadContract(t)
	reference := document.Paths.Find(receptionsPath + "{source_id}").Post.RequestBody.Value.Content["application/json"].Schema.Ref
	if reference != contract.ConversionReported {
		t.Fatalf("the reception refers to %q, and the binary embeds %q", reference, contract.ConversionReported)
	}
	embedded, err := contract.Schema(contract.ConversionReported)
	if err != nil {
		t.Fatal(err)
	}
	url, _, _ := serve(t)
	const documentPath = "/v1/openapi.yaml"
	resolved := path.Join(path.Dir(documentPath), reference)

	response, body := call(t, http.MethodGet, url+resolved, nil)
	if response.status != http.StatusOK || !bytes.Equal(body, embedded) {
		t.Errorf("GET %s = %d with %d bytes, want 200 and the %d of the embedded file", resolved, response.status, len(body), len(embedded))
	}
	if got := response.header.Get("Content-Type"); got != "application/schema+json; charset=utf-8" {
		t.Errorf("the schema is served as %q", got)
	}
	// The document that is served carries the reference as it is written.
	_, served := call(t, http.MethodGet, url+documentPath, nil)
	if !bytes.Contains(served, []byte(`$ref: "`+reference+`"`)) {
		t.Errorf("the document that is served does not refer to %s", reference)
	}
	// Nothing else of the embedded files is served, and no key is asked.
	for _, other := range []string{"/v1/schemas/webhooks/", "/v1/schemas/webhooks/conversion.reported.v2.json", "/v1/schemas/openapi.yaml"} {
		if response, _ := call(t, http.MethodGet, url+other, nil); response.status != http.StatusNotFound {
			t.Errorf("GET %s = %d, want 404", other, response.status)
		}
	}
}

// A document whose reception takes no body, or more than one kind of body,
// is not one this server can read a conversion with: it does not start.
func TestTheReaderNeedsTheBodyTheContractGivesTheReception(t *testing.T) {
	cases := []struct {
		name   string
		change func(document *openapi3.T)
	}{
		{"no such operation", func(document *openapi3.T) {
			document.Paths.Find(receptionsPath + "{source_id}").Post.OperationID = "receive"
		}},
		{"no body", func(document *openapi3.T) { document.Paths.Find(receptionsPath + "{source_id}").Post.RequestBody = nil }},
		{"a body without a schema", func(document *openapi3.T) {
			document.Paths.Find(receptionsPath + "{source_id}").Post.RequestBody.Value.Content["application/json"].Schema = nil
		}},
		{"a body of another media type", func(document *openapi3.T) {
			content := document.Paths.Find(receptionsPath + "{source_id}").Post.RequestBody.Value.Content
			content["text/plain"] = content["application/json"]
			delete(content, "application/json")
		}},
		{"a second media type", func(document *openapi3.T) {
			content := document.Paths.Find(receptionsPath + "{source_id}").Post.RequestBody.Value.Content
			content["text/plain"] = content["application/json"]
		}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			document := loadContract(t)
			c.change(document)
			if read, err := conversionReader(document); err == nil || read != nil {
				t.Errorf("a reader was built: err = %v", err)
			}
		})
	}
	if _, err := ConversionReader(t.Context()); err != nil {
		t.Errorf("with the contract as it is: err = %v", err)
	}
}
