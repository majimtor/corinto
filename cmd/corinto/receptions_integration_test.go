//go:build integration

package main

import (
	"bytes"
	"crypto/rand"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/majimtor/corinto/contract/contracttest"
	"github.com/majimtor/corinto/internal/postgres/postgrestest"
	"github.com/majimtor/corinto/internal/webhook"
)

// reporter is a system that reports conversions to the api process of a
// test: it holds the secret of a source and signs each message as it sends
// it.
type reporter struct {
	// endpoint is the address of the source.
	endpoint string
	secret   webhook.Secret
	linkID   string
}

// report sends a message under an identifier, signed now, and returns the
// status and the code of the answer. The client checks the answer against
// the contract.
func (r reporter) report(t *testing.T, id, kind string, count int) (int, string) {
	t.Helper()
	sent := time.Now()
	body := fmt.Appendf(nil,
		`{"type":"conversion.reported.v1","timestamp":%q,"data":{"link_id":%q,"kind":%q,"occurred_at":%q,"count":%d}}`,
		sent.UTC().Format(time.RFC3339), r.linkID, kind, sent.UTC().Format(time.RFC3339), count)
	headers := http.Header{}
	headers.Set(webhook.HeaderID, id)
	headers.Set(webhook.HeaderTimestamp, strconv.FormatInt(sent.Unix(), 10))
	headers.Set(webhook.HeaderSignature, webhook.Sign(r.secret, id, sent, body))
	return posted(t, r.endpoint, headers, body)
}

// posted posts a body and returns the status and the code of the answer.
func posted(t *testing.T, url string, headers http.Header, body []byte) (int, string) {
	t.Helper()
	request, err := http.NewRequestWithContext(t.Context(), http.MethodPost, url, bytes.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	request.Header = headers
	response, err := contracttest.Client(t).Do(request)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = response.Body.Close() }()
	answered, err := io.ReadAll(response.Body)
	if err != nil {
		t.Fatal(err)
	}
	var said struct {
		Code string `json:"code"`
	}
	if len(answered) > 0 {
		if err := json.Unmarshal(answered, &said); err != nil {
			t.Fatalf("the answer is not JSON: %q", answered)
		}
	}
	return response.StatusCode, said.Code
}

// number returns the one number a query gives.
func number(t *testing.T, pool *pgxpool.Pool, query string, arguments ...any) int64 {
	t.Helper()
	var n int64
	if err := pool.QueryRow(t.Context(), query, arguments...).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

// The database is down: a reception is answered 503 and nothing of it is
// kept. Its sender sends the message again, as often as it takes, and it
// counts once. What is refused without the database is still refused, and
// its count waits in the memory of the process for the database to return.
func TestAReceptionWithoutTheDatabaseCountsOnceWhenSentAgain(t *testing.T) {
	databaseURL := postgrestest.NewDatabase(t)
	g := newGround(t, databaseURL)
	between, through := newRelay(t, databaseURL)
	env := environmentFor(through)

	// A source of the workspace, sealed under the key of the environment
	// of the process.
	key, err := webhook.ParseKey(env("CORINTO_SECRETS_KEY"))
	if err != nil {
		t.Fatal(err)
	}
	sealer, err := webhook.NewSealer(key)
	if err != nil {
		t.Fatal(err)
	}
	source, secret, err := webhook.NewSources(g.pool, sealer, rand.Reader).Create(t.Context(), g.workspaceID, "Checkout")
	if err != nil {
		t.Fatal(err)
	}

	log, stop := start(t, env, "api")
	api := "http://" + announced(t, log, "api listening")
	sender := reporter{endpoint: api + "/v1/receptions/" + source.ID, secret: secret, linkID: g.linkID}
	conversions := func() int64 {
		return number(t, g.pool, `SELECT coalesce(sum(conversions), 0) FROM conversion_daily WHERE link_id = $1::uuid`, g.linkID)
	}
	receipts := func() int64 { return number(t, g.pool, `SELECT count(*) FROM webhook_receipts`) }
	unread := func() int64 {
		return number(t, g.pool, `SELECT coalesce(sum(receptions), 0) FROM webhook_reception_counts WHERE reason = 'source_not_found'`)
	}

	// With the database there, a conversion is counted.
	if status, code := sender.report(t, "msg_before", "signup", 1); status != http.StatusAccepted {
		t.Fatalf("with the database there a message = %d %s, want 202", status, code)
	}

	between.cut()
	// The message is refused as often as it is sent, and the sender is
	// told why it may send it again.
	for attempt := range 3 {
		if status, code := sender.report(t, "msg_during", "purchase", 5); status != http.StatusServiceUnavailable || code != "unavailable" {
			t.Fatalf("without the database, attempt %d = %d %s, want 503 unavailable", attempt+1, status, code)
		}
	}
	// A path that names no source needs no database to be refused. Its
	// count waits.
	if status, code := posted(t, api+"/v1/receptions/checkout", http.Header{}, nil); status != http.StatusNotFound || code != "not_found" {
		t.Errorf("without the database, a path that names no source = %d %s, want 404 not_found", status, code)
	}
	logged(t, log, "the counts of the receptions refused unread could not be written, and wait")
	if got := receipts(); got != 1 || conversions() != 1 {
		t.Errorf("without the database there are %d receipts and %d conversions, want the one of before", got, conversions())
	}

	between.restore(t)
	// The message arrives at last, and then once more: the answer to the
	// first did not have to reach its sender.
	settled := false
	for deadline := time.Now().Add(15 * time.Second); time.Now().Before(deadline); time.Sleep(100 * time.Millisecond) {
		if status, _ := sender.report(t, "msg_during", "purchase", 5); status == http.StatusAccepted {
			settled = true
			break
		}
	}
	if !settled {
		t.Fatalf("with the database back the message is not accepted: %s", log.String())
	}
	if status, code := sender.report(t, "msg_during", "purchase", 5); status != http.StatusOK {
		t.Errorf("the message sent once more = %d %s, want 200", status, code)
	}
	if got := conversions(); got != 6 {
		t.Errorf("%d conversions are counted, want 6: one of before, and the five of the message, once", got)
	}
	if got := number(t, g.pool, `SELECT count(*) FROM webhook_receipts WHERE outcome = 'accepted'`); got != 2 {
		t.Errorf("%d receptions are accepted, want 2", got)
	}
	// The count that waited is written, and the outage is said once when it
	// begins and once when it ends.
	logged(t, log, "the counts of the receptions refused unread are written again")
	if got := unread(); got != 1 {
		t.Errorf("%d receptions to no source are counted, want the one of the outage", got)
	}
	for _, message := range []string{
		"the counts of the receptions refused unread could not be written, and wait",
		"the counts of the receptions refused unread are written again",
	} {
		if said := strings.Count(log.String(), message); said != 1 {
			t.Errorf("%q is logged %d times, want once", message, said)
		}
	}

	// A process that stops writes what it counted first: the count of the
	// last request is there when the process has ended.
	if status, _ := posted(t, api+"/v1/receptions/checkout", http.Header{}, nil); status != http.StatusNotFound {
		t.Errorf("a path that names no source = %d, want 404", status)
	}
	stop()
	if got := unread(); got != 2 {
		t.Errorf("after the process stopped %d receptions to no source are counted, want 2", got)
	}
	// Nothing of a message is in the log, and no secret.
	if said := log.String(); strings.Contains(said, "msg_") || strings.Contains(said, "purchase") ||
		strings.Contains(said, strings.TrimPrefix(secret.Text(), "whsec_")) {
		t.Errorf("the log of the api carries something of a message: %s", said)
	}
}
