package rollup

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"os"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/majimtor/corinto/internal/webhook"
)

// The periods of PLAN.md section 5, written here a second time on purpose:
// what is deleted and when is a promise, not a setting. A receipt is kept
// as long as the days the receptions of a source are counted for, so that
// every day of an answer has all its receipts.
func TestThePeriodsAreTheOnesThePlanStates(t *testing.T) {
	if RawEventsFor != 30*24*time.Hour || AggregatesForMonths != 13 {
		t.Errorf("raw events are kept %s and aggregates %d months", RawEventsFor, AggregatesForMonths)
	}
	if webhook.ReceiptsFor != 30*24*time.Hour || webhook.MaxReceptionDays != int(webhook.ReceiptsFor/(24*time.Hour)) {
		t.Errorf("receipts are kept %s, and the receptions of a source are counted for %d days", webhook.ReceiptsFor, webhook.MaxReceptionDays)
	}
	plan, err := os.ReadFile("../../PLAN.md")
	if err != nil {
		t.Fatal(err)
	}
	text := strings.Join(strings.Fields(string(plan)), " ")
	for _, said := range []string{
		"Raw events are kept 30 days and aggregates 13 months",
		"A receipt of a webhook source is due 30 days after its message arrived",
		"the conversions and the counts of the receptions are kept as long as the aggregates",
		"The same job erases the figures of the links that were deleted since it last ran",
	} {
		if !strings.Contains(text, said) {
			t.Errorf("PLAN.md does not say %q", said)
		}
	}
}

// A process asks for the run of the day when it starts and every hour. A
// run that failed is in the log, and is asked for again like any other.
func TestTheRetentionRunIsAskedForAtTheStartAndEveryHour(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		away := errors.New("the database is away")
		// What each asking finds: a run done, nothing to do, a failure.
		finds := []error{nil, nil, away, nil}
		var asked []time.Duration
		began := time.Now()
		log := &bytes.Buffer{}
		ctx, cancel := context.WithCancel(t.Context())
		done := make(chan struct{})
		go func() {
			defer close(done)
			sweep(ctx, func(context.Context) (bool, error) {
				asked = append(asked, time.Since(began))
				if len(asked) > len(finds) {
					return false, nil
				}
				return true, finds[len(asked)-1]
			}, slog.New(slog.NewJSONHandler(log, nil)))
		}()
		time.Sleep(4*retentionCheckEvery + retentionCheckEvery/2)
		synctest.Wait()
		cancel()
		<-done

		want := []time.Duration{0, time.Hour, 2 * time.Hour, 3 * time.Hour, 4 * time.Hour}
		if !slices.Equal(asked, want) {
			t.Errorf("the run was asked for at %v, want %v", asked, want)
		}
		if failures := strings.Count(log.String(), "the retention run failed and will be tried again"); failures != 1 || !strings.Contains(log.String(), away.Error()) {
			t.Errorf("the log has %d failures, want the one with its cause: %s", failures, log.String())
		}
	})
}

// A run cut off by the stop of the process is not a failure, and the job
// stops with its context.
func TestTheRetentionJobStopsWithItsContext(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		log := &bytes.Buffer{}
		ctx, cancel := context.WithCancel(t.Context())
		asked := 0
		done := make(chan struct{})
		go func() {
			defer close(done)
			sweep(ctx, func(ctx context.Context) (bool, error) {
				asked++
				// A run that lasts until the process is told to stop.
				<-ctx.Done()
				return true, ctx.Err()
			}, slog.New(slog.NewJSONHandler(log, nil)))
		}()
		time.Sleep(time.Minute)
		cancel()
		<-done
		if asked != 1 || log.Len() != 0 {
			t.Errorf("the run was asked for %d times and the log says %q; want once, and nothing", asked, log.String())
		}
	})
}
