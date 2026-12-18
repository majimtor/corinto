package webhook

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/jackc/pgx/v5/pgxpool"
)

const (
	// MaxReceiptsPage is the most receipts one page of a listing has.
	MaxReceiptsPage = 100

	// DefaultReceptionDays is how many days the receptions of a source are
	// counted for when it is not said how many.
	DefaultReceptionDays = 7
	// MaxReceptionDays is how many days they are counted for at the most:
	// the days whose receipts are all kept, since an identifier is
	// remembered for thirty (PLAN.md section 6).
	MaxReceptionDays = 30
)

// Mistakes of the caller, not of a request: the contract bounds both.
var (
	// ErrReceiptsPage means that a page was asked for with a size outside
	// its bounds, or after something that is not a receipt.
	ErrReceiptsPage = errors.New("a page of receipts has from 1 to 100 of them and begins after a receipt")
	// ErrReceptionDays means that the receptions were asked for a number
	// of days outside their bounds.
	ErrReceptionDays = errors.New("the receptions of a source are counted for 1 to 30 days")
)

// Reported is what an accepted message reported, as its receipt keeps it.
type Reported struct {
	// LinkID is the link the message named, which may be that of no link.
	LinkID string
	Kind   string
	// Day is the midnight, in UTC, that begins the day the conversions
	// occurred on.
	Day   time.Time
	Count int
	// Attributed says whether the conversions were counted for the link.
	Attributed bool
}

// A Receipt is the record of one reception that was accepted, was a
// duplicate or was refused after its body was read
// (docs/delivery-semantics.md, section "Conversions").
type Receipt struct {
	ID         string
	ReceivedAt time.Time
	// MessageID is the identifier of the message as its sender wrote it,
	// and empty for a reception refused for its headers.
	MessageID string
	BodyBytes int
	Outcome   Outcome
	// Reason is why a refused reception was, and empty for any other.
	Reason Reason
	// Reported is what an accepted reception reported, and nil for any
	// other.
	Reported *Reported
}

// ReceptionDay is what became of the receptions of a source on one UTC
// day.
type ReceptionDay struct {
	// Day is the midnight, in UTC, that begins the day.
	Day time.Time
	// Accepted counts the accepted receptions, the ones that were not
	// attributed among them, and NotAttributed those alone.
	Accepted, NotAttributed int64
	Duplicate               int64
	// Refused counts the receptions refused after their body was read, by
	// their reason, and Unread the ones refused before, by theirs.
	Refused map[Reason]int64
	Unread  map[Unread]int64
}

// Receipts reads what the sources of a workspace received: the receipts,
// and the counts of each day. Every read is of one source of one
// workspace, and a source of another workspace is no source.
type Receipts struct {
	pool *pgxpool.Pool
	now  func() time.Time
}

// NewReceipts returns a reader of the receipts over a pool. now is the
// clock that says which day is today; everything but a test passes
// time.Now.
func NewReceipts(pool *pgxpool.Pool, now func() time.Time) *Receipts {
	return &Receipts{pool: pool, now: now}
}

// has says whether a workspace has a source, and returns the source as the
// database reads it. What is not an identifier is read as none, and no row
// has it.
func (r *Receipts) has(ctx context.Context, workspaceID, sourceID string) (pgtype.UUID, error) {
	workspace, _ := parseID(workspaceID)
	source, _ := parseID(sourceID)
	var found bool
	err := r.pool.QueryRow(ctx,
		`SELECT true FROM webhook_sources WHERE id = $1 AND workspace_id = $2`, source, workspace).Scan(&found)
	if errors.Is(err, pgx.ErrNoRows) {
		return pgtype.UUID{}, ErrSourceNotFound
	}
	if err != nil {
		return pgtype.UUID{}, fmt.Errorf("read the source of the receipts: %w", err)
	}
	return source, nil
}

// List returns up to limit receipts of a source, the latest first,
// starting before the receipt whose identifier is before; an empty before
// starts at the latest. It also says whether there are more before them.
// The order is that of the identifiers, which the database generates in
// time order: a receipt written while the pages are read is later than
// every page still to come, and is in none of them.
func (r *Receipts) List(ctx context.Context, workspaceID, sourceID, before string, limit int) ([]Receipt, bool, error) {
	source, err := r.has(ctx, workspaceID, sourceID)
	if err != nil {
		return nil, false, err
	}
	if limit < 1 || limit > MaxReceiptsPage {
		return nil, false, ErrReceiptsPage
	}
	// The identifier that sorts after every generated one.
	start := pgtype.UUID{Valid: true}
	for i := range start.Bytes {
		start.Bytes[i] = 0xff
	}
	if before != "" {
		var ok bool
		if start, ok = parseID(before); !ok {
			return nil, false, ErrReceiptsPage
		}
	}
	// One more than asked for: whether it is there is the answer to whether
	// there are more.
	rows, err := r.pool.Query(ctx,
		`SELECT id, received_at, coalesce(message_id, ''), body_bytes, outcome, coalesce(reason, ''),
		        link_id, kind, day, conversions, attributed
		   FROM webhook_receipts
		  WHERE source_id = $1 AND id < $2
		  ORDER BY id DESC LIMIT $3`, source, start, limit+1)
	if err != nil {
		return nil, false, fmt.Errorf("list the receipts: %w", err)
	}
	receipts, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (Receipt, error) {
		var (
			receipt     Receipt
			id, link    pgtype.UUID
			kind        *string
			day         *time.Time
			conversions *int
			attributed  *bool
		)
		err := row.Scan(&id, &receipt.ReceivedAt, &receipt.MessageID, &receipt.BodyBytes, &receipt.Outcome, &receipt.Reason,
			&link, &kind, &day, &conversions, &attributed)
		if err != nil {
			return Receipt{}, err
		}
		receipt.ID, receipt.ReceivedAt = id.String(), receipt.ReceivedAt.UTC()
		// The schema keeps what was reported whole, or nothing of it.
		if link.Valid {
			year, month, date := day.Date()
			receipt.Reported = &Reported{
				LinkID: link.String(), Kind: *kind, Day: time.Date(year, month, date, 0, 0, 0, 0, time.UTC),
				Count: *conversions, Attributed: *attributed,
			}
		}
		return receipt, nil
	})
	if err != nil {
		return nil, false, fmt.Errorf("list the receipts: %w", err)
	}
	if len(receipts) > limit {
		return receipts[:limit], true, nil
	}
	return receipts, false, nil
}

// Days returns what became of the receptions of a source on each of its
// last days, today by the clock of the reader included, the oldest first.
// A day on which nothing arrived is there, with zeros. The receptions that
// left a receipt are counted from their receipts, by the day they arrived
// on in UTC; the ones refused before their body was read, from the counts
// of each day, which are written within a second of being taken.
func (r *Receipts) Days(ctx context.Context, workspaceID, sourceID string, days int) ([]ReceptionDay, error) {
	source, err := r.has(ctx, workspaceID, sourceID)
	if err != nil {
		return nil, err
	}
	if days < 1 || days > MaxReceptionDays {
		return nil, ErrReceptionDays
	}
	now := r.now().UTC()
	today := time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, time.UTC)
	first := today.AddDate(0, 0, -(days - 1))

	span := make([]ReceptionDay, days)
	at := make(map[int64]*ReceptionDay, days)
	for n := range span {
		span[n] = ReceptionDay{Day: first.AddDate(0, 0, n), Refused: map[Reason]int64{}, Unread: map[Unread]int64{}}
		at[span[n].Day.Unix()] = &span[n]
	}
	// The day of a moment is the one of UTC, whatever zone the session of
	// the database is in.
	rows, err := r.pool.Query(ctx,
		`SELECT (received_at AT TIME ZONE 'UTC')::date, outcome, coalesce(reason, ''),
		        count(*)::bigint, (count(*) FILTER (WHERE attributed IS FALSE))::bigint
		   FROM webhook_receipts
		  WHERE source_id = $1 AND received_at >= $2 AND received_at < $3
		  GROUP BY 1, 2, 3`, source, first, today.AddDate(0, 0, 1))
	if err != nil {
		return nil, fmt.Errorf("count the receipts of a source: %w", err)
	}
	var (
		day                 time.Time
		outcome             Outcome
		reason              string
		receptions, unbound int64
	)
	_, err = pgx.ForEachRow(rows, []any{&day, &outcome, &reason, &receptions, &unbound}, func() error {
		// Every row is of a day of the span: the statement asks for no
		// other.
		of := at[midnight(day)]
		switch outcome {
		case Accepted:
			of.Accepted, of.NotAttributed = receptions, unbound
		case Duplicate:
			of.Duplicate = receptions
		case Refused:
			of.Refused[Reason(reason)] = receptions
		}
		return nil
	})
	if err != nil {
		return nil, fmt.Errorf("count the receipts of a source: %w", err)
	}
	rows, err = r.pool.Query(ctx,
		`SELECT day, reason, receptions FROM webhook_reception_counts
		  WHERE source_id = $1 AND day >= $2::date AND day <= $3::date`, source, first, today)
	if err != nil {
		return nil, fmt.Errorf("read the counts of the receptions of a source: %w", err)
	}
	_, err = pgx.ForEachRow(rows, []any{&day, &reason, &receptions}, func() error {
		at[midnight(day)].Unread[Unread(reason)] = receptions
		return nil
	})
	if err != nil {
		return nil, fmt.Errorf("read the counts of the receptions of a source: %w", err)
	}
	return span, nil
}

// midnight returns the moment that begins in UTC the day a date of the
// database names, as the seconds a day of a span is found by.
func midnight(date time.Time) int64 {
	year, month, day := date.Date()
	return time.Date(year, month, day, 0, 0, 0, 0, time.UTC).Unix()
}
