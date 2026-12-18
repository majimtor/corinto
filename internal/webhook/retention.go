package webhook

import (
	"context"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
)

// ReceiptsFor is how long a receipt is kept from the moment its message
// arrived, and with it the identifier of an accepted message: PLAN.md
// section 6 gives the days. A message sent again under the same identifier
// after that is accepted and counted again (docs/delivery-semantics.md,
// declared limits of conversions).
const ReceiptsFor = 30 * 24 * time.Hour

// What the retention run deletes of the receptions. Each of the four
// deletes a number of rows at the most and returns how many it deleted,
// and the run calls it until it comes back short.

// DeleteReceipts deletes receipts of messages that arrived before a
// moment, of every source and of every outcome.
func DeleteReceipts(ctx context.Context, pool *pgxpool.Pool, before time.Time, limit int) (int, error) {
	deleted, err := pool.Exec(ctx,
		`DELETE FROM webhook_receipts
		  WHERE id IN (SELECT id FROM webhook_receipts WHERE received_at < $1 ORDER BY received_at LIMIT $2)`, before, limit)
	if err != nil {
		return 0, fmt.Errorf("delete receipts: %w", err)
	}
	return int(deleted.RowsAffected()), nil
}

// DeleteConversions deletes conversions counted for the days before a day,
// given as its midnight in UTC.
func DeleteConversions(ctx context.Context, pool *pgxpool.Pool, before time.Time, limit int) (int, error) {
	deleted, err := pool.Exec(ctx,
		`DELETE FROM conversion_daily
		  WHERE ctid IN (SELECT ctid FROM conversion_daily WHERE day < $1::date LIMIT $2)`, before.UTC(), limit)
	if err != nil {
		return 0, fmt.Errorf("delete conversions: %w", err)
	}
	return int(deleted.RowsAffected()), nil
}

// DeleteConversionsOfDeletedLinks deletes conversions counted for links
// that were deleted since: deleting a link erases its figures, and this is
// where the ones of this package go. No conversion is counted for a
// deleted link (statement C5), so what one run deletes does not come back.
func DeleteConversionsOfDeletedLinks(ctx context.Context, pool *pgxpool.Pool, limit int) (int, error) {
	deleted, err := pool.Exec(ctx,
		`DELETE FROM conversion_daily
		  WHERE ctid IN (SELECT c.ctid FROM conversion_daily AS c JOIN links AS l ON l.id = c.link_id
		                  WHERE l.state = 'deleted' LIMIT $1)`, limit)
	if err != nil {
		return 0, fmt.Errorf("delete the conversions of deleted links: %w", err)
	}
	return int(deleted.RowsAffected()), nil
}

// DeleteReceptionCounts deletes the counts of the receptions refused
// before their body was read, for the days before a day, given as its
// midnight in UTC. They are a few rows for each day, and are deleted at
// once.
func DeleteReceptionCounts(ctx context.Context, pool *pgxpool.Pool, before time.Time) (int, error) {
	deleted, err := pool.Exec(ctx, `DELETE FROM webhook_reception_counts WHERE day < $1::date`, before.UTC())
	if err != nil {
		return 0, fmt.Errorf("delete the counts of the receptions: %w", err)
	}
	return int(deleted.RowsAffected()), nil
}
