//go:build integration

package api

import (
	"bytes"
	"encoding/json"
	"errors"
	"net/http"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/majimtor/corinto/internal/auth"
	"github.com/majimtor/corinto/internal/link"
	"github.com/majimtor/corinto/internal/webhook"
)

const sourcesPath = "/v1/webhook-sources"

// createdSource is what the creation of a source answers with: the source
// and its secret.
type createdSource struct {
	shownSource
	Secret string `json:"secret"`
}

// newSource creates a source through the API and returns it with its
// secret.
func (s *stage) newSource(t *testing.T, credential, name string) createdSource {
	t.Helper()
	response, body := s.do(t, credential, http.MethodPost, sourcesPath, map[string]string{"name": name})
	if response.status != http.StatusCreated {
		t.Fatalf("POST %s = %d %s", sourcesPath, response.status, body)
	}
	return read[createdSource](t, body)
}

// storedSources returns how many sources the database holds.
func (s *stage) storedSources(t *testing.T) int {
	t.Helper()
	var stored int
	if err := s.pool.QueryRow(t.Context(), `SELECT count(*) FROM webhook_sources`).Scan(&stored); err != nil {
		t.Fatal(err)
	}
	return stored
}

// fields returns the names of the fields of a JSON object, sorted.
func fields(t *testing.T, object []byte) []string {
	t.Helper()
	names := make([]string, 0)
	for name := range read[map[string]json.RawMessage](t, object) {
		names = append(names, name)
	}
	slices.Sort(names)
	return names
}

// The secret of a source is in the response that creates it and nowhere
// else: no other operation returns it, and the log of the server does not
// have it. What that response gives is the secret a message of the source
// is verified with.
func TestCreateWebhookSourceReturnsItsSecretOnceAndNowhereElse(t *testing.T) {
	s := newStage(t)
	owner := s.workspace(t, link.WorkspaceDraft{})
	key := s.key(t, owner, auth.ScopeWebhooksRead, auth.ScopeWebhooksWrite)

	response, body := s.do(t, key, http.MethodPost, sourcesPath, `{"name":"Checkout of the shop"}`)
	if response.status != http.StatusCreated {
		t.Fatalf("POST %s = %d %s", sourcesPath, response.status, body)
	}
	created := read[createdSource](t, body)
	if created.Name != "Checkout of the shop" || created.State != webhook.SourceActive ||
		created.CreatedAt.IsZero() || !created.UpdatedAt.Equal(created.CreatedAt) {
		t.Errorf("the source that was created is %s", body)
	}
	// Times are given in UTC, whatever zone the database answers in.
	if created.CreatedAt.Location() != time.UTC || created.UpdatedAt.Location() != time.UTC {
		t.Errorf("the times are not in UTC: %s", body)
	}
	if want := []string{"created_at", "id", "name", "reception_path", "secret", "state", "updated_at"}; !slices.Equal(fields(t, body), want) {
		t.Errorf("the creation answers with the fields %v, want %v", fields(t, body), want)
	}
	path := sourcesPath + "/" + created.ID
	if got := response.header.Get("Location"); got != path {
		t.Errorf("Location = %q, want %q", got, path)
	}
	if got := response.header.Get("Cache-Control"); got != "no-store" {
		t.Errorf("Cache-Control = %q, want no-store: the response carries a secret", got)
	}

	// The prefix and 32 bytes in base64, and the secret that is stored.
	if !regexp.MustCompile(`^whsec_[A-Za-z0-9+/]{43}=$`).MatchString(created.Secret) {
		t.Error("the secret of the creation is not written as the secret of a source")
	}
	_, secrets, err := s.sources.Signing(t.Context(), created.ID)
	if err != nil || len(secrets) != 1 || secrets[0].Text() != created.Secret {
		t.Errorf("the secret of the creation is not the one the source is verified with: err = %v", err)
	}

	// Every other operation shows the source, and none its secret.
	other := s.newSource(t, key, "Billing")
	if other.Secret == created.Secret {
		t.Error("two sources were given the same secret")
	}
	shown := []string{"created_at", "id", "name", "reception_path", "state", "updated_at"}
	var answered [][]byte
	for _, call := range []struct{ method, path string }{
		{http.MethodGet, path},
		{http.MethodPost, path + "/disable"},
		{http.MethodPost, path + "/enable"},
	} {
		response, body := s.do(t, key, call.method, call.path, nil)
		if response.status != http.StatusOK || read[shownSource](t, body).ID != created.ID {
			t.Errorf("%s %s = %d %s", call.method, call.path, response.status, body)
		}
		if !slices.Equal(fields(t, body), shown) {
			t.Errorf("%s %s answers with the fields %v, want %v", call.method, call.path, fields(t, body), shown)
		}
		answered = append(answered, body)
	}
	_, listed := s.do(t, key, http.MethodGet, sourcesPath, nil)
	for _, item := range read[struct {
		Items []json.RawMessage `json:"items"`
	}](t, listed).Items {
		if !slices.Equal(fields(t, item), shown) {
			t.Errorf("a source of the list has the fields %v, want %v", fields(t, item), shown)
		}
	}
	answered = append(answered, listed, []byte(s.written.String()))
	for _, secret := range []string{created.Secret, other.Secret} {
		// With its prefix and without it.
		for _, text := range []string{secret, strings.TrimPrefix(secret, "whsec_")} {
			for _, place := range answered {
				if bytes.Contains(place, []byte(text)) {
					t.Fatal("a secret is in a response that does not create its source, or in the log")
				}
			}
		}
	}
	if len(s.written.lines(t, "request")) < 6 {
		t.Errorf("the log has %d lines of requests, and six were made: it was not the log that was read", len(s.written.lines(t, "request")))
	}
}

// Everything that is wrong with what was sent is told, each value with its
// place and its reason, and nothing of it is stored. A client does not
// choose the secret of a source.
func TestCreateWebhookSourceTellsEveryValueItRejects(t *testing.T) {
	s := newStage(t)
	key := s.key(t, s.workspace(t, link.WorkspaceDraft{}), auth.ScopeWebhooksWrite)
	// A character of three bytes, so that the bound is seen to count
	// characters.
	wide := string(rune(0x4e2d))
	body := func(field string, reason Reason) []rejection {
		return []rejection{{In: inBody, Field: field, Code: reason}}
	}
	cases := []struct {
		name string
		sent any
		want []rejection
	}{
		{"no name", `{}`, body("/name", ReasonRequired)},
		{"an empty name", `{"name":""}`, body("/name", ReasonTooShort)},
		{"a name of 101 characters", map[string]string{"name": strings.Repeat(wide, 101)}, body("/name", ReasonTooLong)},
		{"a name with a line break", map[string]string{"name": "Checkout\nof the shop"}, body("/name", ReasonCharacters)},
		{"a name with a tab", map[string]string{"name": "Checkout\tof the shop"}, body("/name", ReasonCharacters)},
		{"a name that is not text", `{"name":7}`, body("/name", ReasonInvalid)},
		{"a secret of its own", `{"name":"Checkout","secret":"chosen-by-the-client"}`, body("/secret", ReasonUnknown)},
		{"a state of its own", `{"name":"Checkout","state":"disabled"}`, body("/state", ReasonUnknown)},
		{"a body that is not an object", `[]`, body("", ReasonInvalid)},
		{"a body that is not JSON", `{"name":`, body("", ReasonInvalid)},
		{"text after the body", `{"name":"Checkout"} and more`, body("", ReasonInvalid)},
		{"a second body", `{"name":"Checkout"}{"name":"Billing"}`, body("", ReasonInvalid)},
		{"no body", nil, body("", ReasonRequired)},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			response, answer := s.do(t, key, http.MethodPost, sourcesPath, c.sent)
			if response.status != http.StatusBadRequest || code(t, answer) != CodeInvalidRequest {
				t.Fatalf("= %d %s, want 400 %s", response.status, answer, CodeInvalidRequest)
			}
			if got := rejected(t, answer); !slices.Equal(got, c.want) {
				t.Errorf("rejected %v, want %v", got, c.want)
			}
			if bytes.Contains(answer, []byte("whsec_")) {
				t.Errorf("a refused creation answers with a secret: %s", answer)
			}
		})
	}
	if stored := s.storedSources(t); stored != 0 {
		t.Errorf("the refused creations stored %d sources", stored)
	}

	// The longest name there is, which is 300 bytes.
	if created := s.newSource(t, key, strings.Repeat(wide, 100)); created.Name != strings.Repeat(wide, 100) {
		t.Errorf("a name of 100 characters was stored as %q", created.Name)
	}
}

// The operations that read a source ask for one scope and the ones that
// change it for the other, said here apart from the contract: the walk of
// the contract holds the server to what the contract asks, and this holds
// the contract to what it should ask.
func TestTheOperationsOnWebhookSourcesAskForTheirScope(t *testing.T) {
	s := newStage(t)
	owner := s.workspace(t, link.WorkspaceDraft{})
	onlyReads, onlyWrites := s.key(t, owner, auth.ScopeWebhooksRead), s.key(t, owner, auth.ScopeWebhooksWrite)
	other := s.key(t, owner, auth.ScopeLinksRead, auth.ScopeLinksWrite, auth.ScopeMetricsRead)
	path := sourcesPath + "/" + s.newSource(t, onlyWrites, "Checkout").ID
	const draft = `{"name":"Billing"}`

	cases := []struct {
		name   string
		key    string
		method string
		path   string
		sent   any
		want   int
	}{
		{"creating with webhooks:write", onlyWrites, http.MethodPost, sourcesPath, draft, http.StatusCreated},
		{"creating with webhooks:read", onlyReads, http.MethodPost, sourcesPath, draft, http.StatusForbidden},
		{"creating with the other scopes", other, http.MethodPost, sourcesPath, draft, http.StatusForbidden},
		{"creating without a key", "", http.MethodPost, sourcesPath, draft, http.StatusUnauthorized},
		{"listing with webhooks:read", onlyReads, http.MethodGet, sourcesPath, nil, http.StatusOK},
		{"listing with webhooks:write", onlyWrites, http.MethodGet, sourcesPath, nil, http.StatusForbidden},
		{"listing with the other scopes", other, http.MethodGet, sourcesPath, nil, http.StatusForbidden},
		{"reading with webhooks:read", onlyReads, http.MethodGet, path, nil, http.StatusOK},
		{"reading with webhooks:write", onlyWrites, http.MethodGet, path, nil, http.StatusForbidden},
		{"reading with the other scopes", other, http.MethodGet, path, nil, http.StatusForbidden},
		{"disabling with webhooks:read", onlyReads, http.MethodPost, path + "/disable", nil, http.StatusForbidden},
		{"disabling with the other scopes", other, http.MethodPost, path + "/disable", nil, http.StatusForbidden},
		{"disabling with webhooks:write", onlyWrites, http.MethodPost, path + "/disable", nil, http.StatusOK},
		{"enabling with webhooks:read", onlyReads, http.MethodPost, path + "/enable", nil, http.StatusForbidden},
		{"enabling with the other scopes", other, http.MethodPost, path + "/enable", nil, http.StatusForbidden},
		{"enabling with webhooks:write", onlyWrites, http.MethodPost, path + "/enable", nil, http.StatusOK},
		// The key comes before the content: a request without the scope
		// learns nothing about what the operation takes.
		{"an invalid body without the scope", onlyReads, http.MethodPost, sourcesPath, `{}`, http.StatusForbidden},
		{"deleting with webhooks:read", onlyReads, http.MethodDelete, path, nil, http.StatusForbidden},
		{"deleting with the other scopes", other, http.MethodDelete, path, nil, http.StatusForbidden},
		{"deleting without a key", "", http.MethodDelete, path, nil, http.StatusUnauthorized},
		{"deleting with webhooks:write", onlyWrites, http.MethodDelete, path, nil, http.StatusNoContent},
	}
	// In the order they are written: the source is deleted by the last.
	for _, c := range cases {
		if response, body := s.do(t, c.key, c.method, c.path, c.sent); response.status != c.want {
			t.Errorf("%s: %s %s = %d %s, want %d", c.name, c.method, c.path, response.status, body, c.want)
		}
	}
	// What was refused did nothing: the one source that is left is the one
	// the key that writes created.
	if stored := s.storedSources(t); stored != 1 {
		t.Errorf("%d sources stored, want the one created with webhooks:write", stored)
	}
}

// A workspace holds as many sources as its quota allows. A disabled one
// keeps its room, and a deleted one leaves it.
func TestCreateWebhookSourceStopsAtTheQuota(t *testing.T) {
	s := newStage(t)
	owner := s.workspace(t, link.WorkspaceDraft{MaxSources: 2})
	key := s.key(t, owner, auth.ScopeWebhooksWrite)
	first := s.newSource(t, key, "Checkout")
	s.newSource(t, key, "Billing")

	over := func(t *testing.T, when string) {
		t.Helper()
		response, body := s.do(t, key, http.MethodPost, sourcesPath, `{"name":"Support desk"}`)
		if response.status != http.StatusConflict || code(t, body) != CodeQuotaExceeded {
			t.Fatalf("a source over the quota %s = %d %s, want 409 %s", when, response.status, body, CodeQuotaExceeded)
		}
		if !strings.Contains(read[problem](t, body).Detail, "sources") || bytes.Contains(body, []byte("whsec_")) {
			t.Errorf("a source over the quota %s answers %s, want it to speak of sources and to carry no secret", when, body)
		}
	}
	over(t, "with two sources")
	if response, body := s.do(t, key, http.MethodPost, sourcesPath+"/"+first.ID+"/disable", nil); response.status != http.StatusOK {
		t.Fatalf("disable = %d %s", response.status, body)
	}
	over(t, "with one of the two disabled")
	if stored := s.storedSources(t); stored != 2 {
		t.Fatalf("%d sources stored, want 2", stored)
	}

	if response, body := s.do(t, key, http.MethodDelete, sourcesPath+"/"+first.ID, nil); response.status != http.StatusNoContent {
		t.Fatalf("delete = %d %s", response.status, body)
	}
	s.newSource(t, key, "Support desk")

	// The quota of one workspace is not the quota of another.
	elsewhere := s.key(t, s.workspace(t, link.WorkspaceDraft{Name: "Globex", MaxSources: 1}), auth.ScopeWebhooksWrite)
	s.newSource(t, elsewhere, "Checkout")
}

// The list is every source of the workspace and of no other, the oldest
// first, and a workspace without sources has an empty list.
func TestListWebhookSourcesReturnsTheSourcesOfTheWorkspaceTheOldestFirst(t *testing.T) {
	s := newStage(t)
	owner, stranger := s.workspace(t, link.WorkspaceDraft{}), s.workspace(t, link.WorkspaceDraft{Name: "Globex"})
	key := s.key(t, owner, auth.ScopeWebhooksRead, auth.ScopeWebhooksWrite)
	other := s.key(t, stranger, auth.ScopeWebhooksRead, auth.ScopeWebhooksWrite)

	response, body := s.do(t, key, http.MethodGet, sourcesPath, nil)
	if response.status != http.StatusOK || strings.TrimSpace(string(body)) != `{"items":[]}` {
		t.Fatalf("the list of a workspace without sources = %d %s, want 200 and an empty list", response.status, body)
	}

	type list struct {
		Items []shownSource `json:"items"`
	}
	var want []shownSource
	for _, name := range []string{"Checkout", "Billing", "Support desk", "Checkout"} {
		want = append(want, s.newSource(t, key, name).shownSource)
		// Between two of this workspace, one of another.
		s.newSource(t, other, name)
	}
	if _, body := s.do(t, key, http.MethodPost, sourcesPath+"/"+want[1].ID+"/disable", nil); true {
		want[1] = read[shownSource](t, body)
	}

	response, body = s.do(t, key, http.MethodGet, sourcesPath, nil)
	if got := read[list](t, body).Items; response.status != http.StatusOK || !slices.Equal(got, want) {
		t.Errorf("the list = %d\n%+v\nwant\n%+v", response.status, got, want)
	}
	if want[1].State != webhook.SourceDisabled {
		t.Errorf("the second source was not disabled: %+v", want[1])
	}
	_, body = s.do(t, other, http.MethodGet, sourcesPath, nil)
	for _, item := range read[list](t, body).Items {
		if slices.ContainsFunc(want, func(source shownSource) bool { return source.ID == item.ID }) {
			t.Errorf("the list of another workspace has the source %s of this one", item.ID)
		}
	}
	if got := len(read[list](t, body).Items); got != 4 {
		t.Errorf("the list of the other workspace has %d sources, want its 4", got)
	}
}

func TestDisableAndEnableSwitchAWebhookSourceAndCanBeRepeated(t *testing.T) {
	s := newStage(t)
	key := s.key(t, s.workspace(t, link.WorkspaceDraft{}), auth.ScopeWebhooksRead, auth.ScopeWebhooksWrite)
	created := s.newSource(t, key, "Checkout")
	path := sourcesPath + "/" + created.ID

	response, body := s.do(t, key, http.MethodPost, path+"/disable", nil)
	disabled := read[shownSource](t, body)
	if response.status != http.StatusOK || disabled.State != webhook.SourceDisabled || !disabled.UpdatedAt.After(created.UpdatedAt) {
		t.Fatalf("disable = %d %s", response.status, body)
	}
	if _, _, err := s.sources.Signing(t.Context(), created.ID); !errors.Is(err, webhook.ErrSourceDisabled) {
		t.Errorf("the secret of a disabled source: err = %v, want %v", err, webhook.ErrSourceDisabled)
	}
	response, body = s.do(t, key, http.MethodPost, path+"/disable", nil)
	if again := read[shownSource](t, body); response.status != http.StatusOK || again != disabled {
		t.Errorf("disable again = %d %s, want 200 and no change", response.status, body)
	}
	if _, body := s.do(t, key, http.MethodGet, path, nil); read[shownSource](t, body) != disabled {
		t.Errorf("the disabled source is read as %s", body)
	}

	response, body = s.do(t, key, http.MethodPost, path+"/enable", nil)
	enabled := read[shownSource](t, body)
	if response.status != http.StatusOK || enabled.State != webhook.SourceActive || !enabled.UpdatedAt.After(disabled.UpdatedAt) {
		t.Errorf("enable = %d %s", response.status, body)
	}
	response, body = s.do(t, key, http.MethodPost, path+"/enable", nil)
	if again := read[shownSource](t, body); response.status != http.StatusOK || again != enabled {
		t.Errorf("enable again = %d %s, want 200 and no change", response.status, body)
	}
	// The secret it had, and not another.
	if _, secrets, err := s.sources.Signing(t.Context(), created.ID); err != nil || len(secrets) != 1 || secrets[0].Text() != created.Secret {
		t.Errorf("a source that was enabled again is not verified with the secret it had: err = %v", err)
	}

	// Neither takes a body: whoever sends one expects something else.
	response, body = s.do(t, key, http.MethodPost, path+"/disable", `{"reason":"shop closed"}`)
	if response.status != http.StatusBadRequest || !slices.Equal(rejected(t, body), []rejection{{inBody, "", ReasonInvalid}}) {
		t.Errorf("disable with a body = %d %s, want 400", response.status, body)
	}
	if _, body := s.do(t, key, http.MethodGet, path, nil); read[shownSource](t, body) != enabled {
		t.Errorf("the refused request changed the source: %s", body)
	}
}

func TestDeleteWebhookSourceErasesItWithItsSecret(t *testing.T) {
	s := newStage(t)
	key := s.key(t, s.workspace(t, link.WorkspaceDraft{}), auth.ScopeWebhooksRead, auth.ScopeWebhooksWrite)
	kept, deleted := s.newSource(t, key, "Billing"), s.newSource(t, key, "Checkout")
	path := sourcesPath + "/" + deleted.ID

	response, body := s.do(t, key, http.MethodDelete, path, nil)
	if response.status != http.StatusNoContent || len(body) != 0 {
		t.Fatalf("delete = %d %s, want 204 and no body", response.status, body)
	}
	for _, call := range []struct{ method, path string }{
		{http.MethodGet, path},
		{http.MethodDelete, path},
		{http.MethodPost, path + "/disable"},
		{http.MethodPost, path + "/enable"},
	} {
		if response, body := s.do(t, key, call.method, call.path, nil); response.status != http.StatusNotFound || code(t, body) != CodeNotFound {
			t.Errorf("%s of a deleted source = %d %s, want 404 %s", call.method, response.status, body, CodeNotFound)
		}
	}
	if _, _, err := s.sources.Signing(t.Context(), deleted.ID); !errors.Is(err, webhook.ErrSourceNotFound) {
		t.Errorf("the secret of a deleted source: err = %v, want %v", err, webhook.ErrSourceNotFound)
	}

	// The other source of the workspace is as it was.
	_, body = s.do(t, key, http.MethodGet, sourcesPath, nil)
	if listed := read[struct {
		Items []shownSource `json:"items"`
	}](t, body).Items; len(listed) != 1 || listed[0] != kept.shownSource {
		t.Errorf("after the deletion the list is %s, want the other source alone", body)
	}
	if stored := s.storedSources(t); stored != 1 {
		t.Errorf("%d sources stored, want the one that was not deleted", stored)
	}
}

// Every operation that names a source answers 404 to a key of another
// workspace, exactly as it does for a source nobody has and for a name that
// is no identifier, and leaves the source as it was. The operations are
// read from the contract, so that one added later is walked too.
func TestEveryOperationOnAWebhookSourceIsClosedToAnotherWorkspace(t *testing.T) {
	s := newStage(t)
	owner, stranger := s.workspace(t, link.WorkspaceDraft{}), s.workspace(t, link.WorkspaceDraft{Name: "Globex"})
	intruder := s.key(t, stranger, auth.Scopes()...)
	target, _, err := s.sources.Create(t.Context(), owner, "Checkout")
	if err != nil {
		t.Fatal(err)
	}

	walked := 0
	for _, operation := range operationsOfTheContract(t) {
		if !strings.HasPrefix(operation.path, sourcesPath+"/{id}") {
			continue
		}
		walked++
		t.Run(operation.id, func(t *testing.T) {
			ask := func(id string) (received, []byte) {
				return s.do(t, intruder, operation.method, strings.ReplaceAll(operation.path, "{id}", id)+operation.query, operation.sent, operation.header...)
			}
			foreign, body := ask(target.ID)
			if foreign.status != http.StatusNotFound || code(t, body) != CodeNotFound {
				t.Fatalf("%s on a source of another workspace = %d %s, want 404 %s", operation.id, foreign.status, body, CodeNotFound)
			}
			for what, id := range map[string]string{
				"one nobody has":               "00000000-0000-7000-8000-000000000000",
				"a name that is no identifier": "checkout",
			} {
				if missing, nobody := ask(id); missing.status != http.StatusNotFound || !bytes.Equal(body, nobody) {
					t.Errorf("a source of another workspace answers %s and %s %s", body, what, nobody)
				}
			}
		})
	}
	if walked < 4 {
		t.Errorf("only %d operations on a source were walked: the contract has at least four", walked)
	}
	after, err := s.sources.Get(t.Context(), owner, target.ID)
	if err != nil || after != target {
		t.Errorf("after the walk the source is %+v, %v; want it as it was", after, err)
	}
	// The sources of the intruder are its own: it sees none of the owner.
	if _, body := s.do(t, intruder, http.MethodGet, sourcesPath, nil); strings.TrimSpace(string(body)) != `{"items":[]}` {
		t.Errorf("the list of the other workspace = %s, want an empty list", body)
	}
}
