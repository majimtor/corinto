//go:build integration

package rollup

import (
	"context"
	"crypto/rand"
	"io"
	"log/slog"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/majimtor/corinto/internal/ingest"
	"github.com/majimtor/corinto/internal/link"
	"github.com/majimtor/corinto/internal/postgres"
)

// traced tells a test every statement a pool sends.
type traced struct {
	mu sync.Mutex
	on func(sql string)
}

func (tr *traced) TraceQueryStart(ctx context.Context, _ *pgx.Conn, data pgx.TraceQueryStartData) context.Context {
	tr.mu.Lock()
	defer tr.mu.Unlock()
	if tr.on != nil {
		tr.on(data.SQL)
	}
	return ctx
}

func (*traced) TraceQueryEnd(context.Context, *pgx.Conn, pgx.TraceQueryEndData) {}

// poolWith returns another pool to the database of the stage, changed as a
// test says.
func (s *stage) poolWith(t *testing.T, change func(*pgxpool.Config)) *pgxpool.Pool {
	t.Helper()
	config, err := pgxpool.ParseConfig(s.pool.Config().ConnString())
	if err != nil {
		t.Fatal(err)
	}
	change(config)
	pool, err := pgxpool.NewWithConfig(t.Context(), config)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	return pool
}

// retention returns the retention job of a process whose database works
// nine hours ahead of UTC, and its log: the days it reasons with are the
// ones of UTC all the same.
func (s *stage) retention(t *testing.T) (*Retention, *lockedLog) {
	t.Helper()
	ahead := s.poolWith(t, func(config *pgxpool.Config) { config.ConnConfig.RuntimeParams["timezone"] = "Asia/Tokyo" })
	log := &lockedLog{}
	logger := slog.New(slog.NewJSONHandler(log, nil))
	return NewRetention(ahead, ingest.NewStore(ahead, logger), logger), log
}

// The moments a run compares with, by the clock and the calendar of the
// database: the one before which raw events are due, and the midnight in
// UTC before which aggregates are.
const (
	rawDue = `now() - interval '720 hours'`
	dayDue = `((date_trunc('day', now() AT TIME ZONE 'UTC') - interval '13 months') AT TIME ZONE 'UTC')`
)

// exec runs a statement that a test needs to prepare what it tests.
func (s *stage) exec(t *testing.T, sql string, arguments ...any) {
	t.Helper()
	if _, err := s.pool.Exec(t.Context(), sql, arguments...); err != nil {
		t.Fatal(err)
	}
}

// processedAt makes an event of the inbox one that was accepted at a
// moment, given as SQL, and processed a second later.
func (s *stage) processedAt(t *testing.T, event ingest.Event, moment string) {
	t.Helper()
	s.exec(t, `UPDATE event_inbox SET accepted_at = `+moment+`, processed_at = `+moment+` + interval '1 second' WHERE id = $1::uuid`, event.ID)
}

// sweep does a run that must not fail, and returns whether there was one.
func sweepOnce(t *testing.T, retention *Retention) bool {
	t.Helper()
	ran, err := retention.Sweep(t.Context())
	if err != nil {
		t.Fatalf("Sweep failed: %v", err)
	}
	return ran
}

// PLAN.md section 5: raw events are kept 30 days and aggregates 13 months,
// and a daily job deletes what is due and shows when it last ran.
func TestTheRetentionRunDeletesWhatIsDueAndNothingElse(t *testing.T) {
	s := newStage(t)
	retention, log := s.retention(t)

	// The inbox: a processed event a minute past its time, one a minute
	// short of it, and one that still waits and is twice as old.
	// They occurred today, whatever day the test runs on: accepting them
	// counts them on that day, and the count is not due.
	today := time.Now().UTC().Truncate(time.Second)
	due, kept, waiting := click(s.spring, s.acme, today), click(s.spring, s.acme, today), click(s.spring, s.acme, today)
	s.accept(t, due, kept, waiting)
	s.processedAt(t, due, rawDue+` - interval '1 minute'`)
	s.processedAt(t, kept, rawDue+` + interval '1 minute'`)
	s.exec(t, `UPDATE event_inbox SET accepted_at = now() - interval '60 days' WHERE id = $1::uuid`, waiting.ID)
	// The dead letters: accepted long ago, both; set aside a minute before
	// the moment, and a minute after.
	for _, moment := range []string{rawDue + ` - interval '1 minute'`, rawDue + ` + interval '1 minute'`} {
		s.exec(t, `INSERT INTO event_dead_letters (id, link_id, workspace_id, occurred_at, outcome, method, device, browser, class, rule,
		                                         rules_version, accepted_at, reason_sqlstate, dead_lettered_at)
		           VALUES (uuidv7(), $1::uuid, $2::uuid, now() - interval '90 days', 'redirected', 'GET', 'desktop', 'chrome',
		                   'presumed_human', 'presumed_human', 1, now() - interval '90 days', '23514', `+moment+`)`, s.spring, s.acme)
	}
	// The aggregates: the last hour and the day before the day that is
	// due, that day itself, and now.
	for _, hour := range []string{dayDue + ` - interval '1 hour'`, dayDue, `date_trunc('hour', now())`} {
		s.exec(t, `INSERT INTO link_hourly (link_id, workspace_id, hour, outcome, class, events)
		           VALUES ($1::uuid, $2::uuid, `+hour+`, 'redirected', 'presumed_human', 1)`, s.spring, s.acme)
	}
	for _, day := range []string{dayDue + ` - interval '1 day'`, dayDue, `now()`} {
		s.exec(t, `INSERT INTO link_daily_dimension (link_id, workspace_id, day, dimension, value, events)
		           VALUES ($1::uuid, $2::uuid, ((`+day+`) AT TIME ZONE 'UTC')::date, 'device', 'mobile', 1)`, s.spring, s.acme)
		s.exec(t, `INSERT INTO pipeline_counters (day, workspace_id, name, value)
		           VALUES (((`+day+`) AT TIME ZONE 'UTC')::date, $1::uuid, 'served', 5), (((`+day+`) AT TIME ZONE 'UTC')::date, NULL, 'not_found', 2)`, s.acme)
	}
	// The sessions: one past its lifetime, one left idle for longer than a
	// session may be, and one that is in use.
	for i, times := range []struct{ opened, seen string }{
		{`now() - interval '13 hours'`, `now()`},
		{`now() - interval '2 hours'`, `now() - interval '31 minutes'`},
		{`now() - interval '2 hours'`, `now() - interval '29 minutes'`},
	} {
		s.exec(t, `INSERT INTO sessions (workspace_id, token_hash, created_at, expires_at, last_seen_at)
		           VALUES ($1::uuid, sha256($2), `+times.opened+`, `+times.opened+` + interval '12 hours', `+times.seen+`)`, s.acme, []byte{byte(i)})
	}
	// The runs: one of long ago, and the one of yesterday.
	s.exec(t, `INSERT INTO retention_runs (started_at, finished_at) VALUES
	           (`+dayDue+` - interval '1 second', `+dayDue+`), (now() - interval '1 day', now() - interval '1 day')`)

	if !sweepOnce(t, retention) {
		t.Fatal("the run of today was not done")
	}
	for what, want := range map[string]struct {
		query string
		left  int64
	}{
		"the processed event past its time":             {`SELECT count(*) FROM event_inbox WHERE id = '` + due.ID + `'`, 0},
		"the processed event short of its time":         {`SELECT count(*) FROM event_inbox WHERE id = '` + kept.ID + `'`, 1},
		"the event that still waits":                    {`SELECT count(*) FROM event_inbox WHERE id = '` + waiting.ID + `' AND processed_at IS NULL`, 1},
		"the dead letter set aside before the moment":   {`SELECT count(*) FROM event_dead_letters WHERE dead_lettered_at < ` + rawDue, 0},
		"the dead letter set aside after the moment":    {`SELECT count(*) FROM event_dead_letters`, 1},
		"the hour before the day that is due":           {`SELECT count(*) FROM link_hourly WHERE hour < ` + dayDue, 0},
		"the hours from the day that is due on":         {`SELECT count(*) FROM link_hourly`, 2},
		"the breakdown of the day before":               {`SELECT count(*) FROM link_daily_dimension WHERE day < (` + dayDue + ` AT TIME ZONE 'UTC')::date`, 0},
		"the breakdowns from the day that is due on":    {`SELECT count(*) FROM link_daily_dimension`, 2},
		"the counters of the day before":                {`SELECT count(*) FROM pipeline_counters WHERE day < (` + dayDue + ` AT TIME ZONE 'UTC')::date`, 0},
		"the counters from the day that is due on":      {`SELECT count(*) FROM pipeline_counters WHERE name <> 'accepted'`, 4},
		"the count of the events accepted today":        {`SELECT count(*) FROM pipeline_counters WHERE name = 'accepted' AND value = 3`, 1},
		"the sessions that ended":                       {`SELECT count(*) FROM sessions WHERE expires_at <= now() OR last_seen_at <= now() - interval '30 minutes'`, 0},
		"the session in use":                            {`SELECT count(*) FROM sessions`, 1},
		"the run of long ago":                           {`SELECT count(*) FROM retention_runs WHERE started_at < ` + dayDue, 0},
		"the run of yesterday and the one of today":     {`SELECT count(*) FROM retention_runs`, 2},
		"the run of today, with its end and its counts": {`SELECT count(*) FROM retention_runs WHERE started_at > now() - interval '1 minute' AND finished_at BETWEEN started_at AND now() AND (inbox_events, dead_letters, hourly_rows, daily_rows, sessions, counters) = (1, 1, 1, 1, 2, 2)`, 1},
	} {
		if left := s.number(t, want.query); left != want.left {
			t.Errorf("%s: %d rows, want %d", what, left, want.left)
		}
	}
	finished := log.lines(t, "the retention run finished")
	if len(finished) != 1 || finished[0]["inbox_events"] != float64(1) || finished[0]["dead_letters"] != float64(1) ||
		finished[0]["hourly_rows"] != float64(1) || finished[0]["daily_rows"] != float64(1) ||
		finished[0]["sessions"] != float64(2) || finished[0]["counters"] != float64(2) {
		t.Errorf("the log says %v, want one run with what it deleted", finished)
	}
}

// One run a day, by the day of UTC: the first process that asks does it,
// and a run that never finished is done again.
func TestTheRetentionRunIsDoneOnceADay(t *testing.T) {
	s := newStage(t)
	retention, _ := s.retention(t)
	runs := func() int64 { return s.number(t, `SELECT count(*) FROM retention_runs`) }
	const midnight = `(date_trunc('day', now() AT TIME ZONE 'UTC') AT TIME ZONE 'UTC')`

	if !sweepOnce(t, retention) || runs() != 1 {
		t.Fatalf("the first time: %d runs", runs())
	}
	if sweepOnce(t, retention) || runs() != 1 {
		t.Fatalf("the run of today was done a second time: %d runs", runs())
	}
	// A run that began at the midnight of today is of today.
	s.exec(t, `UPDATE retention_runs SET started_at = `+midnight+`, finished_at = `+midnight)
	if sweepOnce(t, retention) || runs() != 1 {
		t.Fatalf("a run that began at midnight was not taken as the one of today: %d runs", runs())
	}
	// One that began a second earlier is of yesterday.
	s.exec(t, `UPDATE retention_runs SET started_at = `+midnight+` - interval '1 second'`)
	if !sweepOnce(t, retention) || runs() != 2 {
		t.Fatalf("after a run of yesterday, the one of today was not done: %d runs", runs())
	}
	// A run of today whose process stopped before the end does not count.
	s.exec(t, `UPDATE retention_runs SET finished_at = NULL WHERE started_at >= `+midnight)
	if !sweepOnce(t, retention) || runs() != 3 {
		t.Fatalf("after a run that never finished, the one of today was not done: %d runs", runs())
	}
	if unfinished := s.number(t, `SELECT count(*) FROM retention_runs WHERE finished_at IS NULL`); unfinished != 1 {
		t.Errorf("%d runs have no end, want the one that never finished, as it was", unfinished)
	}
	if sweepOnce(t, retention) || runs() != 3 {
		t.Errorf("the run of today was done again: %d runs", runs())
	}
}

// One process runs at a time: while another has the turn, a process does
// nothing and does not wait, and the turn is given back after a run.
func TestOneProcessDoesTheRetentionRunAtATime(t *testing.T) {
	s := newStage(t)
	retention, _ := s.retention(t)
	due := click(s.spring, s.acme, at(10, 0, 0))
	s.accept(t, due)
	s.processedAt(t, due, rawDue+` - interval '1 minute'`)

	// Another process is in the middle of a run.
	other, err := s.pool.Acquire(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	defer other.Release()
	turn := func(function string) bool {
		t.Helper()
		var answer bool
		if err := other.QueryRow(t.Context(), `SELECT `+function+`($1, $2)`, turnOfTheJobs, turnOfTheRetention).Scan(&answer); err != nil {
			t.Fatal(err)
		}
		return answer
	}
	if !turn("pg_try_advisory_lock") {
		t.Fatal("the turn could not be taken")
	}
	quick, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	if ran, err := retention.Sweep(quick); err != nil || ran {
		t.Fatalf("with the turn taken, Sweep ran = %t with the error %v; want nothing done and no wait", ran, err)
	}
	if runs, left := s.number(t, `SELECT count(*) FROM retention_runs`), s.number(t, `SELECT count(*) FROM event_inbox`); runs != 0 || left != 1 {
		t.Fatalf("with the turn taken there are %d runs and %d events, want none and the one that is due", runs, left)
	}

	// The other process ends, and this one does the run.
	if !turn("pg_advisory_unlock") {
		t.Fatal("the turn was not held")
	}
	if !sweepOnce(t, retention) || s.number(t, `SELECT count(*) FROM event_inbox`) != 0 {
		t.Fatal("with the turn free the run was not done")
	}
	// And gives the turn back: another process can take it.
	if !turn("pg_try_advisory_lock") {
		t.Error("the turn was not given back after the run")
	}
	turn("pg_advisory_unlock")
	// Also when nothing was to be done.
	if sweepOnce(t, retention) || !turn("pg_try_advisory_lock") {
		t.Error("the turn was not given back by a process that found the run done")
	}
	turn("pg_advisory_unlock")
}

// A run deletes in batches, and writes how far it got after each: one
// that stops halfway says what it deleted, gives the turn back, and the
// next run deletes the rest.
func TestARunDeletesInBatchesAndSaysHowFarItGot(t *testing.T) {
	s := newStage(t)
	events := make([]ingest.Event, 10)
	for i := range events {
		events[i] = click(s.spring, s.acme, at(10, i, 0))
	}
	s.accept(t, events...)
	for _, event := range events {
		s.processedAt(t, event, rawDue+` - interval '1 minute'`)
	}

	// The process is stopped when it sends its third batch of events.
	ctx, stop := context.WithCancel(t.Context())
	defer stop()
	statements := &traced{}
	batches := 0
	statements.on = func(sql string) {
		if strings.Contains(sql, "DELETE FROM event_inbox") {
			if batches++; batches == 3 {
				stop()
			}
		}
	}
	watched := s.poolWith(t, func(config *pgxpool.Config) { config.ConnConfig.Tracer = statements })
	logger := slog.New(slog.NewJSONHandler(io.Discard, nil))
	retention := NewRetention(watched, ingest.NewStore(watched, logger), logger)
	retention.batch = 3

	if ran, err := retention.Sweep(ctx); err == nil || !ran {
		t.Fatalf("a run that was stopped ended with ran = %t and the error %v", ran, err)
	}
	if left, said := s.number(t, `SELECT count(*) FROM event_inbox`), s.number(t, `SELECT count(*) FROM retention_runs WHERE finished_at IS NULL AND inbox_events = 6`); left != 4 || said != 1 {
		t.Fatalf("%d events are left and %d runs without an end say they deleted 6; want 4 and 1", left, said)
	}

	// The next one, with nobody stopping it: four batches of events, of
	// three, three, three and one, would be the ten; four are left, in two.
	statements.mu.Lock()
	batches = 0
	statements.on = func(sql string) {
		if strings.Contains(sql, "DELETE FROM event_inbox") {
			batches++
		}
	}
	statements.mu.Unlock()
	if !sweepOnce(t, retention) {
		t.Fatal("after a run that stopped halfway, the run of today was not done")
	}
	if left, said := s.number(t, `SELECT count(*) FROM event_inbox`), s.number(t, `SELECT count(*) FROM retention_runs WHERE finished_at IS NOT NULL AND inbox_events = 4`); left != 0 || said != 1 || batches != 2 {
		t.Errorf("%d events are left, %d finished runs say they deleted 4, in %d batches; want 0, 1 and 2", left, said, batches)
	}
	if runs := s.number(t, `SELECT count(*) FROM retention_runs`); runs != 2 {
		t.Errorf("%d runs, want the one that stopped and the one that finished", runs)
	}
}

// The table of the runs refuses what the code would not write.
func TestARunCannotEndBeforeItBeganNorDeleteLessThanNothing(t *testing.T) {
	s := newStage(t)
	for name, refused := range map[string]struct{ statement, constraint string }{
		"an end before the beginning":             {`INSERT INTO retention_runs (finished_at) VALUES (now() - interval '1 second')`, "retention_runs_check"},
		"events deleted below zero":               {`INSERT INTO retention_runs (inbox_events) VALUES (-1)`, "retention_runs_inbox_events_check"},
		"counters deleted below zero":             {`INSERT INTO retention_runs (counters) VALUES (-1)`, "retention_runs_counters_check"},
		"sessions deleted below zero":             {`INSERT INTO retention_runs (sessions) VALUES (-1)`, "retention_runs_sessions_check"},
		"receipts deleted below zero":             {`INSERT INTO retention_runs (receipts) VALUES (-1)`, "retention_runs_receipts_check"},
		"conversions deleted below zero":          {`INSERT INTO retention_runs (conversion_rows) VALUES (-1)`, "retention_runs_conversion_rows_check"},
		"counts of receptions deleted below zero": {`INSERT INTO retention_runs (reception_counts) VALUES (-1)`, "retention_runs_reception_counts_check"},
		"figures erased below zero":               {`INSERT INTO retention_runs (erased_rows) VALUES (-1)`, "retention_runs_erased_rows_check"},
	} {
		_, err := s.pool.Exec(t.Context(), refused.statement)
		if refusal, ok := postgres.Refused(err); !ok || refusal.Code != "23514" || refusal.Constraint != refused.constraint {
			t.Errorf("%s: the statement ended with %v, want it refused by %s", name, err, refused.constraint)
		}
	}
}

// source creates a webhook source of a workspace, straight in the
// database: a run reads no secret, and this one opens under no key.
func (s *stage) source(t *testing.T, workspaceID string) string {
	t.Helper()
	var id string
	sealed := append([]byte{1}, make([]byte, 60)...)
	if err := s.pool.QueryRow(t.Context(),
		`INSERT INTO webhook_sources (workspace_id, name, sealed_secret) VALUES ($1::uuid, 'Checkout', $2) RETURNING id::text`,
		workspaceID, sealed).Scan(&id); err != nil {
		t.Fatal(err)
	}
	return id
}

// receipt writes the receipt of a message that arrived at a moment, given
// as SQL: an accepted one when it names a link, and one refused for its
// signature when it names none.
func (s *stage) receipt(t *testing.T, sourceID, workspaceID, message, moment, linkID string) {
	t.Helper()
	if linkID == "" {
		s.exec(t, `INSERT INTO webhook_receipts (source_id, workspace_id, received_at, message_id, body_bytes, outcome, reason)
		           VALUES ($1::uuid, $2::uuid, `+moment+`, $3, 10, 'refused', 'signature_invalid')`, sourceID, workspaceID, message)
		return
	}
	s.exec(t, `INSERT INTO webhook_receipts (source_id, workspace_id, received_at, message_id, body_bytes, outcome,
	                                        link_id, kind, day, conversions, attributed)
	           VALUES ($1::uuid, $2::uuid, `+moment+`, $3, 10, 'accepted', $4::uuid, 'signup', ((`+moment+`) AT TIME ZONE 'UTC')::date, 1, true)`,
		sourceID, workspaceID, message, linkID)
}

// PLAN.md section 5: a receipt is due 30 days after its message arrived,
// and the conversions and the counts of the receptions are kept as long as
// the aggregates. The run deletes what is due of each and nothing else,
// says how much, and an identifier whose receipt is gone is free again.
func TestTheRetentionRunDeletesWhatIsDueOfTheReceptions(t *testing.T) {
	s := newStage(t)
	retention, log := s.retention(t)
	source := s.source(t, s.acme)

	// The receipts: an accepted one and a refused one a minute past their
	// time, and one of each a minute short of it.
	s.receipt(t, source, s.acme, "msg_due", rawDue+` - interval '1 minute'`, s.spring)
	s.receipt(t, source, s.acme, "msg_refused", rawDue+` - interval '1 minute'`, "")
	s.receipt(t, source, s.acme, "msg_kept", rawDue+` + interval '1 minute'`, s.spring)
	s.receipt(t, source, s.acme, "msg_refused", rawDue+` + interval '1 minute'`, "")
	// The conversions and the counts of what was refused unread: the day
	// before the day that is due, that day itself, and today. The counts
	// are of a source, and of none.
	for _, day := range []string{dayDue + ` - interval '1 day'`, dayDue, `now()`} {
		date := `((` + day + `) AT TIME ZONE 'UTC')::date`
		s.exec(t, `INSERT INTO conversion_daily (link_id, workspace_id, day, kind, conversions)
		           VALUES ($1::uuid, $2::uuid, `+date+`, 'signup', 3)`, s.spring, s.acme)
		s.exec(t, `INSERT INTO webhook_reception_counts (day, source_id, workspace_id, reason, receptions)
		           VALUES (`+date+`, $1::uuid, $2::uuid, 'rate_limited', 7), (`+date+`, NULL, NULL, 'source_not_found', 9)`, source, s.acme)
	}

	if !sweepOnce(t, retention) {
		t.Fatal("the run of today was not done")
	}
	for what, want := range map[string]struct {
		query string
		left  int64
	}{
		"the receipts past their time":                {`SELECT count(*) FROM webhook_receipts WHERE received_at < ` + rawDue, 0},
		"the receipts short of their time":            {`SELECT count(*) FROM webhook_receipts WHERE message_id IN ('msg_kept', 'msg_refused')`, 2},
		"the conversions of the day before":           {`SELECT count(*) FROM conversion_daily WHERE day < (` + dayDue + ` AT TIME ZONE 'UTC')::date`, 0},
		"the conversions from the day that is due on": {`SELECT count(*) FROM conversion_daily`, 2},
		"the counts of the day before":                {`SELECT count(*) FROM webhook_reception_counts WHERE day < (` + dayDue + ` AT TIME ZONE 'UTC')::date`, 0},
		"the counts from the day that is due on":      {`SELECT count(*) FROM webhook_reception_counts`, 4},
		"the run of today, with what it deleted": {`SELECT count(*) FROM retention_runs WHERE finished_at IS NOT NULL
		     AND (receipts, conversion_rows, reception_counts, erased_rows) = (2, 1, 2, 0)
		     AND (inbox_events, dead_letters, hourly_rows, daily_rows, sessions, counters) = (0, 0, 0, 0, 0, 0)`, 1},
	} {
		if left := s.number(t, want.query); left != want.left {
			t.Errorf("%s: %d rows, want %d", what, left, want.left)
		}
	}
	finished := log.lines(t, "the retention run finished")
	if len(finished) != 1 || finished[0]["receipts"] != float64(2) || finished[0]["conversion_rows"] != float64(1) ||
		finished[0]["reception_counts"] != float64(2) || finished[0]["erased_rows"] != float64(0) {
		t.Errorf("the log says %v, want one run with what it deleted of the receptions", finished)
	}

	// The identifier whose receipt is gone is free again, and the one whose
	// receipt is kept is not: the source is told that its message is a
	// duplicate for as long as its receipt is there, and no longer.
	s.receipt(t, source, s.acme, "msg_due", `now()`, s.spring)
	_, err := s.pool.Exec(t.Context(),
		`INSERT INTO webhook_receipts (source_id, workspace_id, received_at, message_id, body_bytes, outcome,
		                               link_id, kind, day, conversions, attributed)
		 VALUES ($1::uuid, $2::uuid, now(), 'msg_kept', 10, 'accepted', $3::uuid, 'signup', now()::date, 1, true)`, source, s.acme, s.spring)
	if refusal, ok := postgres.Refused(err); !ok || refusal.Constraint != "webhook_receipts_accepted_key" {
		t.Errorf("a second accepted receipt under an identifier that is remembered ended with %v, want it refused", err)
	}

	// The two indexes a run and the counts of a day read by are there.
	if indexes := s.number(t, `SELECT count(*) FROM pg_indexes WHERE tablename = 'webhook_receipts'
	     AND indexdef ~ '\(received_at\)$|\(source_id, received_at\)$'`); indexes != 2 {
		t.Errorf("the receipts have %d indexes by the moment they arrived, want the one of the run and the one of a source", indexes)
	}
}

// PLAN.md section 2: deleting a link erases its figures. The run that
// follows does it: the hours, the breakdowns and the conversions of a link
// that was deleted go, whatever their day, in as many batches as it takes.
// The figures of every other link stay, and so do the receipts and the
// events of the deleted one, which have their own time. What is counted for
// the link after it was deleted, by an event that was on its way, goes with
// the next run.
func TestTheRetentionRunErasesTheFiguresOfDeletedLinks(t *testing.T) {
	s := newStage(t)
	retention, log := s.retention(t)
	retention.batch = 2
	source := s.source(t, s.acme)
	figures := func(linkID, workspaceID string, hours int) {
		t.Helper()
		for hour := range hours {
			s.exec(t, `INSERT INTO link_hourly (link_id, workspace_id, hour, outcome, class, events)
			           VALUES ($1::uuid, $2::uuid, date_trunc('hour', now()) - make_interval(hours => $3), 'redirected', 'presumed_human', 1)`,
				linkID, workspaceID, hour)
		}
		for _, value := range []string{"mobile", "desktop"} {
			s.exec(t, `INSERT INTO link_daily_dimension (link_id, workspace_id, day, dimension, value, events)
			           VALUES ($1::uuid, $2::uuid, (now() AT TIME ZONE 'UTC')::date, 'device', $3, 1)`, linkID, workspaceID, value)
		}
		for _, kind := range []string{"signup", "purchase"} {
			s.exec(t, `INSERT INTO conversion_daily (link_id, workspace_id, day, kind, conversions)
			           VALUES ($1::uuid, $2::uuid, (now() AT TIME ZONE 'UTC')::date, $3, 4)`, linkID, workspaceID, kind)
		}
	}
	figures(s.spring, s.acme, 2)
	figures(s.summer, s.acme, 3)
	figures(s.autumn, s.globex, 1)
	// What is of the link and is not a figure: the receipt of a message
	// that named it, and an event of it that was processed.
	s.receipt(t, source, s.acme, "msg_summer", `now()`, s.summer)
	visit := click(s.summer, s.acme, time.Now().UTC().Truncate(time.Second))
	s.accept(t, visit)
	s.processedAt(t, visit, `now() - interval '1 minute'`)

	rows := func(linkID string) [3]int64 {
		t.Helper()
		var counted [3]int64
		for i, table := range []string{"link_hourly", "link_daily_dimension", "conversion_daily"} {
			counted[i] = s.number(t, `SELECT count(*) FROM `+table+` WHERE link_id = $1::uuid`, linkID)
		}
		return counted
	}
	erased := func(run string) int64 {
		t.Helper()
		return s.number(t, `SELECT erased_rows FROM retention_runs WHERE finished_at IS NOT NULL AND started_at `+run+`
		                     AND (hourly_rows, daily_rows, conversion_rows, receipts, inbox_events) = (0, 0, 0, 0, 0)`)
	}

	// Nothing is deleted yet, and nothing is erased.
	if !sweepOnce(t, retention) {
		t.Fatal("the run was not done")
	}
	if got := rows(s.summer); got != [3]int64{3, 2, 2} || erased(`> now() - interval '1 minute'`) != 0 {
		t.Fatalf("with no link deleted the run left %v of the link, want everything", got)
	}

	// The link is deleted, and another is disabled, which erases nothing.
	// The figures of the deleted one are still there, and the next run, a
	// day later, erases them.
	links := link.NewStore(s.pool, "go.example.dev", rand.Reader)
	if err := links.Delete(t.Context(), s.acme, s.summer); err != nil {
		t.Fatal(err)
	}
	if _, err := links.Disable(t.Context(), s.acme, s.spring); err != nil {
		t.Fatal(err)
	}
	if got := rows(s.summer); got != [3]int64{3, 2, 2} {
		t.Errorf("deleting the link left %v of its figures, want them all until the run", got)
	}
	aDayOn := func() {
		t.Helper()
		s.exec(t, `UPDATE retention_runs SET started_at = started_at - interval '1 day', finished_at = finished_at - interval '1 day'`)
	}
	aDayOn()
	if !sweepOnce(t, retention) {
		t.Fatal("the run of the next day was not done")
	}
	if got := rows(s.summer); got != [3]int64{} {
		t.Errorf("after the run the deleted link has %v rows of figures, want none", got)
	}
	if got := erased(`> now() - interval '1 minute'`); got != 7 {
		t.Errorf("the run says it erased %d rows, want the 7 of the link", got)
	}
	if spring, autumn := rows(s.spring), rows(s.autumn); spring != [3]int64{2, 2, 2} || autumn != [3]int64{1, 2, 2} {
		t.Errorf("the run left %v of a disabled link of the workspace and %v of a link of another, want all of both", spring, autumn)
	}
	if receipts, events := s.number(t, `SELECT count(*) FROM webhook_receipts WHERE link_id = $1::uuid`, s.summer),
		s.number(t, `SELECT count(*) FROM event_inbox WHERE link_id = $1::uuid`, s.summer); receipts != 1 || events != 1 {
		t.Errorf("the run left %d receipts and %d events of the deleted link, want the one of each: they have their own time", receipts, events)
	}
	if finished := log.lines(t, "the retention run finished"); len(finished) != 2 || finished[1]["erased_rows"] != float64(7) {
		t.Errorf("the log says %v, want the second run with the 7 rows it erased", finished)
	}

	// An event of the link that was on its way is counted after all, and
	// the run of the day after erases what it added.
	s.exec(t, `INSERT INTO link_hourly (link_id, workspace_id, hour, outcome, class, events)
	           VALUES ($1::uuid, $2::uuid, date_trunc('hour', now()), 'redirected', 'crawler', 1)`, s.summer, s.acme)
	aDayOn()
	if !sweepOnce(t, retention) {
		t.Fatal("the run of the day after was not done")
	}
	if got := rows(s.summer); got != [3]int64{} || erased(`> now() - interval '1 minute'`) != 1 {
		t.Errorf("after the third run the deleted link has %v rows of figures, want none and one erased", got)
	}
}
