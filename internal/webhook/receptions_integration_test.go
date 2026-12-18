//go:build integration

package webhook_test

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"regexp"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
	"uuid"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/majimtor/corinto/internal/webhook"
)

// timepiece is a clock that a test moves.
type timepiece struct {
	mu  sync.Mutex
	now time.Time
}

func (c *timepiece) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *timepiece) move(by time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.now = c.now.Add(by)
}

// errNotAConversion is what the reader of these tests fails with.
var errNotAConversion = errors.New("the body is not a message that reports a conversion")

// read is the reader of these tests. The contract of the event is not of
// this package, and neither is the reader that knows it: this one takes the
// fields of a message as they come, and knows one type.
func read(body []byte) (webhook.Conversion, error) {
	var message struct {
		Type string `json:"type"`
		Data struct {
			LinkID     string    `json:"link_id"`
			Kind       string    `json:"kind"`
			OccurredAt time.Time `json:"occurred_at"`
			Count      int       `json:"count"`
		} `json:"data"`
	}
	if err := json.Unmarshal(body, &message); err != nil || message.Type != "conversion.reported.v1" {
		return webhook.Conversion{}, errNotAConversion
	}
	return webhook.Conversion{
		LinkID: message.Data.LinkID, Kind: message.Data.Kind, OccurredAt: message.Data.OccurredAt, Count: message.Data.Count,
	}, nil
}

// reporting returns the body of a message that reports conversions.
func reporting(t *testing.T, linkID, kind string, occurredAt time.Time, count int) []byte {
	t.Helper()
	body, err := json.Marshal(map[string]any{
		"type":      "conversion.reported.v1",
		"timestamp": occurredAt.Format(time.RFC3339),
		"data": map[string]any{
			"link_id": linkID, "kind": kind, "occurred_at": occurredAt.Format(time.RFC3339), "count": count,
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	return body
}

// signed returns the headers of a message as the holder of a secret sends
// it at a moment.
func signed(secret webhook.Secret, id string, sent time.Time, body []byte) http.Header {
	return headersOf(id, timestampOf(sent), webhook.Sign(secret, id, sent, body))
}

// ground is what a test of the receptions stands on: a workspace with a
// link and a source, and the receptions of its database under a clock that
// the test moves.
type ground struct {
	pool       *pgxpool.Pool
	sources    *webhook.Sources
	receptions *webhook.Receptions
	clock      *timepiece
	owner      string
	link       string
	source     webhook.Source
	secrets    []webhook.Secret
}

func newGround(t *testing.T) *ground {
	t.Helper()
	pool := database(t)
	g := &ground{
		pool:    pool,
		sources: webhook.NewSources(pool, sealer(t), rand.Reader),
		clock:   &timepiece{now: time.Date(2026, 11, 12, 10, 0, 0, 0, time.UTC)},
	}
	g.receptions = webhook.NewReceptions(pool, read, g.clock.Now)
	g.owner = workspace(t, pool, 5)
	g.link = g.newLink(t, g.owner, "spring-sale")
	g.source, g.secrets = g.newSource(t, g.owner, "Checkout")
	return g
}

// newLink inserts a link in a workspace and returns its identifier.
func (g *ground) newLink(t *testing.T, workspaceID, identifier string) string {
	t.Helper()
	var id string
	err := g.pool.QueryRow(t.Context(),
		`INSERT INTO links (workspace_id, domain, identifier, destination, resolved_destination)
		 VALUES ($1, 'go.example.dev', $2, 'https://example.com/', 'https://example.com/') RETURNING id`,
		workspaceID, identifier).Scan(&id)
	if err != nil {
		t.Fatal(err)
	}
	return id
}

// newSource creates a source in a workspace and returns what its endpoint
// is given to take its messages with.
func (g *ground) newSource(t *testing.T, workspaceID, name string) (webhook.Source, []webhook.Secret) {
	t.Helper()
	created, _ := create(t, g.sources, workspaceID, name)
	source, secrets, err := g.sources.Signing(t.Context(), created.ID)
	if err != nil {
		t.Fatal(err)
	}
	return source, secrets
}

// take has the source of the ground take a message, which must not fail.
func (g *ground) take(t *testing.T, headers http.Header, body []byte) webhook.Reception {
	t.Helper()
	reception, err := g.receptions.Receive(t.Context(), g.source, g.secrets, headers, body)
	if err != nil {
		t.Fatal(err)
	}
	return reception
}

// send has the source of the ground take a message that it signs at the
// moment of the clock.
func (g *ground) send(t *testing.T, id string, body []byte) webhook.Reception {
	t.Helper()
	return g.take(t, signed(g.secrets[0], id, g.clock.Now(), body), body)
}

// number returns the one number a query gives.
func (g *ground) number(t *testing.T, query string, arguments ...any) int64 {
	t.Helper()
	var n int64
	if err := g.pool.QueryRow(context.WithoutCancel(t.Context()), query, arguments...).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

// counted returns the conversions of a kind counted for a link, on every
// day.
func (g *ground) counted(t *testing.T, linkID, kind string) int64 {
	t.Helper()
	return g.number(t,
		`SELECT coalesce(sum(conversions), 0) FROM conversion_daily WHERE link_id = $1::uuid AND kind = $2`, linkID, kind)
}

// kept is a receipt as a test reads it: what became of the reception, why,
// under which identifier and with which size.
type kept struct {
	outcome webhook.Outcome
	reason  webhook.Reason
	message string
	size    int
}

// receipts returns the receipts of a source, in the order they were
// written.
func (g *ground) receipts(t *testing.T, sourceID string) []kept {
	t.Helper()
	rows, err := g.pool.Query(context.WithoutCancel(t.Context()),
		`SELECT outcome, coalesce(reason, ''), coalesce(message_id, ''), body_bytes
		   FROM webhook_receipts WHERE source_id = $1::uuid ORDER BY id`, sourceID)
	if err != nil {
		t.Fatal(err)
	}
	receipts, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (kept, error) {
		var receipt kept
		return receipt, row.Scan(&receipt.outcome, &receipt.reason, &receipt.message, &receipt.size)
	})
	if err != nil {
		t.Fatal(err)
	}
	return receipts
}

// outcomes returns how many receipts a source has of each outcome:
// accepted, duplicate and refused.
func (g *ground) outcomes(t *testing.T, sourceID string) [3]int {
	t.Helper()
	var each [3]int
	for _, receipt := range g.receipts(t, sourceID) {
		each[slices.Index([]webhook.Outcome{webhook.Accepted, webhook.Duplicate, webhook.Refused}, receipt.outcome)]++
	}
	return each
}

// waiting waits until a number of sessions of the database wait for a
// lock, which is how a test knows that a reception has reached the place
// where it has to wait.
func (g *ground) waiting(t *testing.T, sessions int64) {
	t.Helper()
	deadline := time.Now().Add(15 * time.Second)
	for {
		held := g.number(t,
			`SELECT count(*) FROM pg_stat_activity WHERE datname = current_database() AND wait_event_type = 'Lock'`)
		if held == sessions {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("%d sessions wait for a lock, want %d", held, sessions)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// taken is what a reception that runs apart from its test ends with.
type taken struct {
	reception webhook.Reception
	err       error
}

// sendApart has the source of the ground take a message apart from the
// test, and returns where its end arrives.
func (g *ground) sendApart(t *testing.T, id string, body []byte) <-chan taken {
	t.Helper()
	headers := signed(g.secrets[0], id, g.clock.Now(), body)
	done := make(chan taken, 1)
	go func() {
		reception, err := g.receptions.Receive(t.Context(), g.source, g.secrets, headers, body)
		done <- taken{reception, err}
	}()
	return done
}

// Statement C1: the receipt and the count are written by one transaction.
// Nothing in the schema refuses a conversion that the receptions let
// through, so the test adds a rule that does, to the aggregate alone.
func TestAReceptionThatCannotBeCountedLeavesNoReceipt(t *testing.T) {
	g := newGround(t)
	if _, err := g.pool.Exec(t.Context(),
		`ALTER TABLE conversion_daily ADD CONSTRAINT refuses_one_kind CHECK (kind <> 'refund')`); err != nil {
		t.Fatal(err)
	}
	at := g.clock.Now()

	// A conversion that is counted has both.
	if got := g.send(t, "msg_1", reporting(t, g.link, "signup", at, 2)); got.Outcome != webhook.Accepted || !got.Attributed {
		t.Fatalf("a conversion the aggregate takes: %+v, want it accepted and attributed", got)
	}
	if receipts, counted := g.outcomes(t, g.source.ID), g.counted(t, g.link, "signup"); receipts != [3]int{1, 0, 0} || counted != 2 {
		t.Fatalf("after one conversion there are %v receipts and %d conversions, want one accepted and 2", receipts, counted)
	}

	// One that the aggregate refuses has neither: its receipt was written
	// before the aggregate refused, and is undone with it.
	refund := reporting(t, g.link, "refund", at, 1)
	got, err := g.receptions.Receive(t.Context(), g.source, g.secrets, signed(g.secrets[0], "msg_2", at, refund), refund)
	if err == nil || errors.Is(err, webhook.ErrSourceNotFound) {
		t.Fatalf("a conversion the aggregate refuses: %+v (%v), want the error of the database", got, err)
	}
	if rows := g.number(t, `SELECT count(*) FROM webhook_receipts`); rows != 1 {
		t.Errorf("there are %d receipts, want the one of the conversion that was counted", rows)
	}
	if rows := g.number(t, `SELECT count(*) FROM conversion_daily`); rows != 1 || g.counted(t, g.link, "signup") != 2 {
		t.Errorf("the aggregate has %d rows, want the one it had", rows)
	}

	// The other way round: a receipt that is refused when the transaction
	// commits, after the conversion was added to the aggregate, takes the
	// conversion with it.
	for _, statement := range []string{
		`CREATE FUNCTION refuse_at_commit() RETURNS trigger LANGUAGE plpgsql
		     AS $$ BEGIN RAISE EXCEPTION 'this receipt is refused at the commit'; END $$`,
		`CREATE CONSTRAINT TRIGGER refuses_one_message AFTER INSERT ON webhook_receipts
		     DEFERRABLE INITIALLY DEFERRED FOR EACH ROW WHEN (NEW.message_id = 'msg_3')
		     EXECUTE FUNCTION refuse_at_commit()`,
	} {
		if _, err := g.pool.Exec(t.Context(), statement); err != nil {
			t.Fatal(err)
		}
	}
	more := reporting(t, g.link, "signup", at, 4)
	got, err = g.receptions.Receive(t.Context(), g.source, g.secrets, signed(g.secrets[0], "msg_3", at, more), more)
	if err == nil || errors.Is(err, webhook.ErrSourceNotFound) {
		t.Fatalf("a conversion whose receipt is refused at the commit: %+v (%v), want the error of the database", got, err)
	}
	if rows, counted := g.number(t, `SELECT count(*) FROM webhook_receipts`), g.counted(t, g.link, "signup"); rows != 1 || counted != 2 {
		t.Errorf("there are %d receipts and %d conversions of the kind, want the 1 and the 2 from before", rows, counted)
	}

	// Their sender sends both again, and their identifiers were never
	// taken: once the database takes them they are accepted, not
	// duplicates.
	for _, statement := range []string{
		`ALTER TABLE conversion_daily DROP CONSTRAINT refuses_one_kind`,
		`DROP TRIGGER refuses_one_message ON webhook_receipts`,
	} {
		if _, err := g.pool.Exec(t.Context(), statement); err != nil {
			t.Fatal(err)
		}
	}
	for id, body := range map[string][]byte{"msg_2": refund, "msg_3": more} {
		if got := g.send(t, id, body); got.Outcome != webhook.Accepted || !got.Attributed {
			t.Errorf("the message %s sent again: %+v, want it accepted and attributed", id, got)
		}
	}
	if receipts := g.outcomes(t, g.source.ID); receipts != [3]int{3, 0, 0} {
		t.Errorf("in the end the receipts are %v, want three accepted", receipts)
	}
	if signups, refunds := g.counted(t, g.link, "signup"), g.counted(t, g.link, "refund"); signups != 6 || refunds != 1 {
		t.Errorf("in the end %d signups and %d refunds are counted, want 6 and 1", signups, refunds)
	}
}

// Statement C2, one copy after another.
func TestADuplicateIsAnsweredAndCountsNothing(t *testing.T) {
	g := newGround(t)
	at := g.clock.Now()
	body := reporting(t, g.link, "signup", at, 3)
	copied := signed(g.secrets[0], "msg_1", at, body)

	if got := g.take(t, copied, body); got.Outcome != webhook.Accepted || !got.Attributed {
		t.Fatalf("the first copy: %+v, want it accepted and attributed", got)
	}
	duplicate := webhook.Reception{Outcome: webhook.Duplicate}
	// The same copy, byte for byte.
	if got := g.take(t, copied, body); got != duplicate {
		t.Errorf("the same copy again: %+v, want %+v", got, duplicate)
	}
	// The message sent again as a sender does that was not answered: with
	// the timestamp and the signature of the new attempt.
	g.clock.move(time.Minute)
	if got := g.send(t, "msg_1", body); got != duplicate {
		t.Errorf("the message sent again a minute later: %+v, want %+v", got, duplicate)
	}
	// Another message under the identifier: what was counted under it
	// stays, and this one counts nothing.
	other := reporting(t, g.link, "purchase", at, 500)
	if got := g.send(t, "msg_1", other); got != duplicate {
		t.Errorf("another message under the same identifier: %+v, want %+v", got, duplicate)
	}

	if signups, purchases := g.counted(t, g.link, "signup"), g.counted(t, g.link, "purchase"); signups != 3 || purchases != 0 {
		t.Errorf("%d signups and %d purchases are counted, want 3 and none", signups, purchases)
	}
	want := []kept{
		{webhook.Accepted, "", "msg_1", len(body)},
		{webhook.Duplicate, "", "msg_1", len(body)},
		{webhook.Duplicate, "", "msg_1", len(body)},
		{webhook.Duplicate, "", "msg_1", len(other)},
	}
	if receipts := g.receipts(t, g.source.ID); !slices.Equal(receipts, want) {
		t.Errorf("the receipts are %+v, want %+v", receipts, want)
	}
	// The receipt of a duplicate keeps nothing of what it reported.
	if rows := g.number(t,
		`SELECT count(*) FROM webhook_receipts
		  WHERE outcome = 'duplicate' AND num_nonnulls(link_id, kind, day, conversions, attributed) = 0`); rows != 3 {
		t.Errorf("%d receipts of duplicates keep nothing reported, want the 3", rows)
	}

	// An identifier is of its source: another source of the workspace uses
	// the same one for a message of its own.
	billing, itsSecrets := g.newSource(t, g.owner, "Billing")
	got, err := g.receptions.Receive(t.Context(), billing, itsSecrets, signed(itsSecrets[0], "msg_1", g.clock.Now(), body), body)
	if err != nil || got.Outcome != webhook.Accepted {
		t.Errorf("the same identifier from another source: %+v (%v), want it accepted", got, err)
	}
	if signups := g.counted(t, g.link, "signup"); signups != 6 {
		t.Errorf("%d signups are counted after the other source reported 3, want 6", signups)
	}
}

// Statement C2, two copies at once: one waits for the other, and is the
// duplicate.
func TestTwoReceptionsWithOneIdentifierAtOnceCountOnce(t *testing.T) {
	g := newGround(t)
	at := g.clock.Now()
	// A conversion is counted first, so that the row of the aggregate is
	// there to be held. Whoever holds it keeps a reception in the middle
	// of its transaction: its receipt written, its conversion not counted.
	g.send(t, "msg_0", reporting(t, g.link, "signup", at, 1))
	holder, err := g.pool.Begin(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = holder.Rollback(context.WithoutCancel(t.Context())) }()
	if _, err := holder.Exec(t.Context(), `SELECT FROM conversion_daily WHERE link_id = $1::uuid FOR UPDATE`, g.link); err != nil {
		t.Fatal(err)
	}

	body := reporting(t, g.link, "signup", at, 5)
	first := g.sendApart(t, "msg_1", body)
	g.waiting(t, 1)
	// The second copy arrives while the first is being accepted, and waits
	// for it.
	second := g.sendApart(t, "msg_1", body)
	g.waiting(t, 2)
	select {
	case early := <-first:
		t.Fatalf("the first copy ended while the aggregate was held: %+v (%v)", early.reception, early.err)
	case early := <-second:
		t.Fatalf("the second copy ended while the first was being accepted: %+v (%v)", early.reception, early.err)
	default:
	}
	if receipts := g.outcomes(t, g.source.ID); receipts != [3]int{1, 0, 0} {
		t.Errorf("while both wait the receipts are %v, want only the one from before", receipts)
	}

	if err := holder.Rollback(t.Context()); err != nil {
		t.Fatal(err)
	}
	one, other := <-first, <-second
	if one.err != nil || other.err != nil {
		t.Fatalf("the copies ended with %v and %v, want no error", one.err, other.err)
	}
	if one.reception != (webhook.Reception{Outcome: webhook.Accepted, Attributed: true}) || other.reception != (webhook.Reception{Outcome: webhook.Duplicate}) {
		t.Errorf("the first copy is %+v and the one that waited for it %+v, want accepted and duplicate", one.reception, other.reception)
	}
	if receipts, counted := g.outcomes(t, g.source.ID), g.counted(t, g.link, "signup"); receipts != [3]int{2, 1, 0} || counted != 6 {
		t.Errorf("there are %v receipts and %d conversions, want two accepted, a duplicate and 6", receipts, counted)
	}

	// And many copies of another message, with nothing held.
	const copies = 20
	crowd := reporting(t, g.link, "signup", at, 7)
	ends := make([]<-chan taken, copies)
	for i := range ends {
		ends[i] = g.sendApart(t, "msg_2", crowd)
	}
	var accepted, duplicates int
	for _, end := range ends {
		switch got := <-end; {
		case got.err != nil:
			t.Errorf("a copy among many failed: %v", got.err)
		case got.reception.Outcome == webhook.Accepted:
			accepted++
		case got.reception.Outcome == webhook.Duplicate:
			duplicates++
		}
	}
	if accepted != 1 || duplicates != copies-1 {
		t.Errorf("of %d copies at once %d were accepted and %d duplicates, want 1 and %d", copies, accepted, duplicates, copies-1)
	}
	if receipts, counted := g.outcomes(t, g.source.ID), g.counted(t, g.link, "signup"); receipts != [3]int{3, copies, 0} || counted != 13 {
		t.Errorf("in the end there are %v receipts and %d conversions, want three accepted, %d duplicates and 13", receipts, counted, copies)
	}
}

// Statement C3: whoever captures a message can only send it as it is, and
// as it is it counts nothing.
func TestACapturedMessageIsADuplicateAndThenRefused(t *testing.T) {
	g := newGround(t)
	sent := g.clock.Now()
	body := reporting(t, g.link, "signup", sent, 1)
	captured := signed(g.secrets[0], "msg_1", sent, body)
	if got := g.take(t, captured, body); got.Outcome != webhook.Accepted {
		t.Fatalf("the message: %+v, want it accepted", got)
	}

	// Within the tolerance, its last second included, the copy passes
	// every check but that of its identifier.
	g.clock.move(webhook.Tolerance)
	if got := g.take(t, captured, body); got != (webhook.Reception{Outcome: webhook.Duplicate}) {
		t.Errorf("the captured copy at the end of the tolerance: %+v, want a duplicate", got)
	}
	// The signature covers the identifier, the timestamp and the body: the
	// copy cannot be made into another message, or into a later one.
	timestamp, signature := captured.Get(webhook.HeaderTimestamp), captured.Get(webhook.HeaderSignature)
	changed := []struct {
		name    string
		headers http.Header
		body    []byte
	}{
		{"under another identifier", headersOf("msg_2", timestamp, signature), body},
		{"with the timestamp of this moment", headersOf("msg_1", timestampOf(g.clock.Now()), signature), body},
		{"with another body", captured, reporting(t, g.link, "signup", sent, 1000)},
	}
	for _, c := range changed {
		got := g.take(t, c.headers, c.body)
		if got.Outcome != webhook.Refused || got.Reason != webhook.ReasonSignature || !errors.Is(got.Cause, webhook.ErrSignature) {
			t.Errorf("the captured copy %s: %+v, want it refused for its signature", c.name, got)
		}
	}
	// One second past the tolerance it is refused, and for its timestamp:
	// it was signed with the secret of the source.
	g.clock.move(time.Second)
	if got := g.take(t, captured, body); got.Outcome != webhook.Refused || got.Reason != webhook.ReasonTimestamp || !errors.Is(got.Cause, webhook.ErrTimestamp) {
		t.Errorf("the captured copy past the tolerance: %+v, want it refused for its timestamp", got)
	}
	// The identifier is remembered for far longer than the tolerance: the
	// source itself, sending the message again two days later, is told
	// that it had arrived.
	g.clock.move(48 * time.Hour)
	if got := g.send(t, "msg_1", body); got != (webhook.Reception{Outcome: webhook.Duplicate}) {
		t.Errorf("the message sent again by its source two days later: %+v, want a duplicate", got)
	}

	if receipts, counted := g.outcomes(t, g.source.ID), g.counted(t, g.link, "signup"); receipts != [3]int{1, 2, 4} || counted != 1 {
		t.Errorf("there are %v receipts and %d conversions, want one accepted, two duplicates, four refused and 1", receipts, counted)
	}
}

// Statement C4: a reception refused under an identifier leaves a receipt
// with the reason, and the message that has that identifier is accepted
// when it arrives.
func TestARefusedReceptionDoesNotTakeItsIdentifier(t *testing.T) {
	g := newGround(t)
	now := g.clock.Now()
	body := reporting(t, g.link, "signup", now, 1)
	genuine := signed(g.secrets[0], "msg_1", now, body)
	stranger, err := webhook.NewSecret(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	untimed := genuine.Clone()
	untimed.Del(webhook.HeaderTimestamp)
	unknown := []byte(`{"type":"link.expired.v1","data":{}}`)
	none := reporting(t, g.link, "signup", now, 0)

	refusals := []struct {
		name    string
		headers http.Header
		body    []byte
		reason  webhook.Reason
		cause   error
		// message is the identifier the receipt keeps.
		message string
	}{
		{"without a timestamp", untimed, body, webhook.ReasonHeaders, webhook.ErrHeaders, ""},
		{"signed by a stranger", signed(stranger, "msg_1", now, body), body, webhook.ReasonSignature, webhook.ErrSignature, "msg_1"},
		{"signed by the source too long ago", signed(g.secrets[0], "msg_1", now.Add(-webhook.Tolerance-time.Second), body), body, webhook.ReasonTimestamp, webhook.ErrTimestamp, "msg_1"},
		{"of a type the reader does not know", signed(g.secrets[0], "msg_1", now, unknown), unknown, webhook.ReasonPayload, errNotAConversion, "msg_1"},
		{"that stands for no conversion", signed(g.secrets[0], "msg_1", now, none), none, webhook.ReasonPayload, webhook.ErrConversionCount, "msg_1"},
	}
	var want []kept
	for _, c := range refusals {
		got := g.take(t, c.headers, c.body)
		if got.Outcome != webhook.Refused || got.Reason != c.reason || !errors.Is(got.Cause, c.cause) || got.Attributed {
			t.Errorf("a message %s: %+v, want it refused as %s by %v", c.name, got, c.reason, c.cause)
		}
		want = append(want, kept{webhook.Refused, c.reason, c.message, len(c.body)})
	}
	if receipts := g.receipts(t, g.source.ID); !slices.Equal(receipts, want) {
		t.Errorf("the receipts of the refused are %+v, want %+v", receipts, want)
	}
	if rows := g.number(t, `SELECT count(*) FROM conversion_daily`); rows != 0 {
		t.Errorf("the refused receptions left %d rows in the aggregate, want none", rows)
	}

	// The message itself arrives, and its identifier is free.
	if got := g.take(t, genuine, body); got != (webhook.Reception{Outcome: webhook.Accepted, Attributed: true}) {
		t.Errorf("the message under the identifier of the refused: %+v, want it accepted and attributed", got)
	}
	// What is refused under it afterwards changes nothing either: the next
	// copy of the message is the duplicate it would have been.
	if got := g.take(t, signed(stranger, "msg_1", now, body), body); got.Reason != webhook.ReasonSignature {
		t.Errorf("a stranger under the identifier of an accepted message: %+v, want it refused for its signature", got)
	}
	if got := g.take(t, genuine, body); got != (webhook.Reception{Outcome: webhook.Duplicate}) {
		t.Errorf("the message again: %+v, want a duplicate", got)
	}
	if receipts, counted := g.outcomes(t, g.source.ID), g.counted(t, g.link, "signup"); receipts != [3]int{1, 1, len(refusals) + 1} || counted != 1 {
		t.Errorf("there are %v receipts and %d conversions, want one accepted, a duplicate, %d refused and 1", receipts, counted, len(refusals)+1)
	}
}

// What a message may report (PLAN.md section 6), at each of its bounds.
func TestAConversionIsCountedOnlyWithinItsBounds(t *testing.T) {
	g := newGround(t)
	now := g.clock.Now()
	cases := []struct {
		name       string
		link, kind string
		occurredAt time.Time
		count      int
		// cause is the error that refuses it, and nil when it is counted.
		cause error
	}{
		{"one conversion of the shortest kind", g.link, "a", now, 1, nil},
		{"the most conversions of the longest kind", g.link, strings.Repeat("k", webhook.MaxConversionKindLength), now, webhook.MaxConversionCount, nil},
		{"a kind of digits and underscores", g.link, "plan_2_upgrade", now, 1, nil},
		{"a link that is no identifier", "spring-sale", "signup", now, 1, webhook.ErrConversionLink},
		{"no link", "", "signup", now, 1, webhook.ErrConversionLink},
		{"no kind", g.link, "", now, 1, webhook.ErrConversionKind},
		{"a kind one character too long", g.link, strings.Repeat("k", webhook.MaxConversionKindLength+1), now, 1, webhook.ErrConversionKind},
		{"a kind with a capital", g.link, "Signup", now, 1, webhook.ErrConversionKind},
		{"a kind with a hyphen", g.link, "sign-up", now, 1, webhook.ErrConversionKind},
		{"a kind with a space", g.link, "sign up", now, 1, webhook.ErrConversionKind},
		{"a kind with a letter outside a to z", g.link, "naïve", now, 1, webhook.ErrConversionKind},
		{"no conversion", g.link, "signup", now, 0, webhook.ErrConversionCount},
		{"fewer than no conversion", g.link, "signup", now, -1, webhook.ErrConversionCount},
		{"one conversion too many", g.link, "signup", now, webhook.MaxConversionCount + 1, webhook.ErrConversionCount},
		{"as far ahead as the clocks may disagree", g.link, "signup", now.Add(webhook.Tolerance), 1, nil},
		{"a second further ahead", g.link, "signup", now.Add(webhook.Tolerance + time.Second), 1, webhook.ErrConversionAhead},
		{"as long ago as is counted", g.link, "signup", now.Add(-webhook.MaxConversionAge), 1, nil},
		{"a second longer ago", g.link, "signup", now.Add(-webhook.MaxConversionAge - time.Second), 1, webhook.ErrConversionOld},
	}
	var counted, refused int
	for i, c := range cases {
		got := g.send(t, fmt.Sprintf("msg_%d", i), reporting(t, c.link, c.kind, c.occurredAt, c.count))
		if c.cause == nil {
			counted++
			if got != (webhook.Reception{Outcome: webhook.Accepted, Attributed: true}) {
				t.Errorf("%s: %+v, want it accepted and attributed", c.name, got)
			}
			continue
		}
		refused++
		if got.Outcome != webhook.Refused || got.Reason != webhook.ReasonPayload || !errors.Is(got.Cause, c.cause) {
			t.Errorf("%s: %+v, want it refused for its payload by %v", c.name, got, c.cause)
		}
	}
	if receipts := g.outcomes(t, g.source.ID); receipts != [3]int{counted, 0, refused} {
		t.Errorf("the receipts are %v, want %d accepted and %d refused", receipts, counted, refused)
	}
	// 1 of the shortest kind, 1,000 of the longest, 1 with digits and one
	// at each end of the time a conversion may have occurred at.
	if total := g.number(t, `SELECT sum(conversions) FROM conversion_daily`); total != int64(webhook.MaxConversionCount)+4 {
		t.Errorf("%d conversions are counted, want %d", total, webhook.MaxConversionCount+4)
	}
}

// Statement C5: a conversion that names no link of the workspace of its
// source is accepted and counts for none.
func TestAConversionForALinkTheWorkspaceLacksIsNotAttributed(t *testing.T) {
	g := newGround(t)
	now := g.clock.Now()
	theirs := g.newLink(t, workspace(t, g.pool, 5), "their-link")
	deleted := g.newLink(t, g.owner, "old-campaign")
	if _, err := g.pool.Exec(t.Context(),
		`UPDATE links SET state = 'deleted', destination = NULL, resolved_destination = NULL WHERE id = $1::uuid`, deleted); err != nil {
		t.Fatal(err)
	}

	lacking := []struct{ name, link string }{
		{"a link that does not exist", uuid.NewV7().String()},
		{"a link of another workspace", theirs},
		{"a link that the workspace deleted", deleted},
	}
	for i, c := range lacking {
		id, body := fmt.Sprintf("msg_%d", i), reporting(t, c.link, "signup", now, 2)
		if got := g.send(t, id, body); got != (webhook.Reception{Outcome: webhook.Accepted}) {
			t.Errorf("a conversion for %s: %+v, want it accepted and not attributed", c.name, got)
		}
		// Its receipt says so, and keeps the link it named.
		if rows := g.number(t,
			`SELECT count(*) FROM webhook_receipts
			  WHERE message_id = $1 AND outcome = 'accepted' AND NOT attributed
			    AND link_id = $2::uuid AND kind = 'signup' AND day = '2026-11-12' AND conversions = 2`, id, c.link); rows != 1 {
			t.Errorf("a conversion for %s: %d receipts say that it was accepted and not attributed, want 1", c.name, rows)
		}
		// Sending it again changes nothing: it had arrived.
		if got := g.send(t, id, body); got != (webhook.Reception{Outcome: webhook.Duplicate}) {
			t.Errorf("a conversion for %s sent again: %+v, want a duplicate", c.name, got)
		}
	}
	// They count for no link: not for the one of the other workspace, and
	// not for the deleted one.
	if rows := g.number(t, `SELECT count(*) FROM conversion_daily`); rows != 0 {
		t.Errorf("the aggregate has %d rows, want none", rows)
	}

	// A link that does not redirect is still a link of the workspace.
	if _, err := g.pool.Exec(t.Context(), `UPDATE links SET state = 'disabled' WHERE id = $1::uuid`, g.link); err != nil {
		t.Fatal(err)
	}
	if got := g.send(t, "msg_disabled", reporting(t, g.link, "signup", now, 2)); got != (webhook.Reception{Outcome: webhook.Accepted, Attributed: true}) {
		t.Errorf("a conversion for a disabled link: %+v, want it accepted and attributed", got)
	}
	if counted := g.counted(t, g.link, "signup"); counted != 2 {
		t.Errorf("%d conversions are counted for the disabled link, want 2", counted)
	}
}

// A link that is being deleted when a conversion for it arrives is either
// deleted before the conversion reads it, or after the conversion was
// counted: the two wait for each other.
func TestAConversionAndTheDeletionOfItsLinkWaitForEachOther(t *testing.T) {
	g := newGround(t)
	now := g.clock.Now()
	const remove = `UPDATE links SET state = 'deleted', destination = NULL, resolved_destination = NULL WHERE id = $1::uuid`

	// The deletion first: the conversion waits for it, and then finds the
	// link deleted.
	going := g.newLink(t, g.owner, "old-campaign")
	deletion, err := g.pool.Begin(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = deletion.Rollback(context.WithoutCancel(t.Context())) }()
	if _, err := deletion.Exec(t.Context(), remove, going); err != nil {
		t.Fatal(err)
	}
	late := g.sendApart(t, "msg_1", reporting(t, going, "signup", now, 2))
	g.waiting(t, 1)
	if err := deletion.Commit(t.Context()); err != nil {
		t.Fatal(err)
	}
	if got := <-late; got.err != nil || got.reception != (webhook.Reception{Outcome: webhook.Accepted}) {
		t.Errorf("a conversion that waited for the deletion of its link: %+v (%v), want it accepted and not attributed", got.reception, got.err)
	}
	if counted := g.counted(t, going, "signup"); counted != 0 {
		t.Errorf("%d conversions are counted for the deleted link, want none", counted)
	}

	// The conversion first: held in the middle of its transaction by
	// whoever holds the row of the aggregate, it makes the deletion wait.
	g.send(t, "msg_2", reporting(t, g.link, "signup", now, 1))
	holder, err := g.pool.Begin(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = holder.Rollback(context.WithoutCancel(t.Context())) }()
	if _, err := holder.Exec(t.Context(), `SELECT FROM conversion_daily WHERE link_id = $1::uuid FOR UPDATE`, g.link); err != nil {
		t.Fatal(err)
	}
	early := g.sendApart(t, "msg_3", reporting(t, g.link, "signup", now, 4))
	g.waiting(t, 1)
	deleted := make(chan error, 1)
	go func() {
		_, err := g.pool.Exec(t.Context(), remove, g.link)
		deleted <- err
	}()
	g.waiting(t, 2)
	if err := holder.Rollback(t.Context()); err != nil {
		t.Fatal(err)
	}
	if got := <-early; got.err != nil || got.reception != (webhook.Reception{Outcome: webhook.Accepted, Attributed: true}) {
		t.Errorf("a conversion that the deletion of its link waited for: %+v (%v), want it accepted and attributed", got.reception, got.err)
	}
	if err := <-deleted; err != nil {
		t.Errorf("the deletion that waited for the conversion: %v", err)
	}
	if counted := g.counted(t, g.link, "signup"); counted != 5 {
		t.Errorf("%d conversions were counted before the link was deleted, want 5", counted)
	}
}

// The reconciliation of conversions: what the aggregate holds for a link,
// a day and a kind is the sum of the receipts attributed to them.
func TestTheConversionsAddUpToTheirReceipts(t *testing.T) {
	g := newGround(t)
	now := g.clock.Now()
	summer := g.newLink(t, g.owner, "summer-sale")
	billing, itsSecrets := g.newSource(t, g.owner, "Billing")
	nobody := uuid.NewV7().String()

	type cell struct{ link, day, kind string }
	want := map[cell]int64{}
	var sent, attributed, unattributed, duplicates int
	report := func(source webhook.Source, secrets []webhook.Secret, linkID, kind string, occurredAt time.Time, count int) {
		t.Helper()
		sent++
		id, body := fmt.Sprintf("msg_%d", sent), reporting(t, linkID, kind, occurredAt, count)
		counts := linkID != nobody
		got, err := g.receptions.Receive(t.Context(), source, secrets, signed(secrets[0], id, g.clock.Now(), body), body)
		if err != nil || got != (webhook.Reception{Outcome: webhook.Accepted, Attributed: counts}) {
			t.Fatalf("message %d: %+v (%v), want it accepted", sent, got, err)
		}
		if counts {
			attributed++
			want[cell{linkID, occurredAt.UTC().Format(time.DateOnly), kind}] += int64(count)
		} else {
			unattributed++
		}
		// One message in three is sent again, as a sender does that was
		// not answered.
		if sent%3 == 0 {
			duplicates++
			again, err := g.receptions.Receive(t.Context(), source, secrets, signed(secrets[0], id, g.clock.Now(), body), body)
			if err != nil || again != (webhook.Reception{Outcome: webhook.Duplicate}) {
				t.Fatalf("message %d sent again: %+v (%v), want a duplicate", sent, again, err)
			}
		}
	}
	// Two links and one that is nobody's, two kinds and four moments on
	// three days, from two sources.
	for i := range 48 {
		source, secrets := g.source, g.secrets
		if i%5 == 0 {
			source, secrets = billing, itsSecrets
		}
		report(source, secrets,
			[]string{g.link, summer, nobody}[i%3], []string{"signup", "purchase"}[i/3%2],
			now.Add(-time.Duration(i/6%4)*13*time.Hour), 1+i*7%10)
	}
	// A moment written for another zone counts on its day in UTC: half
	// past one, three hours east of UTC, is still the day before.
	east := time.FixedZone("", 3*60*60)
	report(g.source, g.secrets, g.link, "signup", time.Date(2026, 11, 12, 1, 30, 0, 0, east), 4)
	if want[cell{g.link, "2026-11-11", "signup"}] < 4 {
		t.Fatal("the conversion written for another zone is not expected on its day in UTC")
	}
	// And two receptions that are refused.
	stranger, err := webhook.NewSecret(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	body := reporting(t, g.link, "signup", now, 9)
	g.take(t, signed(stranger, "msg_refused", now, body), body)
	g.send(t, "msg_refused", reporting(t, g.link, "signup", now, 0))

	// The aggregate holds what was reported for each link, day and kind.
	rows, err := g.pool.Query(t.Context(), `SELECT link_id::text, day::text, kind, conversions FROM conversion_daily`)
	if err != nil {
		t.Fatal(err)
	}
	got := map[cell]int64{}
	var (
		at          cell
		conversions int64
	)
	if _, err := pgx.ForEachRow(rows, []any{&at.link, &at.day, &at.kind, &conversions}, func() error {
		got[at] = conversions
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if !maps.Equal(got, want) {
		t.Errorf("the aggregate holds %v, want %v", got, want)
	}
	if len(want) != 12 {
		t.Errorf("the conversions reported fall on %d links, days and kinds, want them spread over 12", len(want))
	}
	// And it is the sum of the receipts attributed, with no row on either
	// side that the other lacks.
	if apart := g.number(t,
		`SELECT count(*)
		   FROM (SELECT link_id, day, kind, sum(conversions) AS conversions
		           FROM webhook_receipts WHERE attributed GROUP BY link_id, day, kind) AS receipts
		   FULL JOIN conversion_daily AS counted USING (link_id, day, kind)
		  WHERE receipts.conversions IS DISTINCT FROM counted.conversions`); apart != 0 {
		t.Errorf("%d links, days and kinds have other conversions than their receipts add up to", apart)
	}
	// The receipts divide into accepted, duplicate and refused, and the
	// accepted into attributed and not.
	var divided [5]int64
	if err := g.pool.QueryRow(t.Context(),
		`SELECT count(*) FILTER (WHERE outcome = 'accepted'), count(*) FILTER (WHERE outcome = 'duplicate'),
		        count(*) FILTER (WHERE outcome = 'refused'), count(*) FILTER (WHERE attributed),
		        count(*) FILTER (WHERE NOT attributed)
		   FROM webhook_receipts`).Scan(&divided[0], &divided[1], &divided[2], &divided[3], &divided[4]); err != nil {
		t.Fatal(err)
	}
	if want := [5]int64{int64(sent), int64(duplicates), 2, int64(attributed), int64(unattributed)}; divided != want {
		t.Errorf("the receipts divide into %v, want %v: accepted, duplicate, refused, attributed and not", divided, want)
	}
	if sent != attributed+unattributed || sent != 49 || duplicates != 16 || unattributed != 16 {
		t.Errorf("%d messages were sent, %d attributed, %d not and %d sent again, want 49, 33, 16 and 16", sent, attributed, unattributed, duplicates)
	}
}

// A source may be deleted between the moment its endpoint reads it and the
// moment the receipt of a message is written.
func TestAReceptionToASourceDeletedMeanwhileReachesNoSource(t *testing.T) {
	g := newGround(t)
	now := g.clock.Now()
	if err := g.sources.Delete(t.Context(), g.owner, g.source.ID); err != nil {
		t.Fatal(err)
	}
	stranger, err := webhook.NewSecret(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	body := reporting(t, g.link, "signup", now, 1)
	for name, headers := range map[string]http.Header{
		"a message that would be accepted": signed(g.secrets[0], "msg_1", now, body),
		"a message that would be refused":  signed(stranger, "msg_2", now, body),
	} {
		got, err := g.receptions.Receive(t.Context(), g.source, g.secrets, headers, body)
		if !errors.Is(err, webhook.ErrSourceNotFound) {
			t.Errorf("%s: %+v (%v), want %v", name, got, err, webhook.ErrSourceNotFound)
		}
	}
	// So may its workspace be, after it: the seed deletes a demo workspace
	// with everything it has.
	lone := workspace(t, g.pool, 5)
	orphan, itsSecrets := g.newSource(t, lone, "Checkout")
	for _, statement := range []string{`DELETE FROM webhook_sources WHERE workspace_id = $1::uuid`, `DELETE FROM workspaces WHERE id = $1::uuid`} {
		if _, err := g.pool.Exec(t.Context(), statement, lone); err != nil {
			t.Fatal(err)
		}
	}
	if got, err := g.receptions.Receive(t.Context(), orphan, itsSecrets, signed(itsSecrets[0], "msg_1", now, body), body); !errors.Is(err, webhook.ErrSourceNotFound) {
		t.Errorf("a message to a source deleted with its workspace: %+v (%v), want %v", got, err, webhook.ErrSourceNotFound)
	}
	// A source that Signing did not give names nothing either.
	if _, err := g.receptions.Receive(t.Context(), webhook.Source{}, nil, signed(g.secrets[0], "msg_3", now, body), body); !errors.Is(err, webhook.ErrSourceNotFound) {
		t.Errorf("a source with no identifier: %v, want %v", err, webhook.ErrSourceNotFound)
	}
	if receipts, counted := g.number(t, `SELECT count(*) FROM webhook_receipts`), g.number(t, `SELECT count(*) FROM conversion_daily`); receipts != 0 || counted != 0 {
		t.Errorf("there are %d receipts and %d rows in the aggregate, want none of either", receipts, counted)
	}
}

// unread is a count of receptions refused before their body was read, as a
// test reads it.
type unread struct {
	day, source, workspace string
	reason                 webhook.Unread
	receptions             int64
}

// unread returns the counts of the receptions refused before their body
// was read, in the order of their day, their reason and their source.
func (g *ground) unread(t *testing.T) []unread {
	t.Helper()
	rows, err := g.pool.Query(context.WithoutCancel(t.Context()),
		`SELECT day::text, coalesce(source_id::text, ''), coalesce(workspace_id::text, ''), reason, receptions
		   FROM webhook_reception_counts ORDER BY day, reason, source_id`)
	if err != nil {
		t.Fatal(err)
	}
	counts, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (unread, error) {
		var count unread
		return count, row.Scan(&count.day, &count.source, &count.workspace, &count.reason, &count.receptions)
	})
	if err != nil {
		t.Fatal(err)
	}
	return counts
}

func TestTheReceptionsRefusedUnreadAreCountedByDaySourceAndReason(t *testing.T) {
	g := newGround(t)
	day := time.Date(2026, 11, 12, 0, 0, 0, 0, time.UTC)
	next := day.Add(24 * time.Hour)
	source, owner := g.source.ID, g.owner

	// The same row twice in one batch, a count of no source, and a second
	// batch that adds to both.
	if err := g.receptions.CountUnread(t.Context(), []webhook.UnreadCount{
		{Day: day, SourceID: source, Reason: webhook.UnreadRateLimited, Receptions: 3},
		{Day: day, Reason: webhook.UnreadSourceNotFound, Receptions: 2},
		{Day: day, SourceID: source, Reason: webhook.UnreadRateLimited, Receptions: 4},
		{Day: day, SourceID: source, Reason: webhook.UnreadBodyTooLarge, Receptions: 1},
		{Day: next, SourceID: source, Reason: webhook.UnreadSourceDisabled, Receptions: 5},
	}); err != nil {
		t.Fatal(err)
	}
	if err := g.receptions.CountUnread(t.Context(), []webhook.UnreadCount{
		{Day: day, Reason: webhook.UnreadSourceNotFound, Receptions: 1},
		{Day: day, SourceID: source, Reason: webhook.UnreadRateLimited, Receptions: 1},
	}); err != nil {
		t.Fatal(err)
	}
	want := []unread{
		{"2026-11-12", source, owner, webhook.UnreadBodyTooLarge, 1},
		{"2026-11-12", source, owner, webhook.UnreadRateLimited, 8},
		{"2026-11-12", "", "", webhook.UnreadSourceNotFound, 3},
		{"2026-11-13", source, owner, webhook.UnreadSourceDisabled, 5},
	}
	if counts := g.unread(t); !slices.Equal(counts, want) {
		t.Fatalf("the counts are %+v, want %+v", counts, want)
	}

	// The counts of a source that is not there are dropped, and the rest
	// of their batch is added.
	if err := g.receptions.CountUnread(t.Context(), []webhook.UnreadCount{
		{Day: day, SourceID: uuid.NewV7().String(), Reason: webhook.UnreadRateLimited, Receptions: 9},
		{Day: day, Reason: webhook.UnreadSourceNotFound, Receptions: 1},
	}); err != nil {
		t.Fatal(err)
	}
	want[2].receptions = 4
	if counts := g.unread(t); !slices.Equal(counts, want) {
		t.Errorf("after a batch with a source that is not there the counts are %+v, want %+v", counts, want)
	}
	// A batch with a count that the schema refuses adds nothing: here, one
	// for a limit that is of no source.
	if err := g.receptions.CountUnread(t.Context(), []webhook.UnreadCount{
		{Day: day, Reason: webhook.UnreadSourceNotFound, Receptions: 1},
		{Day: day, Reason: webhook.UnreadRateLimited, Receptions: 1},
	}); err == nil {
		t.Error("a count of a limit with no source was added")
	}
	if err := g.receptions.CountUnread(t.Context(), nil); err != nil {
		t.Errorf("no count at all: %v", err)
	}
	if counts := g.unread(t); !slices.Equal(counts, want) {
		t.Errorf("after a refused batch and an empty one the counts are %+v, want %+v", counts, want)
	}
}

// What a source leaves when it is deleted: its conversions stay counted,
// and its receipts and its counts go with it.
func TestDeletingASourceDeletesItsReceiptsAndLeavesItsConversions(t *testing.T) {
	g := newGround(t)
	now := g.clock.Now()
	day := time.Date(2026, 11, 12, 0, 0, 0, 0, time.UTC)
	billing, itsSecrets := g.newSource(t, g.owner, "Billing")

	// An accepted reception, a duplicate and a refused one of the source
	// that goes, and counts of what it refused unread.
	body := reporting(t, g.link, "signup", now, 3)
	g.send(t, "msg_1", body)
	g.send(t, "msg_1", body)
	g.send(t, "msg_2", reporting(t, g.link, "signup", now, 0))
	// And one accepted reception of the source that stays.
	theirs := reporting(t, g.link, "signup", now, 2)
	if _, err := g.receptions.Receive(t.Context(), billing, itsSecrets, signed(itsSecrets[0], "msg_1", now, theirs), theirs); err != nil {
		t.Fatal(err)
	}
	if err := g.receptions.CountUnread(t.Context(), []webhook.UnreadCount{
		{Day: day, SourceID: g.source.ID, Reason: webhook.UnreadRateLimited, Receptions: 3},
		{Day: day, SourceID: billing.ID, Reason: webhook.UnreadBodyTooLarge, Receptions: 1},
		{Day: day, Reason: webhook.UnreadSourceNotFound, Receptions: 2},
	}); err != nil {
		t.Fatal(err)
	}

	if err := g.sources.Delete(t.Context(), g.owner, g.source.ID); err != nil {
		t.Fatal(err)
	}
	if receipts := g.receipts(t, g.source.ID); len(receipts) != 0 {
		t.Errorf("the deleted source left the receipts %+v", receipts)
	}
	if receipts := g.outcomes(t, billing.ID); receipts != [3]int{1, 0, 0} {
		t.Errorf("the source that stays has the receipts %v, want its one accepted", receipts)
	}
	want := []unread{
		{"2026-11-12", billing.ID, g.owner, webhook.UnreadBodyTooLarge, 1},
		{"2026-11-12", "", "", webhook.UnreadSourceNotFound, 2},
	}
	if counts := g.unread(t); !slices.Equal(counts, want) {
		t.Errorf("the counts are %+v, want those of the source that stays and of none: %+v", counts, want)
	}
	// What both reported stays counted for the link.
	if counted := g.counted(t, g.link, "signup"); counted != 5 {
		t.Errorf("%d conversions are counted for the link, want the 5 that were reported", counted)
	}
}

// The outcomes and the reasons are code, repeated in the schema: the two
// name the same ones.
func TestTheSchemaAndTheCodeNameTheSameOutcomesAndReasons(t *testing.T) {
	pool := database(t)
	inSchema := func(table, constraint string) []string {
		t.Helper()
		var check string
		if err := pool.QueryRow(t.Context(),
			`SELECT pg_get_constraintdef(oid) FROM pg_constraint WHERE conrelid = $1::regclass AND conname = $2`,
			table, constraint).Scan(&check); err != nil {
			t.Fatalf("read the check %s: %v", constraint, err)
		}
		var named []string
		for _, match := range regexp.MustCompile(`'([a-z_]+)'`).FindAllStringSubmatch(check, -1) {
			named = append(named, match[1])
		}
		return named
	}
	outcomes := []string{string(webhook.Accepted), string(webhook.Duplicate), string(webhook.Refused)}
	if named := inSchema("webhook_receipts", "webhook_receipts_outcome_check"); !slices.Equal(named, outcomes) {
		t.Errorf("the schema accepts the outcomes %v and the code knows %v", named, outcomes)
	}
	reasons := []string{
		string(webhook.ReasonHeaders), string(webhook.ReasonSignature), string(webhook.ReasonTimestamp), string(webhook.ReasonPayload),
	}
	if named := inSchema("webhook_receipts", "webhook_receipts_reason_check"); !slices.Equal(named, reasons) {
		t.Errorf("the schema accepts the reasons %v and the code knows %v", named, reasons)
	}
	unread := []string{
		string(webhook.UnreadSourceNotFound), string(webhook.UnreadSourceDisabled),
		string(webhook.UnreadBodyTooLarge), string(webhook.UnreadRateLimited),
	}
	if named := inSchema("webhook_reception_counts", "webhook_reception_counts_reason_check"); !slices.Equal(named, unread) {
		t.Errorf("the schema accepts the reasons of the unread %v and the code knows %v", named, unread)
	}
}

// The conversions of a demo workspace are deleted for the seed that
// creates the workspace again, with what its sources leave. Those of any
// other workspace are not.
func TestOnlyTheConversionsOfADemoWorkspaceAreDeleted(t *testing.T) {
	g := newGround(t)
	now := g.clock.Now()
	day := time.Date(2026, 11, 12, 0, 0, 0, 0, time.UTC)
	ordinary := workspace(t, g.pool, 5)
	theirLink := g.newLink(t, ordinary, "their-link")
	theirSource, theirSecrets := g.newSource(t, ordinary, "Checkout")
	if _, err := g.pool.Exec(t.Context(), `UPDATE workspaces SET demo = true WHERE id = $1::uuid`, g.owner); err != nil {
		t.Fatal(err)
	}

	// In each workspace, a conversion that is counted, a refused reception
	// and a count of what was refused unread.
	g.send(t, "msg_1", reporting(t, g.link, "signup", now, 2))
	g.send(t, "msg_2", reporting(t, g.link, "signup", now, 0))
	for _, body := range [][]byte{reporting(t, theirLink, "signup", now, 3), reporting(t, theirLink, "signup", now, 0)} {
		if _, err := g.receptions.Receive(t.Context(), theirSource, theirSecrets, signed(theirSecrets[0], "msg_1", now, body), body); err != nil {
			t.Fatal(err)
		}
	}
	if err := g.receptions.CountUnread(t.Context(), []webhook.UnreadCount{
		{Day: day, SourceID: g.source.ID, Reason: webhook.UnreadRateLimited, Receptions: 1},
		{Day: day, SourceID: theirSource.ID, Reason: webhook.UnreadRateLimited, Receptions: 1},
	}); err != nil {
		t.Fatal(err)
	}

	for _, workspaceID := range []string{ordinary, g.owner} {
		tx, err := g.pool.Begin(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		if err := webhook.DeleteDemoConversions(t.Context(), tx, workspaceID); err != nil {
			t.Fatal(err)
		}
		if err := webhook.DeleteDemoSources(t.Context(), tx, workspaceID); err != nil {
			t.Fatal(err)
		}
		if err := tx.Commit(t.Context()); err != nil {
			t.Fatal(err)
		}
	}
	held := func(workspaceID string) [3]int64 {
		t.Helper()
		var rows [3]int64
		for i, table := range []string{"conversion_daily", "webhook_receipts", "webhook_reception_counts"} {
			rows[i] = g.number(t, `SELECT count(*) FROM `+table+` WHERE workspace_id = $1::uuid`, workspaceID)
		}
		return rows
	}
	if rows := held(g.owner); rows != [3]int64{} {
		t.Errorf("the demo workspace still has %v rows of conversions, receipts and counts", rows)
	}
	if rows := held(ordinary); rows != [3]int64{1, 2, 1} {
		t.Errorf("the workspace that is not a demo has %v rows of conversions, receipts and counts, want 1, 2 and 1", rows)
	}
	if counted := g.counted(t, theirLink, "signup"); counted != 3 {
		t.Errorf("%d conversions are counted in the workspace that is not a demo, want its 3", counted)
	}
	// And the links of the demo workspace, and the workspace, can now be
	// deleted.
	if _, err := g.pool.Exec(t.Context(), `DELETE FROM links WHERE workspace_id = $1::uuid`, g.owner); err != nil {
		t.Errorf("deleting the links of the demo workspace without their conversions: %v", err)
	}
	if _, err := g.pool.Exec(t.Context(), `DELETE FROM workspaces WHERE id = $1::uuid`, g.owner); err != nil {
		t.Errorf("deleting the demo workspace: %v", err)
	}
}
