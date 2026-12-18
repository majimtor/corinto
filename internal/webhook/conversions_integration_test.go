//go:build integration

package webhook_test

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/majimtor/corinto/internal/webhook"
)

// kindsOf returns the conversions counted for a link on a day, by the kind
// they are counted under.
func (g *ground) kindsOf(t *testing.T, linkID string, day time.Time) map[string]int64 {
	t.Helper()
	rows, err := g.pool.Query(context.WithoutCancel(t.Context()),
		`SELECT kind, conversions FROM conversion_daily WHERE link_id = $1::uuid AND day = $2::date`, linkID, day)
	if err != nil {
		t.Fatal(err)
	}
	found := make(map[string]int64)
	var (
		kind        string
		conversions int64
	)
	if _, err := pgx.ForEachRow(rows, []any{&kind, &conversions}, func() error {
		found[kind] = conversions
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	return found
}

// numbered returns the name of the nth kind of a test.
func numbered(n int) string {
	return fmt.Sprintf("kind_%02d", n)
}

// PLAN.md section 5: a link keeps a bounded number of kinds for a day, and
// the conversions of a kind that comes after them are counted under one
// name with the others. The bound is of a link and of a day, a kind the
// link keeps goes on being counted under its own name, and no conversion
// is lost: the link and the day add up to what their receipts report.
func TestAKindPastTheOnesALinkKeepsForADayIsCountedWithTheOthers(t *testing.T) {
	g := newGround(t)
	today := g.clock.Now()
	yesterday := today.Add(-24 * time.Hour)
	const kept, sent = webhook.MaxKindsPerLinkAndDay, webhook.MaxKindsPerLinkAndDay + 5

	// One kind after another, the nth with n conversions.
	want := map[string]int64{}
	var reported int64
	for n := 1; n <= sent; n++ {
		if got := g.send(t, fmt.Sprintf("msg_%d", n), reporting(t, g.link, numbered(n), today, n)); got.Outcome != webhook.Accepted || !got.Attributed {
			t.Fatalf("the message of kind %d = %+v, want it accepted and attributed", n, got)
		}
		reported += int64(n)
		if n <= kept {
			want[numbered(n)] = int64(n)
		} else {
			want[webhook.OtherKinds] += int64(n)
		}
	}
	if got := g.kindsOf(t, g.link, today); !maps.Equal(got, want) {
		t.Fatalf("after %d kinds the link has %v, want the first %d by their name and the rest together: %v", sent, got, kept, want)
	}

	// A kind the link keeps is still counted under its name, and one it
	// does not keep is still counted with the others.
	g.send(t, "msg_again_kept", reporting(t, g.link, numbered(5), today, 100))
	g.send(t, "msg_again_other", reporting(t, g.link, numbered(kept+3), today, 1000))
	g.send(t, "msg_new", reporting(t, g.link, "one_more", today, 7))
	want[numbered(5)] += 100
	want[webhook.OtherKinds] += 1000 + 7
	reported += 100 + 1000 + 7
	if got := g.kindsOf(t, g.link, today); !maps.Equal(got, want) {
		t.Errorf("with the bound reached the link has %v, want %v", got, want)
	}

	// The bound is of a day and of a link: another day of the link and
	// another link have their own.
	other := g.newLink(t, g.owner, "summer-sale")
	for n := 1; n <= kept; n++ {
		g.send(t, fmt.Sprintf("msg_yesterday_%d", n), reporting(t, g.link, "y_"+numbered(n), yesterday, 1))
		g.send(t, fmt.Sprintf("msg_other_%d", n), reporting(t, other, "o_"+numbered(n), today, 1))
	}
	g.send(t, "msg_yesterday_over", reporting(t, g.link, "y_over", yesterday, 3))
	g.send(t, "msg_other_over", reporting(t, other, "o_over", today, 4))
	for name, c := range map[string]struct {
		link string
		day  time.Time
		over int64
	}{"yesterday": {g.link, yesterday, 3}, "the other link": {other, today, 4}} {
		got := g.kindsOf(t, c.link, c.day)
		if len(got) != kept+1 || got[webhook.OtherKinds] != c.over {
			t.Errorf("%s has %d kinds and %d conversions with the others, want %d kinds by their name and %d with the others",
				name, len(got), got[webhook.OtherKinds], kept, c.over)
		}
	}
	if got := g.kindsOf(t, g.link, today); !maps.Equal(got, want) {
		t.Errorf("the kinds of another day and of another link changed the ones of the link today: %v, want %v", got, want)
	}

	// The receipt of a conversion counted with the others keeps the kind
	// that was reported, and the link and the day add up to their receipts.
	if got := g.number(t, `SELECT count(*) FROM webhook_receipts WHERE kind = $1 AND conversions = 1000 AND attributed`, numbered(kept+3)); got != 1 {
		t.Errorf("%d receipts keep the kind that was reported and counted with the others, want 1", got)
	}
	if got := g.number(t, `SELECT count(*) FROM webhook_receipts WHERE kind = $1`, webhook.OtherKinds); got != 0 {
		t.Errorf("%d receipts say that their kind is %s", got, webhook.OtherKinds)
	}
	counted := g.number(t, `SELECT coalesce(sum(conversions), 0) FROM conversion_daily WHERE link_id = $1::uuid AND day = $2::date`, g.link, today)
	receipts := g.number(t,
		`SELECT coalesce(sum(conversions), 0) FROM webhook_receipts WHERE link_id = $1::uuid AND day = $2::date AND attributed`, g.link, today)
	if counted != reported || receipts != reported {
		t.Errorf("the link has %d conversions today and its receipts report %d, want both to be %d", counted, receipts, reported)
	}

	// No source can report the name the others are counted under.
	if got := g.send(t, "msg_named_other", reporting(t, g.link, webhook.OtherKinds, today, 1)); got.Outcome != webhook.Refused ||
		got.Reason != webhook.ReasonPayload || !errors.Is(got.Cause, webhook.ErrConversionKind) {
		t.Errorf("a message that reports the kind %s = %+v, want it refused for its kind", webhook.OtherKinds, got)
	}
}

// New kinds of one link and day that arrive at once are given their place
// one at a time: the link ends with as many kinds as it keeps and no more,
// and nothing that was reported is lost. The messages are held at the
// first thing each does, the reading of the link, and let go together:
// otherwise the first to arrive has ended before the others have a
// connection to begin with.
func TestTheKindsOfALinkStayWithinTheirBoundWhenTheyArriveAtOnce(t *testing.T) {
	g := newGround(t)
	today := g.clock.Now()
	const kept = webhook.MaxKindsPerLinkAndDay
	for n := 1; n < kept; n++ {
		g.send(t, fmt.Sprintf("msg_%d", n), reporting(t, g.link, numbered(n), today, 1))
	}
	holder, err := g.pool.Begin(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = holder.Rollback(context.WithoutCancel(t.Context())) }()
	if _, err := holder.Exec(t.Context(), `SELECT FROM links WHERE id = $1::uuid FOR UPDATE`, g.link); err != nil {
		t.Fatal(err)
	}

	// Room for one kind, and two new ones at once. A pool has four
	// connections on the smallest machine: the one that holds them, one
	// for each message and the one this test asks with how many wait.
	const atOnce = 2
	var sending []<-chan taken
	for n := range atOnce {
		sending = append(sending, g.sendApart(t, fmt.Sprintf("msg_new_%d", n), reporting(t, g.link, "new_"+numbered(n), today, 10)))
	}
	g.waiting(t, atOnce)
	if err := holder.Rollback(t.Context()); err != nil {
		t.Fatal(err)
	}
	for _, sent := range sending {
		if got := <-sent; got.err != nil || got.reception.Outcome != webhook.Accepted {
			t.Fatalf("a message sent at once = %+v, %v; want it accepted", got.reception, got.err)
		}
	}
	got := g.kindsOf(t, g.link, today)
	if len(got) != kept+1 || got[webhook.OtherKinds] != (atOnce-1)*10 {
		t.Errorf("the link has %d kinds and %d conversions with the others, want %d kinds by their name and %d with the others: %v",
			len(got)-1, got[webhook.OtherKinds], kept, (atOnce-1)*10, got)
	}
}

// The same, one step at a time. Two messages bring two new kinds and there
// is room for one. The first is held while it writes its kind, by a row of
// the test that it has to wait for; the second has to wait for the first,
// and when its turn comes the link is full: its kind is counted with the
// others. Without the turn the second would have counted the kinds before
// the first wrote its own, and both would have a place.
func TestTwoNewKindsAtOnceAreGivenTheirPlaceOneAtATime(t *testing.T) {
	g := newGround(t)
	today := g.clock.Now()
	const kept = webhook.MaxKindsPerLinkAndDay
	for n := 1; n < kept; n++ {
		g.send(t, fmt.Sprintf("msg_%d", n), reporting(t, g.link, numbered(n), today, 1))
	}
	holder, err := g.pool.Begin(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = holder.Rollback(context.WithoutCancel(t.Context())) }()
	if _, err := holder.Exec(t.Context(),
		`INSERT INTO conversion_daily (link_id, workspace_id, day, kind, conversions) VALUES ($1::uuid, $2::uuid, $3::date, 'first', 1)`,
		g.link, g.owner, today); err != nil {
		t.Fatal(err)
	}

	first := g.sendApart(t, "msg_first", reporting(t, g.link, "first", today, 10))
	g.waiting(t, 1)
	second := g.sendApart(t, "msg_second", reporting(t, g.link, "second", today, 100))
	// Both wait: the first for the row, the second for the first.
	g.waiting(t, 2)
	select {
	case early := <-second:
		t.Fatalf("the second kind was given its place while the first was being written: %+v (%v)", early.reception, early.err)
	default:
	}
	if err := holder.Rollback(t.Context()); err != nil {
		t.Fatal(err)
	}
	for _, sent := range []<-chan taken{first, second} {
		if got := <-sent; got.err != nil || got.reception.Outcome != webhook.Accepted {
			t.Fatalf("a message = %+v, %v; want it accepted", got.reception, got.err)
		}
	}
	got := g.kindsOf(t, g.link, today)
	if _, named := got["second"]; got["first"] != 10 || named || got[webhook.OtherKinds] != 100 || len(got) != kept+1 {
		t.Errorf("the link has %v, want the first kind by its name with 10 conversions and the 100 of the second with the others", got)
	}
}

// Two messages bring the same new kind at once, and there is room for one
// kind. The second finds the kind there when its turn comes: it is counted
// under that name, and not with the others for having come when the link
// was full. The test holds the first in the middle, by a row of its own
// that the first has to wait for, so that the second has looked for the
// kind before the first has written it.
func TestAKindThatArrivesTwiceAtOnceIsOneKind(t *testing.T) {
	g := newGround(t)
	today := g.clock.Now()
	const kept = webhook.MaxKindsPerLinkAndDay
	for n := 1; n < kept; n++ {
		g.send(t, fmt.Sprintf("msg_%d", n), reporting(t, g.link, numbered(n), today, 1))
	}
	holder, err := g.pool.Begin(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = holder.Rollback(context.WithoutCancel(t.Context())) }()
	if _, err := holder.Exec(t.Context(),
		`INSERT INTO conversion_daily (link_id, workspace_id, day, kind, conversions) VALUES ($1::uuid, $2::uuid, $3::date, 'twice', 1)`,
		g.link, g.owner, today); err != nil {
		t.Fatal(err)
	}

	first := g.sendApart(t, "msg_first", reporting(t, g.link, "twice", today, 10))
	g.waiting(t, 1)
	second := g.sendApart(t, "msg_second", reporting(t, g.link, "twice", today, 100))
	g.waiting(t, 2)
	// The row that held them was never there.
	if err := holder.Rollback(t.Context()); err != nil {
		t.Fatal(err)
	}
	for _, sent := range []<-chan taken{first, second} {
		if got := <-sent; got.err != nil || got.reception.Outcome != webhook.Accepted {
			t.Fatalf("a message = %+v, %v; want it accepted", got.reception, got.err)
		}
	}
	got := g.kindsOf(t, g.link, today)
	if _, others := got[webhook.OtherKinds]; got["twice"] != 110 || others || len(got) != kept {
		t.Errorf("the link has %v, want %d kinds, the new one with the 110 conversions of both messages", got, kept)
	}
}

// insert writes rows of the aggregate straight into the database, for a
// test of what reads them.
func (g *ground) insert(t *testing.T, linkID string, day time.Time, kind string, conversions int64) {
	t.Helper()
	if _, err := g.pool.Exec(t.Context(),
		`INSERT INTO conversion_daily (link_id, workspace_id, day, kind, conversions) VALUES ($1::uuid, $2::uuid, $3::date, $4, $5)`,
		linkID, g.owner, day, kind, conversions); err != nil {
		t.Fatal(err)
	}
}

// The conversions of a link over a period of whole days: how many in all,
// the kinds with the most first, at most as many as asked for, and what
// the rest add up to, with the kinds a link did not keep among them. The
// period has its first day and not its last, and is of one link.
func TestTheConversionsOfALinkAreReadByKind(t *testing.T) {
	g := newGround(t)
	conversions := webhook.NewConversions(g.pool)
	first := time.Date(2026, 11, 10, 0, 0, 0, 0, time.UTC)
	day := func(n int) time.Time { return first.AddDate(0, 0, n) }
	other := g.newLink(t, g.owner, "summer-sale")

	g.insert(t, g.link, day(0), "signup", 30)
	g.insert(t, g.link, day(1), "signup", 12)
	g.insert(t, g.link, day(1), "purchase", 50)
	g.insert(t, g.link, day(2), "trial", 5)
	// Three kinds with as many conversions, which go by their bytes: a
	// digit, then an underscore, then a letter.
	g.insert(t, g.link, day(2), "a_tie", 9)
	g.insert(t, g.link, day(2), "_tie", 9)
	g.insert(t, g.link, day(2), "1_tie", 9)
	// The kinds the link did not keep, on two days: more than any kind,
	// and named by none.
	g.insert(t, g.link, day(1), webhook.OtherKinds, 400)
	g.insert(t, g.link, day(2), webhook.OtherKinds, 100)
	// Outside the period, and of another link.
	g.insert(t, g.link, day(-1), "signup", 1000)
	g.insert(t, g.link, day(3), "signup", 2000)
	g.insert(t, other, day(1), "signup", 4000)

	share := func(kind string, n int64) webhook.KindShare { return webhook.KindShare{Kind: kind, Conversions: n} }
	whole := []webhook.KindShare{
		share("purchase", 50), share("signup", 42), share("1_tie", 9), share("_tie", 9), share("a_tie", 9), share("trial", 5),
	}
	const total = 50 + 42 + 27 + 5 + 500
	cases := []struct {
		name     string
		from, to time.Time
		limit    int
		total    int64
		kinds    []webhook.KindShare
		other    int64
	}{
		{"every kind", day(0), day(3), 100, total, whole, 500},
		{"as many kinds as there are", day(0), day(3), 6, total, whole, 500},
		{"the default", day(0), day(3), webhook.DefaultKinds, total, whole, 500},
		{"the first two", day(0), day(3), 2, total, whole[:2], total - 92},
		{"the first, and a tie cut in two", day(0), day(3), 4, total, whole[:4], total - 110},
		{"one kind", day(0), day(3), 1, total, whole[:1], total - 50},
		{"the first day alone", day(0), day(1), 20, 30, []webhook.KindShare{share("signup", 30)}, 0},
		{"a day that has kinds the link did not keep", day(1), day(2), 20, 462, []webhook.KindShare{share("purchase", 50), share("signup", 12)}, 400},
		// Midnight in UTC is the evening before five hours to the west.
		{"a period given in another zone", day(0).In(time.FixedZone("", -5*3600)), day(1).In(time.FixedZone("", -5*3600)), 20,
			30, []webhook.KindShare{share("signup", 30)}, 0},
		{"days with nothing", day(5), day(9), 20, 0, []webhook.KindShare{}, 0},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			total, kinds, rest, err := conversions.ByKind(t.Context(), g.link, c.from, c.to, c.limit)
			if err != nil {
				t.Fatal(err)
			}
			if total != c.total || rest != c.other || !slices.Equal(kinds, c.kinds) || kinds == nil {
				t.Errorf("ByKind = %d in all, %v and %d more; want %d, %v and %d", total, kinds, rest, c.total, c.kinds, c.other)
			}
		})
	}
	for _, limit := range []int{0, -1, webhook.MaxKinds + 1} {
		if _, _, _, err := conversions.ByKind(t.Context(), g.link, day(0), day(3), limit); !errors.Is(err, webhook.ErrKinds) {
			t.Errorf("ByKind with a limit of %d: err = %v, want %v", limit, err, webhook.ErrKinds)
		}
	}
	if _, _, _, err := conversions.ByKind(t.Context(), g.link, day(0), day(3), webhook.MaxKinds); err != nil {
		t.Errorf("ByKind with the largest limit: err = %v", err)
	}

	// By day: every kind together, the days with conversions and no other,
	// the earliest first.
	days, err := conversions.ByDay(t.Context(), g.link, day(0), day(3))
	want := []webhook.DayCount{{Day: day(0), Conversions: 30}, {Day: day(1), Conversions: 462}, {Day: day(2), Conversions: 132}}
	if err != nil || !slices.Equal(days, want) {
		t.Errorf("ByDay = %v, %v; want %v", days, err, want)
	}
	if days, err := conversions.ByDay(t.Context(), g.link, day(1), day(2)); err != nil || !slices.Equal(days, want[1:2]) {
		t.Errorf("ByDay of one day = %v, %v; want %v", days, err, want[1:2])
	}
	west := time.FixedZone("", -5*3600)
	if days, err := conversions.ByDay(t.Context(), g.link, day(1).In(west), day(2).In(west)); err != nil || !slices.Equal(days, want[1:2]) {
		t.Errorf("ByDay of one day given in another zone = %v, %v; want %v", days, err, want[1:2])
	}
	if days, err := conversions.ByDay(t.Context(), g.link, day(5), day(9)); err != nil || len(days) != 0 {
		t.Errorf("ByDay of days with nothing = %v, %v; want none", days, err)
	}
	for _, d := range days {
		if d.Day.Location() != time.UTC {
			t.Errorf("the day %s is not given in UTC", d.Day)
		}
	}
}

// The readers fail when the database does, and say what they were reading.
func TestTheConversionsAreNotReadWithoutTheDatabase(t *testing.T) {
	g := newGround(t)
	conversions := webhook.NewConversions(g.pool)
	day := time.Date(2026, 11, 10, 0, 0, 0, 0, time.UTC)
	g.pool.Close()
	if _, _, _, err := conversions.ByKind(t.Context(), g.link, day, day.AddDate(0, 0, 1), 20); err == nil {
		t.Error("ByKind read without the database")
	}
	if _, err := conversions.ByDay(t.Context(), g.link, day, day.AddDate(0, 0, 1)); err == nil {
		t.Error("ByDay read without the database")
	}
}
