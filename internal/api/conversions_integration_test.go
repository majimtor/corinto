//go:build integration

package api

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"testing"
	"time"
	"uuid"

	"github.com/majimtor/corinto/internal/auth"
	"github.com/majimtor/corinto/internal/link"
	"github.com/majimtor/corinto/internal/webhook"
)

// reportedOf is what the conversions of a link are answered with.
type reportedOf struct {
	LinkID      string    `json:"link_id"`
	From        time.Time `json:"from"`
	To          time.Time `json:"to"`
	Synthetic   bool      `json:"synthetic"`
	Conversions int64     `json:"reported_conversions"`
	Items       []struct {
		Kind        string `json:"kind"`
		Conversions int64  `json:"reported_conversions"`
	} `json:"items"`
	Other int64 `json:"other"`
}

// kinds writes the kinds of an answer as "kind=conversions", in its order.
func (r reportedOf) kinds() []string {
	written := make([]string, len(r.Items))
	for i, item := range r.Items {
		written[i] = fmt.Sprintf("%s=%d", item.Kind, item.Conversions)
	}
	return written
}

// conversionsOf asks for the conversions of a link over whole days.
func (s *stage) conversionsOf(t *testing.T, credential, id string, from, to time.Time, more ...string) (received, []byte) {
	t.Helper()
	query := url.Values{"from": {from.Format(time.RFC3339)}, "to": {to.Format(time.RFC3339)}}
	for i := 0; i+1 < len(more); i += 2 {
		query.Set(more[i], more[i+1])
	}
	return s.do(t, credential, http.MethodGet, "/v1/links/"+id+"/metrics/conversions?"+query.Encode(), nil)
}

// What a source reports for a link is what the API says of the link: the
// whole way, from a signed message to the answer. The conversions are of
// the day they occurred on and of their kind, of one link and of one
// workspace, and an answer names as many kinds as it is asked for.
func TestTheConversionsOfALinkAreWhatItsSourcesReported(t *testing.T) {
	o := newOutpost(t)
	now := o.moved.read()
	day := func(n int) time.Time {
		return time.Date(now.Year(), now.Month(), now.Day()+n, 0, 0, 0, 0, time.UTC)
	}
	key := o.key(t, o.owner, auth.ScopeMetricsRead, auth.ScopeLinksWrite)
	sibling := o.linkOf(t, o.owner)

	sent := 0
	report := func(linkID, kind string, occurredAt time.Time, count int) {
		t.Helper()
		sent++
		if response, body := o.report(t, fmt.Sprintf("msg_%d", sent), event(linkID, kind, occurredAt, count)); response.status != http.StatusAccepted {
			t.Fatalf("a message that reports %d of %s = %d %s, want 202", count, kind, response.status, body)
		}
	}
	// Today: three messages of one kind and one of another.
	report(o.link, "signup", now, 1)
	report(o.link, "signup", now.Add(-time.Hour), 2)
	report(o.link, "signup", day(0), 4)
	report(o.link, "purchase", now, 5)
	// Yesterday, to its last second, and three days ago.
	report(o.link, "signup", day(0).Add(-time.Second), 10)
	report(o.link, "trial", day(-3).Add(12*time.Hour), 2)
	// Two days ago, more kinds than a link keeps for a day: the nth with n
	// conversions.
	const kinds = webhook.MaxKindsPerLinkAndDay + 2
	for n := 1; n <= kinds; n++ {
		report(o.link, fmt.Sprintf("kind_%02d", n), day(-2), n)
	}
	// Not of this link: another link of the workspace, and a link nobody
	// has.
	report(sibling, "signup", now, 1000)
	report(uuid.NewV7().String(), "signup", now, 50)

	cases := []struct {
		name     string
		from, to time.Time
		limit    string
		total    int64
		kinds    []string
		other    int64
	}{
		{"today and yesterday", day(-1), day(1), "", 22, []string{"signup=17", "purchase=5"}, 0},
		{"today", day(0), day(1), "", 12, []string{"signup=7", "purchase=5"}, 0},
		{"yesterday", day(-1), day(0), "", 10, []string{"signup=10"}, 0},
		{"one kind of today and yesterday", day(-1), day(1), "1", 22, []string{"signup=17"}, 5},
		{"three days ago", day(-3), day(-2), "", 2, []string{"trial=2"}, 0},
		{"a day with nothing", day(-9), day(-8), "", 0, []string{}, 0},
		{"a day with more kinds than a link keeps", day(-2), day(-1), "100", kinds * (kinds + 1) / 2,
			func() []string {
				var kept []string
				for n := webhook.MaxKindsPerLinkAndDay; n >= 1; n-- {
					kept = append(kept, fmt.Sprintf("kind_%02d=%d", n, n))
				}
				return kept
			}(), 2*kinds - 1},
		{"the same day, with the kinds an answer names unless asked", day(-2), day(-1), "", kinds * (kinds + 1) / 2,
			func() []string {
				var kept []string
				for n := webhook.MaxKindsPerLinkAndDay; n > webhook.MaxKindsPerLinkAndDay-webhook.DefaultKinds; n-- {
					kept = append(kept, fmt.Sprintf("kind_%02d=%d", n, n))
				}
				return kept
			}(), 2*kinds - 1},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			var more []string
			if c.limit != "" {
				more = []string{"limit", c.limit}
			}
			response, body := o.conversionsOf(t, key, o.link, c.from, c.to, more...)
			if response.status != http.StatusOK {
				t.Fatalf("the conversions of the link = %d %s, want 200", response.status, body)
			}
			got := read[reportedOf](t, body)
			if got.Conversions != c.total || got.Other != c.other || !slices.Equal(got.kinds(), c.kinds) || got.Items == nil {
				t.Errorf("%d conversions, %v and %d more; want %d, %v and %d", got.Conversions, got.kinds(), got.Other, c.total, c.kinds, c.other)
			}
			if got.LinkID != o.link || !got.From.Equal(c.from) || !got.To.Equal(c.to) || got.Synthetic ||
				got.From.Location() != time.UTC || got.To.Location() != time.UTC {
				t.Errorf("the answer is of the link %s from %s to %s, synthetic %t", got.LinkID, got.From, got.To, got.Synthetic)
			}
			// It says nothing of how far the events are processed, or of
			// the rules that classified them: those are of the requests.
			if want := []string{"from", "items", "link_id", "other", "reported_conversions", "synthetic", "to"}; !slices.Equal(fields(t, body), want) {
				t.Errorf("the answer has the fields %v, want %v", fields(t, body), want)
			}
		})
	}

	// The other link has its own, and the conversions of a link nobody has
	// are of no link.
	if _, body := o.conversionsOf(t, key, sibling, day(-9), day(1)); read[reportedOf](t, body).Conversions != 1000 {
		t.Errorf("the other link has %s, want its 1,000 conversions", body)
	}
	// A key of another workspace does not read them, and neither does
	// anybody once the link is deleted.
	stranger := o.key(t, o.workspace(t, link.WorkspaceDraft{Name: "Another"}), auth.ScopeMetricsRead)
	if response, body := o.conversionsOf(t, stranger, o.link, day(-1), day(1)); response.status != http.StatusNotFound || code(t, body) != CodeNotFound {
		t.Errorf("the conversions of a link of another workspace = %d %s, want 404 not_found", response.status, body)
	}
	if response, body := o.do(t, key, http.MethodDelete, "/v1/links/"+sibling, nil); response.status != http.StatusNoContent {
		t.Fatalf("DELETE of the other link = %d %s", response.status, body)
	}
	if response, body := o.conversionsOf(t, key, sibling, day(-9), day(1)); response.status != http.StatusNotFound || code(t, body) != CodeNotFound {
		t.Errorf("the conversions of a deleted link = %d %s, want 404 not_found", response.status, body)
	}
}

// A series by the day says how many conversions were reported for each
// day, zero where there were none. A series by the hour says nothing of
// them, in any of its points: a conversion is counted for its day.
func TestASeriesByTheDayHasTheConversionsOfEachDay(t *testing.T) {
	o := newOutpost(t)
	now := o.moved.read()
	day := func(n int) time.Time {
		return time.Date(now.Year(), now.Month(), now.Day()+n, 0, 0, 0, 0, time.UTC)
	}
	key := o.key(t, o.owner, auth.ScopeMetricsRead)
	for i, sent := range []struct {
		kind  string
		at    time.Time
		count int
	}{
		{"signup", now, 3}, {"purchase", now, 4}, {"signup", day(-2).Add(time.Hour), 9},
	} {
		if response, body := o.report(t, fmt.Sprintf("msg_%d", i), event(o.link, sent.kind, sent.at, sent.count)); response.status != http.StatusAccepted {
			t.Fatalf("a message = %d %s, want 202", response.status, body)
		}
	}

	points := func(granularity string, from, to time.Time) []map[string]json.RawMessage {
		t.Helper()
		_, body := o.metrics(t, key, o.link, "series", from, to, "granularity", granularity)
		return read[struct {
			Points []map[string]json.RawMessage `json:"points"`
		}](t, body).Points
	}
	byDay := points("day", day(-3), day(1))
	want := []string{"0", "9", "0", "7"}
	if len(byDay) != len(want) {
		t.Fatalf("the series by the day has %d points, want %d", len(byDay), len(want))
	}
	for i, point := range byDay {
		if got, has := point["reported_conversions"]; !has || string(got) != want[i] {
			t.Errorf("the point of the day %s has the conversions %s (there: %t), want %s", point["start"], got, has, want[i])
		}
	}
	byHour := points("hour", day(0), day(1))
	if len(byHour) != 24 {
		t.Fatalf("the series by the hour has %d points, want 24", len(byHour))
	}
	for _, point := range byHour {
		if got, has := point["reported_conversions"]; has {
			t.Errorf("the point of the hour %s says %s of the conversions, want nothing said", point["start"], got)
		}
	}
}
