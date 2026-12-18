package webhook

import (
	"context"
	"log/slog"
	"sync"
	"time"

	"github.com/majimtor/corinto/internal/postgres"
)

const (
	// TallyEvery is how often the counts taken in memory are written.
	TallyEvery = time.Second
	// LastTally is how long the write of a process that stops may take.
	LastTally = 3 * time.Second

	// tallyTimeout bounds one write of the counts. A database that does
	// not answer must not hold the writer: what it holds is tried again at
	// the next write.
	tallyTimeout = 5 * time.Second
)

// UnreadCounter is where a tally writes what it counted. *Receptions is the
// one of the processes.
type UnreadCounter interface {
	CountUnread(ctx context.Context, counts []UnreadCount) error
}

// unreadOf is the key of a count in memory.
type unreadOf struct {
	// day is the number of the UTC day, counted from 1970.
	day    int64
	source string
	reason Unread
}

const secondsInADay = 24 * 60 * 60

// A Tally counts, in the memory of a process, the receptions refused
// before their body was read, and writes the counts every TallyEvery. Such
// a reception is refused without the database: writing each one down as it
// comes would let anyone who knows the address of a source cause a write
// with every request. What is counted and not yet written is lost with the
// process (docs/delivery-semantics.md, declared limits of conversions).
type Tally struct {
	to     UnreadCounter
	logger *slog.Logger

	mu     sync.Mutex
	counts map[unreadOf]int64

	// failing is whether the last write failed. Only Run touches it.
	failing bool
}

// NewTally returns a tally with nothing counted, which writes to a
// counter. Run writes what it holds.
func NewTally(to UnreadCounter, logger *slog.Logger) *Tally {
	return &Tally{to: to, logger: logger, counts: make(map[unreadOf]int64)}
}

// Add counts one reception refused for a reason, on the UTC day of a
// moment. The source is empty when the reason is UnreadSourceNotFound, and
// only then. Add performs no input or output.
func (t *Tally) Add(reason Unread, sourceID string, at time.Time) {
	t.mu.Lock()
	t.counts[unreadOf{at.Unix() / secondsInADay, sourceID, reason}]++
	t.mu.Unlock()
}

// Run writes what the tally holds every TallyEvery until its context is
// done. Then it writes once more, for at most LastTally: whoever stops a
// process cancels the context when nothing is counted any longer, and
// waits for Run.
func (t *Tally) Run(ctx context.Context) {
	ticker := time.NewTicker(TallyEvery)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			last, cancel := context.WithTimeout(context.WithoutCancel(ctx), LastTally)
			defer cancel()
			t.write(last)
			return
		case <-ticker.C:
			t.write(ctx)
		}
	}
}

// write writes the counts and forgets them. The ones that could not be
// written go back to where they were taken from, and are tried again with
// whatever is counted meanwhile: the counts are of days, sources and
// reasons, so what waits does not grow with the receptions. An outage is
// said once when it begins and once when it ends.
func (t *Tally) write(ctx context.Context) {
	t.mu.Lock()
	counts := make([]UnreadCount, 0, len(t.counts))
	for of, receptions := range t.counts {
		counts = append(counts, UnreadCount{
			Day: time.Unix(of.day*secondsInADay, 0).UTC(), SourceID: of.source, Reason: of.reason, Receptions: receptions,
		})
	}
	clear(t.counts)
	t.mu.Unlock()
	if len(counts) == 0 {
		return
	}

	bounded, cancel := context.WithTimeout(ctx, tallyTimeout)
	defer cancel()
	err := t.to.CountUnread(bounded, counts)
	if refusal, refused := postgres.Refused(err); refused {
		// The database refuses the counts for what they hold, and would
		// refuse them again: they are dropped, so that the ones that
		// follow do not wait behind them. Only the code is logged: the
		// text of the answer quotes what it refuses.
		t.logger.ErrorContext(ctx, "the counts of the receptions refused unread were refused, and are dropped",
			"sqlstate", refusal.Code, "constraint", refusal.Constraint)
		return
	}
	if err != nil {
		t.mu.Lock()
		for _, count := range counts {
			t.counts[unreadOf{count.Day.Unix() / secondsInADay, count.SourceID, count.Reason}] += count.Receptions
		}
		t.mu.Unlock()
	}
	switch {
	case err != nil && ctx.Err() != nil:
		// The process is stopping: the write was cut off, not refused.
	case err != nil && !t.failing:
		t.logger.WarnContext(ctx, "the counts of the receptions refused unread could not be written, and wait",
			"error", err.Error())
	case err == nil && t.failing:
		t.logger.InfoContext(ctx, "the counts of the receptions refused unread are written again")
	}
	t.failing = err != nil
}
