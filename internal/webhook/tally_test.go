package webhook

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"os"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/jackc/pgx/v5/pgconn"
)

var errAway = errors.New("the database is away")

// fakeCounter is where a tally of these tests writes: it adds up what it is
// given, fails as a test tells it to, and remembers how often it was asked.
type fakeCounter struct {
	mu sync.Mutex
	// failure, when set, is what every call answers, having written
	// nothing.
	failure error
	// held, when set, is what a call waits for before it answers, for as
	// long as it is allowed.
	held    chan struct{}
	calls   int
	rows    []int
	written map[string]int64
}

func (f *fakeCounter) CountUnread(ctx context.Context, counts []UnreadCount) error {
	f.mu.Lock()
	f.calls++
	f.rows = append(f.rows, len(counts))
	failure, held := f.failure, f.held
	f.mu.Unlock()
	if held != nil {
		select {
		case <-held:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	if failure != nil {
		return failure
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.written == nil {
		f.written = make(map[string]int64)
	}
	for _, count := range counts {
		f.written[unreadName(count.Day.Format(time.DateOnly), count.SourceID, count.Reason)] += count.Receptions
	}
	return nil
}

func (f *fakeCounter) set(change func(*fakeCounter)) {
	f.mu.Lock()
	defer f.mu.Unlock()
	change(f)
}

// said returns how often the counter was asked, with how many rows each
// time, and what it holds.
func (f *fakeCounter) said() (int, []int, map[string]int64) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.calls, append([]int(nil), f.rows...), maps.Clone(f.written)
}

// unreadName is how the tests name a count: its day, its source and its
// reason.
func unreadName(day, source string, reason Unread) string {
	return day + "/" + source + "/" + string(reason)
}

// lockedLog is a log that the tally writes while the test reads.
type lockedLog struct {
	mu      sync.Mutex
	written bytes.Buffer
}

func (l *lockedLog) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.written.Write(p)
}

func (l *lockedLog) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.written.String()
}

// lines returns the lines of the log that carry a message.
func (l *lockedLog) lines(t *testing.T, message string) []map[string]any {
	t.Helper()
	var found []map[string]any
	for line := range strings.Lines(l.String()) {
		var entry map[string]any
		if err := json.Unmarshal([]byte(line), &entry); err != nil {
			t.Fatalf("a line of the log is not JSON: %q", line)
		}
		if entry["msg"] == message {
			found = append(found, entry)
		}
	}
	return found
}

// tallying returns a tally that is being written, its log, and what stops
// it and waits for its last write. It is for tests inside a bubble, where
// time is the test's.
func tallying(t *testing.T, to UnreadCounter) (*Tally, *lockedLog, func()) {
	t.Helper()
	log := &lockedLog{}
	tally := NewTally(to, slog.New(slog.NewJSONHandler(log, nil)))
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan struct{})
	go func() {
		defer close(done)
		tally.Run(ctx)
	}()
	return tally, log, func() {
		cancel()
		<-done
	}
}

// held returns how many counts a tally holds, and what they add up to.
func held(tally *Tally) (int, int64) {
	tally.mu.Lock()
	defer tally.mu.Unlock()
	var total int64
	for _, receptions := range tally.counts {
		total += receptions
	}
	return len(tally.counts), total
}

const (
	messageWaiting = "the counts of the receptions refused unread could not be written, and wait"
	messageBack    = "the counts of the receptions refused unread are written again"
	messageDropped = "the counts of the receptions refused unread were refused, and are dropped"

	sourceA = "019a7a3e-0000-7000-8000-00000000000a"
	sourceB = "019a7a3e-0000-7000-8000-00000000000b"
)

// The first instant of time inside a bubble: midnight of the first day of
// 2000, in UTC.
var bubble = time.Date(2000, 1, 1, 0, 0, 0, 0, time.UTC)

// docs/delivery-semantics.md states how often the counts are written and
// how long the last write may take. Whoever changes one changes it there,
// and here.
func TestTheParametersOfATallyAreTheOnesTheDocumentStates(t *testing.T) {
	if TallyEvery != time.Second || LastTally != 3*time.Second {
		t.Errorf("a write every %s and a last write of %s", TallyEvery, LastTally)
	}
	document, err := os.ReadFile("../../docs/delivery-semantics.md")
	if err != nil {
		t.Fatal(err)
	}
	// As one line, whatever the width the document is wrapped at.
	text := strings.Join(strings.Fields(string(document)), " ")
	for _, said := range []string{
		"taken in the memory of `api` and written once a second",
		"written once a second, and once more when `api` stops, for at most 3 seconds",
	} {
		if !strings.Contains(text, said) {
			t.Errorf("docs/delivery-semantics.md does not say %q", said)
		}
	}
}

// What is counted in memory is written with the interval, one row for each
// day, source and reason, and then forgotten. Nothing is written when
// nothing was counted.
func TestATallyWritesItsCountsWithTheIntervalByDaySourceAndReason(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		to := &fakeCounter{}
		tally, _, stop := tallying(t, to)
		defer stop()

		lastSecond, nextDay := bubble.Add(24*time.Hour-time.Second), bubble.Add(24*time.Hour)
		for range 3 {
			tally.Add(UnreadRateLimited, sourceA, bubble)
		}
		tally.Add(UnreadRateLimited, sourceA, lastSecond)
		tally.Add(UnreadRateLimited, sourceA, nextDay)
		tally.Add(UnreadRateLimited, sourceB, bubble)
		tally.Add(UnreadBodyTooLarge, sourceA, bubble)
		tally.Add(UnreadSourceDisabled, sourceA, bubble)
		tally.Add(UnreadSourceNotFound, "", bubble)
		tally.Add(UnreadSourceNotFound, "", bubble)
		// A moment given in another zone is of its day in UTC.
		tally.Add(UnreadSourceNotFound, "", nextDay.In(time.FixedZone("", -5*60*60)))

		synctest.Wait()
		if calls, _, _ := to.said(); calls != 0 {
			t.Fatalf("the counter was asked %d times before the interval", calls)
		}
		time.Sleep(TallyEvery)
		synctest.Wait()
		calls, rows, written := to.said()
		want := map[string]int64{
			unreadName("2000-01-01", sourceA, UnreadRateLimited):    4,
			unreadName("2000-01-02", sourceA, UnreadRateLimited):    1,
			unreadName("2000-01-01", sourceB, UnreadRateLimited):    1,
			unreadName("2000-01-01", sourceA, UnreadBodyTooLarge):   1,
			unreadName("2000-01-01", sourceA, UnreadSourceDisabled): 1,
			unreadName("2000-01-01", "", UnreadSourceNotFound):      2,
			unreadName("2000-01-02", "", UnreadSourceNotFound):      1,
		}
		if calls != 1 || rows[0] != len(want) || !maps.Equal(written, want) {
			t.Errorf("after the interval the counter was asked %d times with %v rows and holds %v, want once and %v", calls, rows, written, want)
		}
		if kept, _ := held(tally); kept != 0 {
			t.Errorf("the tally still holds %d counts that it wrote", kept)
		}

		// Nothing counted, nothing written: the database is left alone.
		time.Sleep(5 * TallyEvery)
		synctest.Wait()
		if calls, _, _ := to.said(); calls != 1 {
			t.Errorf("with nothing counted the counter was asked %d times in all, want the one of before", calls)
		}
		// What is counted afterwards is written on its own.
		tally.Add(UnreadRateLimited, sourceA, bubble)
		time.Sleep(TallyEvery)
		synctest.Wait()
		if calls, rows, written := to.said(); calls != 2 || rows[1] != 1 ||
			written[unreadName("2000-01-01", sourceA, UnreadRateLimited)] != 5 {
			t.Errorf("a count taken later: asked %d times with %v rows, holding %v", calls, rows, written)
		}
	})
}

// Counts that could not be written wait in the tally with what is counted
// meanwhile, and are written once when the database answers. The outage is
// said once when it begins and once when it ends.
func TestCountsThatCouldNotBeWrittenWaitForTheDatabase(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		to := &fakeCounter{failure: errAway}
		tally, log, stop := tallying(t, to)
		defer stop()

		for round := range 4 {
			for range 10 {
				tally.Add(UnreadRateLimited, sourceA, bubble)
			}
			tally.Add(UnreadSourceNotFound, "", bubble)
			time.Sleep(TallyEvery)
			synctest.Wait()
			if kept, total := held(tally); kept != 2 || total != int64(11*(round+1)) {
				t.Fatalf("after %d writes that failed the tally holds %d counts of %d receptions, want 2 of %d",
					round+1, kept, total, 11*(round+1))
			}
		}
		if calls, rows, written := to.said(); calls != 4 || rows[3] != 2 || len(written) != 0 {
			t.Fatalf("while the database is away the counter was asked %d times with %v rows and holds %v", calls, rows, written)
		}

		to.set(func(f *fakeCounter) { f.failure = nil })
		time.Sleep(TallyEvery)
		synctest.Wait()
		_, _, written := to.said()
		want := map[string]int64{
			unreadName("2000-01-01", sourceA, UnreadRateLimited): 40,
			unreadName("2000-01-01", "", UnreadSourceNotFound):   4,
		}
		if !maps.Equal(written, want) {
			t.Errorf("once the database answers the counter holds %v, want %v", written, want)
		}
		if kept, _ := held(tally); kept != 0 {
			t.Errorf("the tally still holds %d counts that it wrote", kept)
		}
		waiting, back := log.lines(t, messageWaiting), log.lines(t, messageBack)
		if len(waiting) != 1 || len(back) != 1 || waiting[0]["error"] != errAway.Error() {
			t.Errorf("the log says %v that the counts wait and %v that they are written again, want once each", waiting, back)
		}
	})
}

// A clean stop writes first: what was counted when the process is told to
// stop is written before Run returns, without waiting for the interval.
func TestACleanStopWritesTheCountsFirst(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		to := &fakeCounter{}
		tally, _, stop := tallying(t, to)
		tally.Add(UnreadBodyTooLarge, sourceA, bubble)
		tally.Add(UnreadSourceNotFound, "", bubble)

		started := time.Now()
		stop()
		calls, _, written := to.said()
		if calls != 1 || len(written) != 2 || time.Since(started) != 0 {
			t.Errorf("after %s the counter was asked %d times and holds %v, want both counts and no time passed",
				time.Since(started), calls, written)
		}
	})
}

// The last write takes LastTally at the most: a process that stops does
// not wait for a database that is away. A write cut off by the stop is not
// an outage.
func TestTheLastWriteOfATallyIsBounded(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		to := &fakeCounter{held: make(chan struct{})}
		tally, log, stop := tallying(t, to)
		tally.Add(UnreadBodyTooLarge, sourceA, bubble)

		started := time.Now()
		stop()
		if elapsed := time.Since(started); elapsed != LastTally {
			t.Errorf("the tally stopped after %s, want %s", elapsed, LastTally)
		}
		if kept, total := held(tally); kept != 1 || total != 1 {
			t.Errorf("the tally holds %d counts of %d receptions, want the one it could not write", kept, total)
		}
		if waiting := log.lines(t, messageWaiting); len(waiting) != 0 {
			t.Errorf("the log says the counts wait: %v", waiting)
		}
	})
}

// A database that does not answer is given up after a few seconds, so that
// it does not hold the writer, and what it was given is tried again.
func TestAWriteThatDoesNotAnswerIsGivenUpAndTriedAgain(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		to := &fakeCounter{held: make(chan struct{})}
		tally, log, stop := tallying(t, to)
		defer stop()
		tally.Add(UnreadRateLimited, sourceA, bubble)

		time.Sleep(TallyEvery)
		synctest.Wait()
		// Two more are counted while the write waits: one of the same
		// source and reason, which the count that comes back is added to.
		tally.Add(UnreadRateLimited, sourceA, bubble)
		tally.Add(UnreadBodyTooLarge, sourceA, bubble)
		time.Sleep(tallyTimeout - time.Nanosecond)
		synctest.Wait()
		if calls, _, _ := to.said(); calls != 1 || len(log.lines(t, messageWaiting)) != 0 {
			t.Fatalf("a nanosecond before its time is up the write was given up: %d calls, log %s", calls, log.String())
		}
		// Its time is up: the count went back, and the write that was due
		// meanwhile has taken it again with the others.
		time.Sleep(time.Nanosecond)
		synctest.Wait()
		calls, rows, _ := to.said()
		waiting := log.lines(t, messageWaiting)
		if calls != 2 || rows[1] != 2 || len(waiting) != 1 || waiting[0]["error"] != context.DeadlineExceeded.Error() {
			t.Fatalf("after its time the counter was asked %d times with %v rows and the log says %v, want a second write of both counts and the wait said once",
				calls, rows, waiting)
		}

		close(to.held)
		synctest.Wait()
		_, _, written := to.said()
		want := map[string]int64{
			unreadName("2000-01-01", sourceA, UnreadRateLimited):  2,
			unreadName("2000-01-01", sourceA, UnreadBodyTooLarge): 1,
		}
		if !maps.Equal(written, want) {
			t.Errorf("once the database answers the counter holds %v, want %v", written, want)
		}
		if back := log.lines(t, messageBack); len(back) != 1 {
			t.Errorf("the log says %d times that the counts are written again, want once", len(back))
		}
	})
}

// Counts that the database refuses for what they hold would be refused
// again: they are dropped, so that the ones that follow do not wait behind
// them. The log has the code of the refusal and not its text, which quotes
// what was refused.
func TestCountsTheDatabaseRefusesAreDropped(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		refusal := &pgconn.PgError{
			Code: "23514", ConstraintName: "webhook_reception_counts_owner",
			Message: "sentinel-of-the-message", Detail: "sentinel-of-the-detail",
		}
		to := &fakeCounter{failure: fmt.Errorf("add to the counts: %w", refusal)}
		tally, log, stop := tallying(t, to)
		defer stop()
		tally.Add(UnreadRateLimited, sourceA, bubble)

		time.Sleep(TallyEvery)
		synctest.Wait()
		dropped := log.lines(t, messageDropped)
		if kept, _ := held(tally); kept != 0 || len(dropped) != 1 ||
			dropped[0]["sqlstate"] != "23514" || dropped[0]["constraint"] != "webhook_reception_counts_owner" {
			t.Fatalf("the tally holds %d counts and the log says %v, want none held and the refusal said once with its code", kept, dropped)
		}
		if strings.Contains(log.String(), "sentinel") || len(log.lines(t, messageWaiting)) != 0 {
			t.Errorf("the log quotes the answer of the database, or says that the counts wait: %s", log.String())
		}

		// What is counted afterwards is written, and nothing says that an
		// outage ended: there was none.
		to.set(func(f *fakeCounter) { f.failure = nil })
		tally.Add(UnreadBodyTooLarge, sourceB, bubble)
		time.Sleep(TallyEvery)
		synctest.Wait()
		_, _, written := to.said()
		if want := map[string]int64{unreadName("2000-01-01", sourceB, UnreadBodyTooLarge): 1}; !maps.Equal(written, want) {
			t.Errorf("after a refusal the counter holds %v, want %v", written, want)
		}
		if back := log.lines(t, messageBack); len(back) != 0 {
			t.Errorf("the log says an outage ended: %v", back)
		}
	})
}

// Counting does not wait for whoever writes, and no count is lost between
// those that count and the one that writes.
func TestConcurrentReceptionsAreAllCounted(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		to := &fakeCounter{}
		tally, _, stop := tallying(t, to)

		const counters, each = 8, 500
		var counting sync.WaitGroup
		for n := range counters {
			counting.Go(func() {
				for i := range each {
					tally.Add(UnreadRateLimited, sourceA, bubble)
					if i%100 == n {
						time.Sleep(TallyEvery / 3)
					}
				}
			})
		}
		counting.Wait()
		stop()
		if _, _, written := to.said(); written[unreadName("2000-01-01", sourceA, UnreadRateLimited)] != counters*each {
			t.Errorf("the counter holds %v, want %d receptions", written, counters*each)
		}
	})
}

// Counting performs no input or output: it returns while a write is held.
func TestCountingDoesNotWaitForTheDatabase(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		to := &fakeCounter{held: make(chan struct{})}
		tally, _, stop := tallying(t, to)
		defer stop()
		defer close(to.held)
		tally.Add(UnreadRateLimited, sourceA, bubble)
		time.Sleep(TallyEvery)
		synctest.Wait()
		if calls, _, _ := to.said(); calls != 1 {
			t.Fatalf("the counter was asked %d times, want once and held", calls)
		}

		started := time.Now()
		tally.Add(UnreadRateLimited, sourceA, bubble)
		if kept, total := held(tally); time.Since(started) != 0 || kept != 1 || total != 1 {
			t.Errorf("counting during a write took %s and the tally holds %d counts of %d receptions", time.Since(started), kept, total)
		}
	})
}
