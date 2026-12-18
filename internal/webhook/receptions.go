package webhook

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/majimtor/corinto/internal/postgres"
)

// The bounds of what a message reports (PLAN.md section 6). The contract of
// the event states them to whoever sends one. They are kept here too, so
// that nothing is counted that the aggregates were not made for.
const (
	// MaxConversionKindLength is the longest kind of a conversion, in
	// characters.
	MaxConversionKindLength = 40
	// MaxConversionCount is the most conversions that one message stands
	// for.
	MaxConversionCount = 1000
	// MaxConversionAge is how long before the clock a conversion may have
	// occurred.
	MaxConversionAge = 30 * 24 * time.Hour
)

// What the conversions of a link are told apart by (PLAN.md section 5).
const (
	// MaxKindsPerLinkAndDay is how many kinds the conversions of one link
	// are counted under for one UTC day. A kind is text that a source
	// writes: without a bound, a source could have a row kept for every
	// message it sends.
	MaxKindsPerLinkAndDay = 20
	// OtherKinds is what the conversions of the kinds past that bound are
	// counted under. No source can report it: a kind has no parenthesis.
	OtherKinds = "(other)"

	// turnOfTheKinds is the first number of the lock under which a kind
	// that a link does not have yet for a day is given its place: a key of
	// its own kind, apart from the other locks of the database.
	turnOfTheKinds = 0x6b696e64 // "kind"
)

// Why what a message reports is not counted. The first three are of a
// value that does not have its form, which the contract refuses before
// they do. The last two are of the moment the conversion occurred at, set
// against the clock, which no schema can state.
var (
	ErrConversionLink  = errors.New("the link of a conversion does not have the form of an identifier")
	ErrConversionKind  = errors.New("the kind of a conversion has between 1 and 40 characters of a-z, 0-9 and underscore")
	ErrConversionCount = errors.New("a message stands for between 1 and 1,000 conversions")
	// ErrConversionAhead means that the conversion occurred later than the
	// clock admits: further ahead than the timestamp of a message may be.
	ErrConversionAhead = errors.New("the conversion occurred in the future")
	// ErrConversionOld means that the conversion occurred more than
	// MaxConversionAge ago.
	ErrConversionOld = errors.New("the conversion occurred too long ago")
)

// A Conversion is what a message reports: that a number of conversions of
// one kind followed a link at some moment (PLAN.md section 6). It is what
// its source says, and nothing here checks that it happened.
type Conversion struct {
	// LinkID is the identifier of the link, as the source wrote it. It may
	// be that of no link.
	LinkID string
	Kind   string
	// OccurredAt is when the source says the conversion happened. The day
	// it is counted on is the one of this moment in UTC.
	OccurredAt time.Time
	// Count is how many conversions the message stands for.
	Count int
}

// check says whether a conversion may be counted at a moment, and returns
// its link as the database reads it.
func (c Conversion) check(now time.Time) (pgtype.UUID, error) {
	link, ok := parseID(c.LinkID)
	if !ok {
		return pgtype.UUID{}, ErrConversionLink
	}
	if c.Kind == "" || len(c.Kind) > MaxConversionKindLength {
		return pgtype.UUID{}, ErrConversionKind
	}
	for i := range len(c.Kind) {
		if b := c.Kind[i]; (b < 'a' || b > 'z') && (b < '0' || b > '9') && b != '_' {
			return pgtype.UUID{}, ErrConversionKind
		}
	}
	if c.Count < 1 || c.Count > MaxConversionCount {
		return pgtype.UUID{}, ErrConversionCount
	}
	// The clocks of a source and of this side disagree by as much as the
	// timestamp of a message is allowed to: a conversion that occurred a
	// moment ago by the clock of its source is not in the future.
	if c.OccurredAt.Sub(now) > Tolerance {
		return pgtype.UUID{}, ErrConversionAhead
	}
	if now.Sub(c.OccurredAt) > MaxConversionAge {
		return pgtype.UUID{}, ErrConversionOld
	}
	return link, nil
}

// A Reader reads what the body of a message reports. What a body has to be
// is said by the contract of the event, which is not of this package:
// whoever takes the messages gives the reader that knows it. A body that
// the reader fails on is a payload that is not valid, whatever the error.
type Reader func(body []byte) (Conversion, error)

// Outcome is what became of a reception.
type Outcome string

// The outcomes of a reception that left a receipt
// (docs/delivery-semantics.md, section "Conversions"). They are repeated in
// the schema, which refuses any other.
const (
	// Accepted means that the conversion is durable and, unless it is not
	// attributed, counted.
	Accepted Outcome = "accepted"
	// Duplicate means that the source had already used the identifier in
	// an accepted reception: nothing was counted.
	Duplicate Outcome = "duplicate"
	// Refused means that nothing was counted, and the identifier of the
	// message stays free.
	Refused Outcome = "refused"
)

// Reason is why a reception was refused after its body was read. Each is
// the code that its sender is answered with (PLAN.md section 6), and they
// are repeated in the schema, which refuses any other.
type Reason string

// The reasons, in the order in which a message is checked.
const (
	ReasonHeaders   Reason = "webhook_headers_invalid"
	ReasonSignature Reason = "signature_invalid"
	ReasonTimestamp Reason = "timestamp_out_of_tolerance"
	ReasonPayload   Reason = "payload_invalid"
)

// A Reception is what became of a message that reached a source.
type Reception struct {
	Outcome Outcome
	// Reason is why a refused reception was, and empty for any other.
	Reason Reason
	// Cause is the error that refused it: ErrHeaders, ErrSignature or
	// ErrTimestamp, the error of the reader, or one of the errors of what a
	// message reports.
	Cause error
	// Attributed says whether an accepted reception was counted for the
	// link it names. One that names no link of the workspace of the
	// source, or a deleted one, is accepted and counts for none.
	Attributed bool
}

// Receptions takes the messages that reach the sources: it verifies each,
// counts once the conversion it reports and keeps a receipt of what became
// of it (docs/delivery-semantics.md, section "Conversions").
type Receptions struct {
	pool *pgxpool.Pool
	read Reader
	now  func() time.Time
}

// NewReceptions returns the receptions of a database. The reader is the one
// of the contract of the event, and now is the clock that a timestamp and
// the moment of a conversion are set against; everything but a test passes
// time.Now.
func NewReceptions(pool *pgxpool.Pool, read Reader, now func() time.Time) *Receptions {
	return &Receptions{pool: pool, read: read, now: now}
}

// Receive takes a message that reached a source, with its headers and its
// body as they arrived, and returns what became of it. The source and its
// secrets are the ones Signing gave for the endpoint.
//
// The message is checked in the order of the answers: its headers, its
// signature, its timestamp and then what it reports, so that a body is read
// only when the holder of a secret signed it. Every outcome leaves a
// receipt. A refused reception leaves nothing else, and its identifier
// stays free. An accepted one writes its receipt and adds its conversion to
// the aggregate of its link, day and kind in one transaction: both are
// there or neither is. One whose identifier the source has used in an
// accepted reception is a duplicate and counts nothing, also when the
// other is being accepted at this moment: it waits for it.
//
// An error means that nothing was written, receipt included, and that the
// same message can be sent again. It is ErrSourceNotFound when the source
// was deleted while the message was being taken.
func (r *Receptions) Receive(
	ctx context.Context, source Source, secrets []Secret, headers http.Header, body []byte,
) (Reception, error) {
	to, ok := parseID(source.ID)
	owner, ok2 := parseID(source.WorkspaceID)
	if !ok || !ok2 {
		return Reception{}, ErrSourceNotFound
	}
	arrived := arrival{source: to, workspace: owner, at: r.now(), size: len(body)}

	envelope, err := ParseHeaders(headers)
	if err != nil {
		return r.refuse(ctx, arrived, ReasonHeaders, err)
	}
	// From here on the receipt names the message. Until the signature is
	// checked the identifier is only what a header says, and the receipt
	// that keeps it says as much: refused, for its signature.
	arrived.message = envelope.ID
	if err := envelope.Verify(body, secrets, arrived.at); err != nil {
		if errors.Is(err, ErrTimestamp) {
			return r.refuse(ctx, arrived, ReasonTimestamp, err)
		}
		return r.refuse(ctx, arrived, ReasonSignature, err)
	}
	conversion, err := r.read(body)
	if err != nil {
		return r.refuse(ctx, arrived, ReasonPayload, err)
	}
	link, err := conversion.check(arrived.at)
	if err != nil {
		return r.refuse(ctx, arrived, ReasonPayload, err)
	}
	return r.count(ctx, arrived, link, conversion)
}

// arrival is what every receipt says of its reception: to which source it
// came, when, and how large it was.
type arrival struct {
	source, workspace pgtype.UUID
	at                time.Time
	// message is the identifier of the message, and empty when the headers
	// did not give one.
	message string
	size    int
}

// counted is what the receipt of an accepted reception keeps of what it
// reported.
type counted struct {
	link pgtype.UUID
	kind string
	// day is the midnight, in UTC, that begins the day the conversion
	// occurred on.
	day         time.Time
	conversions int
	attributed  bool
}

// executor is what writing a receipt asks of a pool or of a transaction.
type executor interface {
	Exec(ctx context.Context, sql string, arguments ...any) (pgconn.CommandTag, error)
}

// The receipt of every outcome is written by this statement. The pair of
// source and identifier is unique among the accepted receipts, so the
// receipt of an accepted reception is not written when the source has used
// the identifier in another: the insert waits for that one to commit, and
// then does nothing. No other receipt is held back by it.
const writeReceipt = `
INSERT INTO webhook_receipts (source_id, workspace_id, received_at, message_id, body_bytes, outcome, reason,
                              link_id, kind, day, conversions, attributed)
VALUES ($1, $2, $3, nullif($4, ''), $5, $6, nullif($7, ''), $8, $9, $10, $11, $12)
ON CONFLICT (source_id, message_id) WHERE outcome = 'accepted' DO NOTHING`

// write writes the receipt of a reception and says whether it was written:
// that of an accepted reception is not when its identifier is taken. Only
// an accepted reception gives what it reported.
//
// A receipt refers to its source, so the database refuses one whose source
// was deleted since Signing read it, and that reception reached a source
// that is not there: ErrSourceNotFound. A workspace is deleted only after
// its sources, so a receipt that lacks its workspace lacks its source too,
// and that is what the database says first.
func write(ctx context.Context, db executor, arrived arrival, outcome Outcome, reason Reason, reported *counted) (bool, error) {
	arguments := []any{
		arrived.source, arrived.workspace, arrived.at, arrived.message, arrived.size, string(outcome), string(reason),
		nil, nil, nil, nil, nil,
	}
	if reported != nil {
		arguments = append(arguments[:7], reported.link, reported.kind, reported.day, reported.conversions, reported.attributed)
	}
	tag, err := db.Exec(ctx, writeReceipt, arguments...)
	if refusal, refused := postgres.Refused(err); refused && refusal.Constraint == "webhook_receipts_source_id_fkey" {
		return false, ErrSourceNotFound
	}
	if err != nil {
		return false, fmt.Errorf("write the receipt of a reception: %w", err)
	}
	return tag.RowsAffected() == 1, nil
}

// refuse writes the receipt of a reception that is refused.
func (r *Receptions) refuse(ctx context.Context, arrived arrival, reason Reason, cause error) (Reception, error) {
	if _, err := write(ctx, r.pool, arrived, Refused, reason, nil); err != nil {
		return Reception{}, err
	}
	return Reception{Outcome: Refused, Reason: reason, Cause: cause}, nil
}

// count accepts a reception and counts what it reports, or finds that it is
// a duplicate, in one transaction.
func (r *Receptions) count(ctx context.Context, arrived arrival, link pgtype.UUID, conversion Conversion) (Reception, error) {
	tx, err := r.pool.Begin(ctx)
	if err != nil {
		return Reception{}, fmt.Errorf("begin a reception: %w", err)
	}
	// After a commit this does nothing; before one it undoes everything.
	defer func() { _ = tx.Rollback(context.WithoutCancel(ctx)) }()

	// A link of another workspace is no different from one that does not
	// exist. The row is read under a lock that a change to the link waits
	// for, and that waits for one: a link that is being deleted is either
	// deleted before this reads it, or after this has counted.
	var attributed bool
	err = tx.QueryRow(ctx,
		`SELECT true FROM links WHERE id = $1 AND workspace_id = $2 AND state <> 'deleted' FOR SHARE`,
		link, arrived.workspace).Scan(&attributed)
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return Reception{}, fmt.Errorf("read the link of a conversion: %w", err)
	}

	// The day is the one the conversion occurred on in UTC, wherever the
	// moment its source gave was written for.
	occurred := conversion.OccurredAt.UTC()
	day := time.Date(occurred.Year(), occurred.Month(), occurred.Day(), 0, 0, 0, 0, time.UTC)

	reception := Reception{Outcome: Accepted, Attributed: attributed}
	accepted, err := write(ctx, tx, arrived, Accepted, "",
		&counted{link: link, kind: conversion.Kind, day: day, conversions: conversion.Count, attributed: attributed})
	if err != nil {
		return Reception{}, err
	}
	switch {
	case !accepted:
		// What a duplicate reports is not kept: it may differ from what was
		// counted under its identifier, and it counts nothing.
		reception = Reception{Outcome: Duplicate}
		if _, err := write(ctx, tx, arrived, Duplicate, "", nil); err != nil {
			return Reception{}, err
		}
	case attributed:
		if err := add(ctx, tx, link, arrived.workspace, day, conversion.Kind, conversion.Count); err != nil {
			return Reception{}, err
		}
	}
	if err := tx.Commit(ctx); err != nil {
		return Reception{}, fmt.Errorf("commit a reception: %w", err)
	}
	return reception, nil
}

// add adds conversions of a kind to the aggregate of a link for a day. A
// link has MaxKindsPerLinkAndDay kinds in a day at the most: the
// conversions of a kind that comes after them are counted under
// OtherKinds, and the receipt keeps the kind that was reported.
func add(ctx context.Context, tx pgx.Tx, link, workspace pgtype.UUID, day time.Time, kind string, conversions int) error {
	// A kind the link already has for the day, which is nearly every one.
	counted, err := tx.Exec(ctx,
		`UPDATE conversion_daily SET conversions = conversions + $4 WHERE link_id = $1 AND day = $2 AND kind = $3`,
		link, day, kind, conversions)
	if err != nil {
		return fmt.Errorf("add a conversion to the aggregate of its link: %w", err)
	}
	if counted.RowsAffected() == 1 {
		return nil
	}
	// A kind the link does not have yet for the day. Whether it is within
	// the bound depends on how many the link has, so the new kinds of one
	// link and day are given their place one at a time: two that arrive at
	// once would each count the kinds without the other. The lock is of
	// the transaction, and two days or two links that fall on one number
	// only wait for each other.
	if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock($1, hashtext($2::uuid::text || $3::date::text))`,
		turnOfTheKinds, link, day); err != nil {
		return fmt.Errorf("wait for the turn of a new kind of a link: %w", err)
	}
	// The kind may have been added while this waited: then it is counted
	// under its own name, as is one that still fits.
	_, err = tx.Exec(ctx,
		`INSERT INTO conversion_daily (link_id, workspace_id, day, kind, conversions)
		 SELECT $1, $2, $3,
		        CASE WHEN EXISTS (SELECT 1 FROM conversion_daily WHERE link_id = $1 AND day = $3 AND kind = $4)
		               OR (SELECT count(*) FROM conversion_daily WHERE link_id = $1 AND day = $3) < $7
		             THEN $4 ELSE $6 END,
		        $5
		 ON CONFLICT (link_id, day, kind)
		 DO UPDATE SET conversions = conversion_daily.conversions + EXCLUDED.conversions`,
		link, workspace, day, kind, conversions, OtherKinds, MaxKindsPerLinkAndDay)
	if err != nil {
		return fmt.Errorf("add a conversion to the aggregate of its link: %w", err)
	}
	return nil
}

// Unread is why a reception was refused before its body was read. Such a
// reception leaves no receipt: it adds one to a count of its day.
type Unread string

// The reasons a reception is refused for before its body is read. They are
// repeated in the schema, which refuses any other.
const (
	// UnreadSourceNotFound is of a reception to a source that does not
	// exist. Its count is of no source and of no workspace.
	UnreadSourceNotFound Unread = "source_not_found"
	UnreadSourceDisabled Unread = "source_disabled"
	UnreadBodyTooLarge   Unread = "body_too_large"
	UnreadRateLimited    Unread = "rate_limited"
)

// An UnreadCount is how many receptions were refused before their body was
// read, on a day, to a source and for a reason.
type UnreadCount struct {
	// Day is the midnight, in UTC, that begins the day they came on.
	Day time.Time
	// SourceID is empty for UnreadSourceNotFound, and only for it.
	SourceID   string
	Reason     Unread
	Receptions int64
}

// The workspace of a count is read from its source. The rows are written
// in the order of their key: two processes that add to the same counts in
// different orders would wait for each other.
const addUnread = `
INSERT INTO webhook_reception_counts (day, source_id, workspace_id, reason, receptions)
SELECT c.day, s.id, s.workspace_id, c.reason, sum(c.receptions)
  FROM unnest($1::date[], $2::text[], $3::text[], $4::bigint[]) AS c (day, source, reason, receptions)
  LEFT JOIN webhook_sources AS s ON s.id = nullif(c.source, '')::uuid
 WHERE c.source = '' OR s.id IS NOT NULL
 GROUP BY c.day, c.source, s.id, s.workspace_id, c.reason
 ORDER BY c.day, c.source, c.reason
ON CONFLICT ON CONSTRAINT webhook_reception_counts_key
DO UPDATE SET receptions = webhook_reception_counts.receptions + EXCLUDED.receptions`

// CountUnread adds to the counts of the receptions refused before their
// body was read, each to the row of its day, its source and its reason, in
// one statement: all are added or none is. The counts of a source that is
// no longer there are dropped, as the ones it had were when it was deleted.
func (r *Receptions) CountUnread(ctx context.Context, counts []UnreadCount) error {
	var (
		days       = make([]time.Time, len(counts))
		sources    = make([]string, len(counts))
		reasons    = make([]string, len(counts))
		receptions = make([]int64, len(counts))
	)
	for i, count := range counts {
		days[i], sources[i], reasons[i], receptions[i] = count.Day, count.SourceID, string(count.Reason), count.Receptions
	}
	if _, err := r.pool.Exec(ctx, addUnread, days, sources, reasons, receptions); err != nil {
		return fmt.Errorf("add to the counts of the receptions refused unread: %w", err)
	}
	return nil
}
