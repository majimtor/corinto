//go:build integration

package webhook_test

import (
	"crypto/rand"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"slices"
	"testing"
	"time"
	"uuid"

	"github.com/majimtor/corinto/internal/webhook"
)

// sent is one receipt as a test expects it: everything but its identifier.
type sent struct {
	message string
	size    int
	at      time.Time
	outcome webhook.Outcome
	reason  webhook.Reason
	// reported is what an accepted message said, or nil.
	reported *webhook.Reported
}

// same says whether a receipt is the one a test expects.
func same(got webhook.Receipt, want sent) bool {
	if got.ID == "" || got.MessageID != want.message || got.BodyBytes != want.size || !got.ReceivedAt.Equal(want.at) ||
		got.ReceivedAt.Location() != time.UTC || got.Outcome != want.outcome || got.Reason != want.reason {
		return false
	}
	if (got.Reported == nil) != (want.reported == nil) {
		return false
	}
	return got.Reported == nil || *got.Reported == *want.reported
}

// The receipts of a source are listed the latest first, a page at a time,
// each with what its message was and what became of it, and what an
// accepted one reported. A page begins where the one before ended, however
// many receipts are written meanwhile, and the listing is of one source of
// one workspace.
func TestTheReceiptsOfASourceAreListedTheLatestFirst(t *testing.T) {
	g := newGround(t)
	receipts := webhook.NewReceipts(g.pool, g.clock.Now)
	start := g.clock.Now()
	day := time.Date(start.Year(), start.Month(), start.Day(), 0, 0, 0, 0, time.UTC)
	nobody := uuid.NewV7().String()
	stranger := newSecret(t, rand.Reader)

	// One message of each kind there is, a minute apart.
	var want []sent
	send := func(expect sent, headers http.Header, body []byte) {
		t.Helper()
		g.clock.move(time.Minute)
		expect.at, expect.size = g.clock.Now(), len(body)
		if got := g.take(t, headers, body); got.Outcome != expect.outcome || got.Reason != expect.reason {
			t.Fatalf("the message %q = %+v, want %s %s", expect.message, got, expect.outcome, expect.reason)
		}
		want = append(want, expect)
	}
	counted := reporting(t, g.link, "signup", start.Add(-50*time.Hour), 3)
	apart := reporting(t, nobody, "purchase", start, 9)
	send(sent{message: "msg_counted", outcome: webhook.Accepted,
		reported: &webhook.Reported{LinkID: g.link, Kind: "signup", Day: day.AddDate(0, 0, -2), Count: 3, Attributed: true}},
		signed(g.secrets[0], "msg_counted", g.clock.Now().Add(time.Minute), counted), counted)
	send(sent{message: "msg_apart", outcome: webhook.Accepted,
		reported: &webhook.Reported{LinkID: nobody, Kind: "purchase", Day: day, Count: 9, Attributed: false}},
		signed(g.secrets[0], "msg_apart", g.clock.Now().Add(time.Minute), apart), apart)
	send(sent{message: "msg_counted", outcome: webhook.Duplicate},
		signed(g.secrets[0], "msg_counted", g.clock.Now().Add(time.Minute), apart), apart)
	send(sent{message: "msg_unsigned", outcome: webhook.Refused, reason: webhook.ReasonSignature},
		signed(stranger, "msg_unsigned", g.clock.Now().Add(time.Minute), counted), counted)
	send(sent{message: "msg_late", outcome: webhook.Refused, reason: webhook.ReasonTimestamp},
		signed(g.secrets[0], "msg_late", g.clock.Now().Add(-time.Hour), counted), counted)
	send(sent{message: "msg_other", outcome: webhook.Refused, reason: webhook.ReasonPayload},
		signed(g.secrets[0], "msg_other", g.clock.Now().Add(time.Minute), []byte(`{"type":"click"}`)), []byte(`{"type":"click"}`))
	// A message refused for its headers is not known to have an identifier.
	send(sent{outcome: webhook.Refused, reason: webhook.ReasonHeaders}, http.Header{}, []byte("x"))
	slices.Reverse(want)

	all, more, err := receipts.List(t.Context(), g.owner, g.source.ID, "", webhook.MaxReceiptsPage)
	if err != nil || more || len(all) != len(want) {
		t.Fatalf("List = %d receipts, more %t, %v; want the %d there are and no more", len(all), more, err, len(want))
	}
	for i := range want {
		if !same(all[i], want[i]) {
			t.Errorf("receipt %d is %+v (reported %+v), want %+v (reported %+v)", i, all[i], all[i].Reported, want[i], want[i].reported)
		}
	}

	// A page at a time, with receipts written between two pages: every
	// receipt once, in order, and none of the new ones.
	var paged []webhook.Receipt
	before := ""
	for page := 0; ; page++ {
		got, more, err := receipts.List(t.Context(), g.owner, g.source.ID, before, 3)
		if err != nil {
			t.Fatal(err)
		}
		paged = append(paged, got...)
		if wantMore := len(paged) < len(want); more != wantMore || (wantMore && len(got) != 3) {
			t.Fatalf("page %d has %d receipts and says more = %t, with %d of %d read", page, len(got), more, len(paged), len(want))
		}
		if !more {
			break
		}
		before = got[len(got)-1].ID
		g.send(t, fmt.Sprintf("msg_between_%d", page), reporting(t, g.link, "signup", g.clock.Now(), 1))
	}
	if !slices.EqualFunc(paged, all, func(a, b webhook.Receipt) bool { return a.ID == b.ID }) {
		t.Errorf("read a page at a time the receipts are not the %d there were, each once and in order", len(all))
	}
	if now, _, err := receipts.List(t.Context(), g.owner, g.source.ID, "", webhook.MaxReceiptsPage); err != nil || len(now) != len(want)+2 {
		t.Errorf("after two more messages there are %d receipts (%v), want %d", len(now), err, len(want)+2)
	}

	// The bounds of a page, and what is not a place to begin at.
	for name, c := range map[string]struct {
		before string
		limit  int
	}{
		"no receipt at all": {"", 0}, "a receipt too many": {"", webhook.MaxReceiptsPage + 1}, "a negative number": {"", -1},
		"a place that is not a receipt": {"msg_counted", 3},
	} {
		if _, _, err := receipts.List(t.Context(), g.owner, g.source.ID, c.before, c.limit); !errors.Is(err, webhook.ErrReceiptsPage) {
			t.Errorf("%s: err = %v, want %v", name, err, webhook.ErrReceiptsPage)
		}
	}
	if one, more, err := receipts.List(t.Context(), g.owner, g.source.ID, "", 1); err != nil || !more || len(one) != 1 {
		t.Errorf("a page of one = %d receipts, more %t, %v", len(one), more, err)
	}
	// A page as large as what there is has all of it, and nothing after.
	if full, more, err := receipts.List(t.Context(), g.owner, g.source.ID, "", len(want)+2); err != nil || more || len(full) != len(want)+2 {
		t.Errorf("a page of exactly what there is = %d receipts, more %t, %v; want the %d and no more", len(full), more, err, len(want)+2)
	}
	// Before the oldest there is nothing, and that is not an error.
	if none, more, err := receipts.List(t.Context(), g.owner, g.source.ID, all[len(all)-1].ID, 3); err != nil || more || len(none) != 0 {
		t.Errorf("before the oldest receipt: %d receipts, more %t, %v", len(none), more, err)
	}

	// Of one source of one workspace: another source has its own, a source
	// without receipts has none, and a source of another workspace is no
	// source.
	other, otherSecrets := g.newSource(t, g.owner, "Billing")
	empty, _ := g.newSource(t, g.owner, "Unused")
	body := reporting(t, g.link, "signup", g.clock.Now(), 1)
	if _, err := g.receptions.Receive(t.Context(), other, otherSecrets, signed(otherSecrets[0], "msg_counted", g.clock.Now(), body), body); err != nil {
		t.Fatal(err)
	}
	if got, _, err := receipts.List(t.Context(), g.owner, other.ID, "", 10); err != nil || len(got) != 1 || got[0].Outcome != webhook.Accepted {
		t.Errorf("the other source has %d receipts (%v), want its one", len(got), err)
	}
	if got, more, err := receipts.List(t.Context(), g.owner, empty.ID, "", 10); err != nil || more || len(got) != 0 {
		t.Errorf("a source that was sent nothing has %d receipts, more %t, %v", len(got), more, err)
	}
	another := workspace(t, g.pool, 5)
	for name, c := range map[string][2]string{
		"a source of another workspace": {another, g.source.ID},
		"a source nobody has":           {g.owner, nobody},
		"what is not a source":          {g.owner, "checkout"},
		"what is not a workspace":       {"acme", g.source.ID},
	} {
		if _, _, err := receipts.List(t.Context(), c[0], c[1], "", 10); !errors.Is(err, webhook.ErrSourceNotFound) {
			t.Errorf("the receipts of %s: err = %v, want %v", name, err, webhook.ErrSourceNotFound)
		}
		if _, err := receipts.Days(t.Context(), c[0], c[1], 7); !errors.Is(err, webhook.ErrSourceNotFound) {
			t.Errorf("the days of %s: err = %v, want %v", name, err, webhook.ErrSourceNotFound)
		}
	}
}

// What became of the messages of a source is counted by the day they
// arrived, in UTC, for as many of the last days as asked: the ones that
// left a receipt from their receipts, and the ones refused before their
// body was read from the counts of each day. A day on which nothing
// arrived is there, and what is of another source, of no source or of an
// earlier day is not.
func TestTheReceptionsOfASourceAreCountedByTheDayTheyArrived(t *testing.T) {
	g := newGround(t)
	receipts := webhook.NewReceipts(g.pool, g.clock.Now)
	start := g.clock.Now()
	today := time.Date(start.Year(), start.Month(), start.Day(), 0, 0, 0, 0, time.UTC)
	day := func(n int) time.Time { return today.AddDate(0, 0, n) }
	stranger := newSecret(t, rand.Reader)
	nobody := uuid.NewV7().String()
	other, otherSecrets := g.newSource(t, g.owner, "Billing")
	n := 0
	message := func() string { n++; return fmt.Sprintf("msg_%d", n) }
	accept := func(linkID string) {
		t.Helper()
		if got := g.send(t, message(), reporting(t, linkID, "signup", g.clock.Now(), 1)); got.Outcome != webhook.Accepted {
			t.Fatalf("a message = %+v, want it accepted", got)
		}
	}
	refuse := func(reason webhook.Reason) {
		t.Helper()
		body := reporting(t, g.link, "signup", g.clock.Now(), 1)
		headers := signed(g.secrets[0], message(), g.clock.Now(), body)
		switch reason {
		case webhook.ReasonHeaders:
			headers = http.Header{}
		case webhook.ReasonSignature:
			headers = signed(stranger, message(), g.clock.Now(), body)
		case webhook.ReasonTimestamp:
			headers = signed(g.secrets[0], message(), g.clock.Now().Add(-time.Hour), body)
		case webhook.ReasonPayload:
			body = []byte(`{"type":"click"}`)
			headers = signed(g.secrets[0], message(), g.clock.Now(), body)
		}
		if got := g.take(t, headers, body); got.Reason != reason {
			t.Fatalf("a message = %+v, want it refused for %s", got, reason)
		}
	}
	at := func(moment time.Time) { g.clock.move(moment.Sub(g.clock.Now())) }

	// Three days ago, which a span of three days does not reach.
	at(day(-3).Add(12 * time.Hour))
	accept(g.link)
	// Two days ago: from its first second to its last.
	at(day(-2))
	accept(g.link)
	accept(nobody)
	at(day(-1).Add(-time.Second))
	accept(g.link)
	g.send(t, "msg_1", reporting(t, g.link, "signup", g.clock.Now(), 1))
	// Yesterday: one refusal of each reason, and two of one.
	at(day(-1).Add(8 * time.Hour))
	for _, reason := range []webhook.Reason{
		webhook.ReasonHeaders, webhook.ReasonSignature, webhook.ReasonTimestamp, webhook.ReasonPayload, webhook.ReasonSignature,
	} {
		refuse(reason)
	}
	// Today, and a message to another source.
	at(day(0))
	accept(g.link)
	at(start)
	body := reporting(t, g.link, "signup", start, 1)
	for i := range 4 {
		id := fmt.Sprintf("msg_other_%d", i)
		if _, err := g.receptions.Receive(t.Context(), other, otherSecrets, signed(otherSecrets[0], id, start, body), body); err != nil {
			t.Fatal(err)
		}
	}
	// What was refused before its body was read, as the server counts it.
	if err := g.receptions.CountUnread(t.Context(), []webhook.UnreadCount{
		{Day: day(-3), SourceID: g.source.ID, Reason: webhook.UnreadRateLimited, Receptions: 1000},
		{Day: day(-2), SourceID: g.source.ID, Reason: webhook.UnreadRateLimited, Receptions: 5},
		{Day: day(-1), SourceID: g.source.ID, Reason: webhook.UnreadSourceDisabled, Receptions: 3},
		{Day: day(0), SourceID: g.source.ID, Reason: webhook.UnreadBodyTooLarge, Receptions: 2},
		{Day: day(0), SourceID: g.source.ID, Reason: webhook.UnreadRateLimited, Receptions: 7},
		{Day: day(0), SourceID: other.ID, Reason: webhook.UnreadBodyTooLarge, Receptions: 400},
		{Day: day(0), Reason: webhook.UnreadSourceNotFound, Receptions: 9000},
	}); err != nil {
		t.Fatal(err)
	}

	type counts struct {
		day                                time.Time
		accepted, notAttributed, duplicate int64
		refused                            map[webhook.Reason]int64
		unread                             map[webhook.Unread]int64
	}
	want := []counts{
		{day: day(-2), accepted: 3, notAttributed: 1, duplicate: 1,
			refused: map[webhook.Reason]int64{}, unread: map[webhook.Unread]int64{webhook.UnreadRateLimited: 5}},
		{day: day(-1), refused: map[webhook.Reason]int64{
			webhook.ReasonHeaders: 1, webhook.ReasonSignature: 2, webhook.ReasonTimestamp: 1, webhook.ReasonPayload: 1,
		}, unread: map[webhook.Unread]int64{webhook.UnreadSourceDisabled: 3}},
		{day: day(0), accepted: 1, refused: map[webhook.Reason]int64{},
			unread: map[webhook.Unread]int64{webhook.UnreadBodyTooLarge: 2, webhook.UnreadRateLimited: 7}},
	}
	check := func(name string, got []webhook.ReceptionDay, want []counts) {
		t.Helper()
		if len(got) != len(want) {
			t.Fatalf("%s: %d days, want %d", name, len(got), len(want))
		}
		for i, w := range want {
			g := got[i]
			if !g.Day.Equal(w.day) || g.Day.Location() != time.UTC || g.Accepted != w.accepted || g.NotAttributed != w.notAttributed ||
				g.Duplicate != w.duplicate || !maps.Equal(g.Refused, w.refused) || !maps.Equal(g.Unread, w.unread) {
				t.Errorf("%s, day %d: %+v, want %+v", name, i, g, w)
			}
		}
	}
	got, err := receipts.Days(t.Context(), g.owner, g.source.ID, 3)
	if err != nil {
		t.Fatal(err)
	}
	check("three days", got, want)
	if got, err = receipts.Days(t.Context(), g.owner, g.source.ID, 1); err != nil {
		t.Fatal(err)
	}
	check("today alone", got, want[2:])

	// As many days as may be asked for: the ones before these are there
	// too, with what arrived three days ago and zeros before that.
	whole, err := receipts.Days(t.Context(), g.owner, g.source.ID, webhook.MaxReceptionDays)
	if err != nil || len(whole) != webhook.MaxReceptionDays {
		t.Fatalf("the most days = %d days, %v; want %d", len(whole), err, webhook.MaxReceptionDays)
	}
	check("the last three of the most days", whole[len(whole)-3:], want)
	if earlier := whole[len(whole)-4]; earlier.Accepted != 1 || earlier.Unread[webhook.UnreadRateLimited] != 1000 || !earlier.Day.Equal(day(-3)) {
		t.Errorf("three days ago: %+v, want one accepted and 1,000 over the limit", earlier)
	}
	for _, empty := range whole[:len(whole)-4] {
		if empty.Accepted != 0 || empty.Duplicate != 0 || len(empty.Refused) != 0 || len(empty.Unread) != 0 {
			t.Errorf("the day %s has something: %+v", empty.Day, empty)
		}
	}
	if !whole[0].Day.Equal(day(1 - webhook.MaxReceptionDays)) {
		t.Errorf("the first of the most days is %s, want %s", whole[0].Day, day(1-webhook.MaxReceptionDays))
	}
	for _, days := range []int{0, -1, webhook.MaxReceptionDays + 1} {
		if _, err := receipts.Days(t.Context(), g.owner, g.source.ID, days); !errors.Is(err, webhook.ErrReceptionDays) {
			t.Errorf("%d days: err = %v, want %v", days, err, webhook.ErrReceptionDays)
		}
	}

	// Today is the day of the clock of the reader. A message that arrives
	// at the next midnight is of tomorrow: a reader whose clock is a second
	// behind does not count it, and at midnight the span has moved to it.
	at(day(1))
	accept(g.link)
	at(day(1).Add(-time.Second))
	if got, err = receipts.Days(t.Context(), g.owner, g.source.ID, 3); err != nil {
		t.Fatal(err)
	}
	check("a second before midnight", got, want)
	at(day(1))
	if got, err = receipts.Days(t.Context(), g.owner, g.source.ID, 3); err != nil {
		t.Fatal(err)
	}
	check("at midnight", got, append(slices.Clone(want[1:]),
		counts{day: day(1), accepted: 1, refused: map[webhook.Reason]int64{}, unread: map[webhook.Unread]int64{}}))
}
