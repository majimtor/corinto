package webhook

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

const (
	// DefaultKinds is how many kinds the conversions of a link are told
	// apart by when it is not said how many.
	DefaultKinds = 20
	// MaxKinds is how many kinds they are told apart by at the most. The
	// rest are added up.
	MaxKinds = 100
)

// ErrKinds is a mistake of the caller, not of a request: the contract
// bounds how many kinds are asked for.
var ErrKinds = errors.New("the conversions of a link name from 1 to 100 kinds")

// KindShare is one kind, with the conversions reported of it.
type KindShare struct {
	Kind        string
	Conversions int64
}

// DayCount is the conversions reported for one UTC day.
type DayCount struct {
	// Day is the midnight, in UTC, that begins the day.
	Day         time.Time
	Conversions int64
}

// Conversions reads the conversions counted for the links. Whoever calls it
// has checked that the link is of the workspace that asks: the conversions
// are read by the link alone. A period is of whole UTC days, from the
// midnight that begins it, which is part of it, to the one that ends it,
// which is not: a conversion is counted for its day and for no hour.
type Conversions struct {
	pool *pgxpool.Pool
}

// NewConversions returns a reader of the conversions over a pool.
func NewConversions(pool *pgxpool.Pool) *Conversions {
	return &Conversions{pool: pool}
}

// ByKind returns the conversions reported for a link over a period: how
// many in all, the kinds with the most of them, the most reported first
// and at most limit of them, and how many the kinds it does not name add up
// to. Those are the kinds past limit and the ones past the kinds a link
// keeps for a day.
func (c *Conversions) ByKind(
	ctx context.Context, linkID string, from, to time.Time, limit int,
) (total int64, kinds []KindShare, other int64, err error) {
	if limit < 1 || limit > MaxKinds {
		return 0, nil, 0, ErrKinds
	}
	// The row of the kinds past the bound comes last: it is not a kind to
	// name, and it is in what the others add up to. Kinds with as many
	// conversions go by their bytes, which is one order in every database
	// whatever language it sorts text in.
	rows, err := c.pool.Query(ctx,
		`SELECT k.kind, k.conversions, (sum(k.conversions) OVER ())::bigint
		   FROM (SELECT kind, sum(conversions)::bigint AS conversions
		           FROM conversion_daily
		          WHERE link_id = $1::uuid AND day >= $2::date AND day < $3::date
		          GROUP BY kind) AS k
		  ORDER BY k.kind = $4, k.conversions DESC, k.kind COLLATE "C"
		  LIMIT $5`,
		linkID, from.UTC(), to.UTC(), OtherKinds, limit)
	if err != nil {
		return 0, nil, 0, fmt.Errorf("read the conversions of a link: %w", err)
	}
	var (
		share KindShare
		named int64
	)
	kinds = make([]KindShare, 0, limit)
	_, err = pgx.ForEachRow(rows, []any{&share.Kind, &share.Conversions, &total}, func() error {
		if share.Kind != OtherKinds {
			kinds = append(kinds, share)
			named += share.Conversions
		}
		return nil
	})
	if err != nil {
		return 0, nil, 0, fmt.Errorf("read the conversions of a link: %w", err)
	}
	return total, kinds, total - named, nil
}

// ByDay returns the conversions reported for a link on each UTC day of a
// period that has some, of every kind together, the earliest day first.
func (c *Conversions) ByDay(ctx context.Context, linkID string, from, to time.Time) ([]DayCount, error) {
	rows, err := c.pool.Query(ctx,
		`SELECT day, sum(conversions)::bigint
		   FROM conversion_daily
		  WHERE link_id = $1::uuid AND day >= $2::date AND day < $3::date
		  GROUP BY day ORDER BY day`,
		linkID, from.UTC(), to.UTC())
	if err != nil {
		return nil, fmt.Errorf("read the conversions of a link by day: %w", err)
	}
	var (
		days []DayCount
		of   DayCount
	)
	_, err = pgx.ForEachRow(rows, []any{&of.Day, &of.Conversions}, func() error {
		// A day is given as the one it is in UTC, wherever the process runs.
		year, month, day := of.Day.Date()
		days = append(days, DayCount{Day: time.Date(year, month, day, 0, 0, 0, 0, time.UTC), Conversions: of.Conversions})
		return nil
	})
	if err != nil {
		return nil, fmt.Errorf("read the conversions of a link by day: %w", err)
	}
	return days, nil
}
