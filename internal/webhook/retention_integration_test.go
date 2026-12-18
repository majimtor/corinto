//go:build integration

package webhook_test

import (
	"fmt"
	"testing"
	"time"

	"github.com/majimtor/corinto/internal/webhook"
)

// aged writes a refused receipt of the source of the ground that arrived
// at a moment.
func (g *ground) aged(t *testing.T, message string, at time.Time) {
	t.Helper()
	if _, err := g.pool.Exec(t.Context(),
		`INSERT INTO webhook_receipts (source_id, workspace_id, received_at, message_id, body_bytes, outcome, reason)
		 VALUES ($1::uuid, $2::uuid, $3, $4, 1, 'refused', 'payload_invalid')`, g.source.ID, g.owner, at, message); err != nil {
		t.Fatal(err)
	}
}

// A receipt is deleted when its message arrived before the moment, and not
// at it; a call deletes as many as it is told at the most, the oldest
// first, and says how many.
func TestOnlyTheReceiptsBeforeAMomentAreDeletedTheOldestFirst(t *testing.T) {
	g := newGround(t)
	moment := time.Date(2026, 10, 13, 10, 0, 0, 0, time.UTC)
	// Written in no order of time: the oldest are not the first rows.
	for _, i := range []int{3, 1, 5, 2, 4} {
		g.aged(t, fmt.Sprintf("msg_%d_hours_before", i), moment.Add(-time.Duration(i)*time.Hour))
	}
	g.aged(t, "msg_just_before", moment.Add(-time.Microsecond))
	g.aged(t, "msg_at_the_moment", moment)
	g.aged(t, "msg_after", moment.Add(time.Hour))
	left := func() []string {
		t.Helper()
		var messages []string
		for _, receipt := range g.receipts(t, g.source.ID) {
			messages = append(messages, receipt.message)
		}
		return messages
	}

	if deleted, err := webhook.DeleteReceipts(t.Context(), g.pool, moment, 2); err != nil || deleted != 2 {
		t.Fatalf("DeleteReceipts with room for two = %d, %v; want 2", deleted, err)
	}
	if got := fmt.Sprint(left()); got != "[msg_3_hours_before msg_1_hours_before msg_2_hours_before msg_just_before msg_at_the_moment msg_after]" {
		t.Errorf("after two the receipts left are %s, want every one but the two oldest", got)
	}
	if deleted, err := webhook.DeleteReceipts(t.Context(), g.pool, moment, 10); err != nil || deleted != 4 {
		t.Fatalf("DeleteReceipts with room for ten = %d, %v; want the 4 that are left before the moment", deleted, err)
	}
	if got := fmt.Sprint(left()); got != "[msg_at_the_moment msg_after]" {
		t.Errorf("the receipts left are %s, want the one at the moment and the one after it", got)
	}
	if deleted, err := webhook.DeleteReceipts(t.Context(), g.pool, moment, 10); err != nil || deleted != 0 {
		t.Errorf("DeleteReceipts with nothing due = %d, %v; want 0", deleted, err)
	}
}

// The conversions and the counts of the receptions are of days, and are
// deleted by whole days of UTC: the ones before a day go, whatever zone
// the day is given in, and the ones of the day itself stay.
func TestTheConversionsAndTheCountsBeforeADayAreDeleted(t *testing.T) {
	g := newGround(t)
	day := time.Date(2026, 10, 13, 0, 0, 0, 0, time.UTC)
	for n, kinds := range map[int][]string{-2: {"signup", "purchase"}, -1: {"signup", "purchase", "trial"}, 0: {"signup"}, 1: {"signup"}} {
		for _, kind := range kinds {
			g.insert(t, g.link, day.AddDate(0, 0, n), kind, 1)
		}
		if err := g.receptions.CountUnread(t.Context(), []webhook.UnreadCount{
			{Day: day.AddDate(0, 0, n), SourceID: g.source.ID, Reason: webhook.UnreadRateLimited, Receptions: 1},
			{Day: day.AddDate(0, 0, n), Reason: webhook.UnreadSourceNotFound, Receptions: 1},
		}); err != nil {
			t.Fatal(err)
		}
	}
	before := func(table string) int64 {
		return g.number(t, `SELECT count(*) FROM `+table+` WHERE day < $1::date`, day)
	}
	// Midnight in UTC is the evening before five hours to the west.
	west := day.In(time.FixedZone("", -5*3600))

	if deleted, err := webhook.DeleteConversions(t.Context(), g.pool, west, 2); err != nil || deleted != 2 || before("conversion_daily") != 3 {
		t.Fatalf("DeleteConversions with room for two = %d, %v, with %d left before the day; want 2 and 3", deleted, err, before("conversion_daily"))
	}
	if deleted, err := webhook.DeleteConversions(t.Context(), g.pool, west, 10); err != nil || deleted != 3 {
		t.Fatalf("DeleteConversions with room for ten = %d, %v; want the 3 that are left", deleted, err)
	}
	if left := g.number(t, `SELECT count(*) FROM conversion_daily`); before("conversion_daily") != 0 || left != 2 {
		t.Errorf("%d conversions are left, %d of them before the day; want the 2 of the day and of the day after", left, before("conversion_daily"))
	}

	if deleted, err := webhook.DeleteReceptionCounts(t.Context(), g.pool, west); err != nil || deleted != 4 {
		t.Fatalf("DeleteReceptionCounts = %d, %v; want the 4 of the two days before, of a source and of none", deleted, err)
	}
	if left := g.number(t, `SELECT count(*) FROM webhook_reception_counts`); before("webhook_reception_counts") != 0 || left != 4 {
		t.Errorf("%d counts are left, %d of them before the day; want the 4 of the day and of the day after", left, before("webhook_reception_counts"))
	}
}

// The conversions of a link that was deleted are deleted, as many in a
// call as it is told at the most, and those of every other link stay: the
// ones of a disabled link among them.
func TestOnlyTheConversionsOfDeletedLinksAreErased(t *testing.T) {
	g := newGround(t)
	day := time.Date(2026, 11, 10, 0, 0, 0, 0, time.UTC)
	gone, disabled := g.newLink(t, g.owner, "summer-sale"), g.newLink(t, g.owner, "winter-sale")
	for _, linkID := range []string{g.link, gone, disabled} {
		for _, kind := range []string{"signup", "purchase", "trial"} {
			g.insert(t, linkID, day, kind, 1)
		}
	}
	if _, err := g.pool.Exec(t.Context(), `UPDATE links SET state = 'disabled' WHERE id = $1::uuid`, disabled); err != nil {
		t.Fatal(err)
	}
	if _, err := g.pool.Exec(t.Context(),
		`UPDATE links SET state = 'deleted', destination = NULL, resolved_destination = NULL WHERE id = $1::uuid`, gone); err != nil {
		t.Fatal(err)
	}
	of := func(linkID string) int64 {
		return g.number(t, `SELECT count(*) FROM conversion_daily WHERE link_id = $1::uuid`, linkID)
	}

	if deleted, err := webhook.DeleteConversionsOfDeletedLinks(t.Context(), g.pool, 2); err != nil || deleted != 2 || of(gone) != 1 {
		t.Fatalf("with room for two = %d, %v, with %d left of the deleted link; want 2 and 1", deleted, err, of(gone))
	}
	if deleted, err := webhook.DeleteConversionsOfDeletedLinks(t.Context(), g.pool, 2); err != nil || deleted != 1 {
		t.Fatalf("the second call = %d, %v; want the one that was left", deleted, err)
	}
	if of(gone) != 0 || of(g.link) != 3 || of(disabled) != 3 {
		t.Errorf("the deleted link has %d rows, the link %d and the disabled one %d; want 0, 3 and 3", of(gone), of(g.link), of(disabled))
	}
	if deleted, err := webhook.DeleteConversionsOfDeletedLinks(t.Context(), g.pool, 2); err != nil || deleted != 0 {
		t.Errorf("with nothing to erase = %d, %v; want 0", deleted, err)
	}
}

// The four fail when the database does.
func TestNothingOfTheReceptionsIsDeletedWithoutTheDatabase(t *testing.T) {
	g := newGround(t)
	moment := time.Date(2026, 10, 13, 0, 0, 0, 0, time.UTC)
	g.pool.Close()
	for name, remove := range map[string]func() (int, error){
		"DeleteReceipts":    func() (int, error) { return webhook.DeleteReceipts(t.Context(), g.pool, moment, 10) },
		"DeleteConversions": func() (int, error) { return webhook.DeleteConversions(t.Context(), g.pool, moment, 10) },
		"DeleteConversionsOfDeletedLinks": func() (int, error) {
			return webhook.DeleteConversionsOfDeletedLinks(t.Context(), g.pool, 10)
		},
		"DeleteReceptionCounts": func() (int, error) { return webhook.DeleteReceptionCounts(t.Context(), g.pool, moment) },
	} {
		if deleted, err := remove(); err == nil || deleted != 0 {
			t.Errorf("%s without the database = %d, %v; want an error and nothing deleted", name, deleted, err)
		}
	}
}
