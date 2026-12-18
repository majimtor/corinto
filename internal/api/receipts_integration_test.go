//go:build integration

package api

import (
	"bytes"
	"crypto/rand"
	"encoding/json"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"
	"uuid"

	"github.com/majimtor/corinto/internal/auth"
	"github.com/majimtor/corinto/internal/limits"
	"github.com/majimtor/corinto/internal/link"
	"github.com/majimtor/corinto/internal/webhook"
)

// pageOfReceipts is what a page of receipts is answered with.
type pageOfReceipts struct {
	Items []struct {
		ID         string    `json:"id"`
		ReceivedAt time.Time `json:"received_at"`
		MessageID  *string   `json:"message_id"`
		BodyBytes  int       `json:"body_bytes"`
		Outcome    string    `json:"outcome"`
		Reason     *string   `json:"reason"`
		Conversion *struct {
			LinkID     string `json:"link_id"`
			Kind       string `json:"kind"`
			Day        string `json:"day"`
			Count      int    `json:"count"`
			Attributed bool   `json:"attributed"`
		} `json:"conversion"`
	} `json:"items"`
	NextCursor *string `json:"next_cursor"`
}

// said writes what a nullable text of an answer says, or "null".
func said(text *string) string {
	if text == nil {
		return "null"
	}
	return *text
}

// A source of a workspace shows what it was sent: one receipt for each
// message that was read, the latest first, with what became of it. The
// whole way, from the endpoint of the source to the listing, a page at a
// time, and for the workspace of the source alone.
func TestTheReceiptsOfASourceAreWhatItWasSent(t *testing.T) {
	o := newOutpost(t)
	now := o.moved.read()
	path := receptionPath(o.source.ID)
	key := o.key(t, o.owner, auth.ScopeWebhooksRead, auth.ScopeWebhooksWrite)
	stranger, err := webhook.NewSecret(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	nobody := uuid.NewV7().String()
	counted := event(o.link, "signup", now.Add(-26*time.Hour), 3)
	apart := event(nobody, "purchase", now, 9)
	other := []byte(`{"type":"click"}`)

	o.report(t, "msg_counted", counted)
	o.report(t, "msg_apart", apart)
	o.report(t, "msg_counted", apart)
	o.post(t, path, envelope(stranger, "msg_unsigned", now, counted), bytes.NewReader(counted))
	o.post(t, path, envelope(o.secret, "msg_late", now.Add(-time.Hour), counted), bytes.NewReader(counted))
	o.report(t, "msg_other", other)
	o.post(t, path, nil, bytes.NewReader(counted))
	// Refused before its body was read: it leaves no receipt.
	o.post(t, path, nil, bytes.NewReader(bytes.Repeat([]byte{' '}, limits.WebhookMaxBodyBytes+1)))

	yesterday := now.Add(-26 * time.Hour).Format(time.DateOnly)
	want := []string{
		fmt.Sprintf("null %d refused webhook_headers_invalid -", len(counted)),
		fmt.Sprintf("msg_other %d refused payload_invalid -", len(other)),
		fmt.Sprintf("msg_late %d refused timestamp_out_of_tolerance -", len(counted)),
		fmt.Sprintf("msg_unsigned %d refused signature_invalid -", len(counted)),
		fmt.Sprintf("msg_counted %d duplicate null -", len(apart)),
		fmt.Sprintf("msg_apart %d accepted null %s purchase %s 9 false", len(apart), nobody, now.Format(time.DateOnly)),
		fmt.Sprintf("msg_counted %d accepted null %s signup %s 3 true", len(counted), o.link, yesterday),
	}
	written := func(page pageOfReceipts) []string {
		var lines []string
		for _, item := range page.Items {
			line := fmt.Sprintf("%s %d %s %s", said(item.MessageID), item.BodyBytes, item.Outcome, said(item.Reason))
			if c := item.Conversion; c != nil {
				line += fmt.Sprintf(" %s %s %s %d %t", c.LinkID, c.Kind, c.Day, c.Count, c.Attributed)
			} else {
				line += " -"
			}
			lines = append(lines, line)
			if item.ID == "" || !item.ReceivedAt.Equal(now) || item.ReceivedAt.Location() != time.UTC {
				t.Errorf("the receipt of %s has the identifier %q and arrived at %s, want one and %s in UTC", said(item.MessageID), item.ID, item.ReceivedAt, now)
			}
		}
		return lines
	}
	receipts := "/v1/webhook-sources/" + o.source.ID + "/receipts"

	response, body := o.do(t, key, http.MethodGet, receipts, nil)
	if response.status != http.StatusOK {
		t.Fatalf("GET %s = %d %s", receipts, response.status, body)
	}
	whole := read[pageOfReceipts](t, body)
	if got := written(whole); !slices.Equal(got, want) || whole.NextCursor != nil {
		t.Errorf("the receipts are\n%s\nwant\n%s\nand no page after them", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
	// Every member is there for every receipt, null where it says nothing.
	var raw struct {
		Items []json.RawMessage `json:"items"`
	}
	if err := json.Unmarshal(body, &raw); err != nil {
		t.Fatal(err)
	}
	for _, item := range raw.Items {
		if got, want := fields(t, item), []string{"body_bytes", "conversion", "id", "message_id", "outcome", "reason", "received_at"}; !slices.Equal(got, want) {
			t.Errorf("a receipt has the members %v, want %v", got, want)
		}
	}
	// Nothing of a message but its identifier and its size is in it.
	if strings.Contains(string(body), "v1,") || strings.Contains(string(body), `"type"`) || strings.Contains(string(body), o.secret.Text()) {
		t.Errorf("the receipts carry something of a message: %s", body)
	}

	// A page at a time, by the cursor each page gives.
	var paged []string
	cursor := ""
	for pages := 1; ; pages++ {
		response, body := o.do(t, key, http.MethodGet, receipts+"?limit=3"+cursor, nil)
		if response.status != http.StatusOK {
			t.Fatalf("page %d = %d %s", pages, response.status, body)
		}
		page := read[pageOfReceipts](t, body)
		paged = append(paged, written(page)...)
		if page.NextCursor == nil {
			if pages != 3 || len(page.Items) != 1 {
				t.Errorf("the last page is the %dth and has %d receipts, want the third with one", pages, len(page.Items))
			}
			break
		}
		if len(page.Items) != 3 {
			t.Fatalf("page %d has %d receipts and a page after it, want 3", pages, len(page.Items))
		}
		cursor = "&cursor=" + *page.NextCursor
	}
	if !slices.Equal(paged, want) {
		t.Errorf("read a page at a time the receipts are\n%s", strings.Join(paged, "\n"))
	}

	// What is not a page.
	for name, c := range map[string]struct {
		query string
		want  rejection
	}{
		"no receipt at all":         {"?limit=0", rejection{inQuery, "limit", ReasonInvalid}},
		"101 receipts":              {"?limit=101", rejection{inQuery, "limit", ReasonInvalid}},
		"a cursor that is not one":  {"?cursor=not-a-cursor!", rejection{inQuery, "cursor", ReasonInvalid}},
		"a cursor of another thing": {"?cursor=" + cursorOf("checkout"), rejection{inQuery, "cursor", ReasonInvalid}},
	} {
		response, body := o.do(t, key, http.MethodGet, receipts+c.query, nil)
		if response.status != http.StatusBadRequest || !slices.Equal(rejected(t, body), []rejection{c.want}) {
			t.Errorf("%s = %d %s, want 400 with %v", name, response.status, body, c.want)
		}
	}
	if response, body := o.do(t, key, http.MethodGet, receipts+"?limit=100", nil); response.status != http.StatusOK {
		t.Errorf("the largest page = %d %s, want 200", response.status, body)
	}

	// Of the workspace of the source alone, and of a source that is there.
	foreign := o.key(t, o.workspace(t, link.WorkspaceDraft{Name: "Another"}), auth.ScopeWebhooksRead)
	for name, c := range map[string][2]string{
		"a key of another workspace": {foreign, receipts},
		"a source nobody has":        {key, "/v1/webhook-sources/" + nobody + "/receipts"},
		"what is not a source":       {key, "/v1/webhook-sources/checkout/receipts"},
	} {
		if response, body := o.do(t, c[0], http.MethodGet, c[1], nil); response.status != http.StatusNotFound || code(t, body) != CodeNotFound {
			t.Errorf("%s = %d %s, want 404 not_found", name, response.status, body)
		}
	}
	if response, body := o.do(t, key, http.MethodDelete, "/v1/webhook-sources/"+o.source.ID, nil); response.status != http.StatusNoContent {
		t.Fatalf("DELETE of the source = %d %s", response.status, body)
	}
	if response, body := o.do(t, key, http.MethodGet, receipts, nil); response.status != http.StatusNotFound || code(t, body) != CodeNotFound {
		t.Errorf("the receipts of a deleted source = %d %s, want 404 not_found", response.status, body)
	}
}

// cursorOf writes a position as the cursor of a page.
func cursorOf(position string) string {
	return cursor(position)
}

// dayOfReceptions is one day of the receptions of a source.
type dayOfReceptions struct {
	Day           string `json:"day"`
	Accepted      int64  `json:"accepted"`
	NotAttributed int64  `json:"not_attributed"`
	Duplicate     int64  `json:"duplicate"`
	Refused       struct {
		Headers   int64 `json:"webhook_headers_invalid"`
		Signature int64 `json:"signature_invalid"`
		Timestamp int64 `json:"timestamp_out_of_tolerance"`
		Payload   int64 `json:"payload_invalid"`
	} `json:"refused"`
	RefusedUnread struct {
		Disabled    int64 `json:"source_disabled"`
		TooLarge    int64 `json:"body_too_large"`
		RateLimited int64 `json:"rate_limited"`
	} `json:"refused_unread"`
}

// What became of the messages sent to a source is counted by the day they
// arrived: the ones that were read, and the ones that were refused before.
// The whole way, from the endpoint of the source to the answer.
func TestTheReceptionsOfASourceAreCountedByDay(t *testing.T) {
	o := newOutpost(t)
	now := o.moved.read()
	path := receptionPath(o.source.ID)
	key := o.key(t, o.owner, auth.ScopeWebhooksRead, auth.ScopeWebhooksWrite)
	stranger, err := webhook.NewSecret(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	sent := event(o.link, "signup", now, 1)
	large := bytes.Repeat([]byte{' '}, limits.WebhookMaxBodyBytes+1)
	receptions := "/v1/webhook-sources/" + o.source.ID + "/receptions"
	days := func(query string) []dayOfReceptions {
		t.Helper()
		// What the server counted in memory is written first, as it is
		// within a second.
		o.unreadCounts(t)
		response, body := o.do(t, key, http.MethodGet, receptions+query, nil)
		if response.status != http.StatusOK {
			t.Fatalf("GET %s%s = %d %s", receptions, query, response.status, body)
		}
		return read[struct {
			Days []dayOfReceptions `json:"days"`
		}](t, body).Days
	}

	// Yesterday: two messages, one of them twice, and a body over the
	// limit.
	o.moved.advance(-24 * time.Hour)
	yesterday := o.moved.read()
	o.report(t, "msg_1", event(o.link, "signup", yesterday, 1))
	o.report(t, "msg_1", event(o.link, "signup", yesterday, 1))
	o.report(t, "msg_2", event(uuid.NewV7().String(), "signup", yesterday, 1))
	o.post(t, path, nil, bytes.NewReader(large))
	// Today: one of each refusal, two bodies over the limit, and three
	// messages while the source is disabled.
	o.moved.advance(24 * time.Hour)
	o.report(t, "msg_3", sent)
	o.post(t, path, nil, bytes.NewReader(sent))
	o.post(t, path, envelope(stranger, "msg_4", now, sent), bytes.NewReader(sent))
	o.post(t, path, envelope(stranger, "msg_5", now, sent), bytes.NewReader(sent))
	o.post(t, path, envelope(o.secret, "msg_6", now.Add(-time.Hour), sent), bytes.NewReader(sent))
	o.report(t, "msg_7", []byte(`{"type":"click"}`))
	o.post(t, path, nil, bytes.NewReader(large))
	o.post(t, path, nil, bytes.NewReader(large))
	// And four over the limit of the source, as the server writes them
	// down: the limit itself has its own test.
	if _, err := o.pool.Exec(t.Context(),
		`INSERT INTO webhook_reception_counts (day, source_id, workspace_id, reason, receptions) VALUES ($1::date, $2::uuid, $3::uuid, 'rate_limited', 4)`,
		now, o.source.ID, o.owner); err != nil {
		t.Fatal(err)
	}
	if response, body := o.do(t, key, http.MethodPost, "/v1/webhook-sources/"+o.source.ID+"/disable", nil); response.status != http.StatusOK {
		t.Fatalf("disable = %d %s", response.status, body)
	}
	for range 3 {
		o.report(t, "msg_8", sent)
	}
	// Of another source, and of no source: in no answer about this one.
	another, anotherSecret := o.newSourceOf(t, o.owner, "Billing")
	o.post(t, receptionPath(another.ID), envelope(anotherSecret, "msg_1", now, sent), bytes.NewReader(sent))
	o.post(t, receptionPath(another.ID), nil, bytes.NewReader(large))
	o.post(t, receptionPath(uuid.NewV7().String()), nil, nil)

	var before, today dayOfReceptions
	before.Day, before.Accepted, before.NotAttributed, before.Duplicate = yesterday.Format(time.DateOnly), 2, 1, 1
	before.RefusedUnread.TooLarge = 1
	today.Day, today.Accepted = now.Format(time.DateOnly), 1
	today.Refused.Headers, today.Refused.Signature, today.Refused.Timestamp, today.Refused.Payload = 1, 2, 1, 1
	today.RefusedUnread.TooLarge, today.RefusedUnread.Disabled, today.RefusedUnread.RateLimited = 2, 3, 4

	if got := days("?days=2"); len(got) != 2 || got[0] != before || got[1] != today {
		t.Errorf("two days are\n%+v\nwant\n%+v\n%+v", got, before, today)
	}
	if got := days("?days=1"); len(got) != 1 || got[0] != today {
		t.Errorf("today is %+v, want %+v", got, today)
	}
	// Seven days unless asked, the oldest first, with zeros where nothing
	// arrived; and thirty at the most.
	week := days("")
	if len(week) != webhook.DefaultReceptionDays || week[5] != before || week[6] != today {
		t.Fatalf("unless asked there are %d days, the last two %+v; want %d with yesterday and today last", len(week), week[max(len(week)-2, 0):], webhook.DefaultReceptionDays)
	}
	for n, day := range week[:5] {
		if want := (dayOfReceptions{Day: now.AddDate(0, 0, n-6).Format(time.DateOnly)}); day != want {
			t.Errorf("day %d of the week is %+v, want %+v", n, day, want)
		}
	}
	if most := days(fmt.Sprintf("?days=%d", webhook.MaxReceptionDays)); len(most) != webhook.MaxReceptionDays || most[len(most)-1] != today {
		t.Errorf("the most days are %d, want %d with today last", len(most), webhook.MaxReceptionDays)
	}
	for name, query := range map[string]string{
		"no day": "?days=0", "a day too many": fmt.Sprintf("?days=%d", webhook.MaxReceptionDays+1), "days that are not a number": "?days=some",
	} {
		response, body := o.do(t, key, http.MethodGet, receptions+query, nil)
		if response.status != http.StatusBadRequest || !slices.Equal(rejected(t, body), []rejection{{inQuery, "days", ReasonInvalid}}) {
			t.Errorf("%s = %d %s, want 400 for its days", name, response.status, body)
		}
	}

	// Of the workspace of the source alone.
	foreign := o.key(t, o.workspace(t, link.WorkspaceDraft{Name: "Another"}), auth.ScopeWebhooksRead)
	for name, c := range map[string][2]string{
		"a key of another workspace": {foreign, receptions},
		"a source nobody has":        {key, "/v1/webhook-sources/" + uuid.NewV7().String() + "/receptions"},
	} {
		if response, body := o.do(t, c[0], http.MethodGet, c[1], nil); response.status != http.StatusNotFound || code(t, body) != CodeNotFound {
			t.Errorf("%s = %d %s, want 404 not_found", name, response.status, body)
		}
	}
}
