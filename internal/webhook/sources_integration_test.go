//go:build integration

package webhook_test

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"regexp"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/majimtor/corinto/internal/link"
	"github.com/majimtor/corinto/internal/postgres"
	"github.com/majimtor/corinto/internal/postgres/postgrestest"
	"github.com/majimtor/corinto/internal/webhook"
)

func TestMain(m *testing.M) { postgrestest.Main(m) }

// database returns a pool on a migrated database of its own.
func database(t *testing.T) *pgxpool.Pool {
	t.Helper()
	pool, err := pgxpool.New(t.Context(), postgrestest.NewDatabase(t))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	if _, err := postgres.Migrate(t.Context(), pool); err != nil {
		t.Fatal(err)
	}
	return pool
}

// workspace inserts a workspace with room for a number of sources and
// returns its identifier.
func workspace(t *testing.T, pool *pgxpool.Pool, maxSources int) string {
	t.Helper()
	var id string
	err := pool.QueryRow(t.Context(),
		`INSERT INTO workspaces (name, max_links, max_keys, max_sources) VALUES ('Acme', 1000, 10, $1) RETURNING id`, maxSources).Scan(&id)
	if err != nil {
		t.Fatal(err)
	}
	return id
}

// sealer returns a sealer under a key drawn when the test runs.
func sealer(t *testing.T) *webhook.Sealer {
	t.Helper()
	key := make([]byte, webhook.KeyBytes)
	if _, err := rand.Read(key); err != nil {
		t.Fatal(err)
	}
	sealer, err := webhook.NewSealer(key)
	if err != nil {
		t.Fatal(err)
	}
	return sealer
}

// create stores a source that must be stored.
func create(t *testing.T, sources *webhook.Sources, workspaceID, name string) (webhook.Source, webhook.Secret) {
	t.Helper()
	source, secret, err := sources.Create(t.Context(), workspaceID, name)
	if err != nil {
		t.Fatal(err)
	}
	return source, secret
}

// stored returns how many sources a workspace has a row of.
func stored(t *testing.T, pool *pgxpool.Pool, workspaceID string) int {
	t.Helper()
	var rows int
	if err := pool.QueryRow(context.WithoutCancel(t.Context()),
		`SELECT count(*) FROM webhook_sources WHERE workspace_id = $1::uuid`, workspaceID).Scan(&rows); err != nil {
		t.Fatal(err)
	}
	return rows
}

// The round trip of a secret: what is shown when the source is created is
// what the messages of the source are verified with, after it was sealed,
// stored and opened.
func TestASourceIsCreatedActiveWithTheSecretThatVerifiesItsMessages(t *testing.T) {
	pool := database(t)
	sources := webhook.NewSources(pool, sealer(t), rand.Reader)
	owner := workspace(t, pool, 5)

	source, shown := create(t, sources, owner, "Checkout")
	if source.ID == "" || source.WorkspaceID != owner || source.Name != "Checkout" || source.State != webhook.SourceActive ||
		source.CreatedAt.IsZero() || !source.UpdatedAt.Equal(source.CreatedAt) {
		t.Errorf("the source created is %+v", source)
	}
	if !regexp.MustCompile(`^whsec_[A-Za-z0-9+/]{43}=$`).MatchString(shown.Text()) {
		t.Errorf("the secret shown does not have the stated form (%d characters)", len(shown.Text()))
	}

	found, secrets, err := sources.Signing(t.Context(), source.ID)
	if err != nil {
		t.Fatal(err)
	}
	if found != source {
		t.Errorf("the source that signs is %+v, want %+v", found, source)
	}
	if len(secrets) != 1 || secrets[0].Text() != shown.Text() {
		t.Fatalf("the source signs with %d secrets, want the one that was shown", len(secrets))
	}
	// The sender holds the text it was shown and signs with the official
	// library; the receiver holds what the store gave it.
	signature, err := arbiter(t, shown).Sign(messageID, messageSent, messageBody)
	if err != nil {
		t.Fatal(err)
	}
	if err := verify(headersOf(messageID, timestampOf(messageSent), signature), messageBody, messageSent, secrets...); err != nil {
		t.Errorf("a message signed with the secret shown is refused with the secret stored: %v", err)
	}

	// Another source has another secret.
	_, other := create(t, sources, owner, "Billing")
	if other.Text() == shown.Text() {
		t.Error("two sources were given one secret")
	}
}

func TestTheSecretOfASourceIsStoredSealed(t *testing.T) {
	pool := database(t)
	sources := webhook.NewSources(pool, sealer(t), rand.Reader)
	source, shown := create(t, sources, workspace(t, pool, 5), "Checkout")
	raw := bytesOf(t, shown)

	var (
		sealed []byte
		row    string
	)
	if err := pool.QueryRow(t.Context(),
		`SELECT sealed_secret, webhook_sources::text FROM webhook_sources WHERE id = $1`, source.ID).Scan(&sealed, &row); err != nil {
		t.Fatal(err)
	}
	if len(sealed) != 61 || sealed[0] != 1 {
		t.Errorf("what is stored is %d bytes that begin with %d, want 61 and 1", len(sealed), sealed[0])
	}
	if bytes.Contains(sealed, raw[:16]) || bytes.Contains(sealed, raw[16:]) {
		t.Error("what is stored holds bytes of the secret as they are")
	}
	// The row as the database writes it, where bytes are in hexadecimal.
	for form, text := range map[string]string{
		"as it was shown": shown.Text(),
		"in base64":       base64.StdEncoding.EncodeToString(raw),
		"in hexadecimal":  hex.EncodeToString(raw),
	} {
		if strings.Contains(row, text) {
			t.Errorf("the row of the source holds its secret %s", form)
		}
	}
}

func TestASealedSecretOpensOnlyInItsRowAndUnderItsKey(t *testing.T) {
	pool := database(t)
	sources := webhook.NewSources(pool, sealer(t), rand.Reader)
	owner := workspace(t, pool, 5)
	mine, _ := create(t, sources, owner, "Checkout")
	theirs, _ := create(t, sources, owner, "Billing")

	// Under the key of another installation, which is what a process
	// started with the wrong key has.
	elsewhere := webhook.NewSources(pool, sealer(t), rand.Reader)
	if _, secrets, err := elsewhere.Signing(t.Context(), mine.ID); !errors.Is(err, webhook.ErrSealed) || secrets != nil {
		t.Errorf("under another key: err = %v with %d secrets, want ErrSealed and none", err, len(secrets))
	}

	// Whoever can write to the table and holds the secret of one source
	// copies it over the secret of another, to sign as that one.
	if _, err := pool.Exec(t.Context(),
		`UPDATE webhook_sources SET sealed_secret = (SELECT sealed_secret FROM webhook_sources WHERE id = $1) WHERE id = $2`,
		mine.ID, theirs.ID); err != nil {
		t.Fatal(err)
	}
	if _, secrets, err := sources.Signing(t.Context(), theirs.ID); !errors.Is(err, webhook.ErrSealed) || secrets != nil {
		t.Errorf("with the sealed secret of another source: err = %v with %d secrets, want ErrSealed and none", err, len(secrets))
	}
	if _, _, err := sources.Signing(t.Context(), mine.ID); err != nil {
		t.Errorf("the source whose secret was copied: %v", err)
	}
}

func TestCreateRefusesWhatCannotBeASource(t *testing.T) {
	pool := database(t)
	sources := webhook.NewSources(pool, sealer(t), rand.Reader)
	owner := workspace(t, pool, 5)
	var blocked string
	if err := pool.QueryRow(t.Context(),
		`INSERT INTO workspaces (name, max_links, max_keys, max_sources, state) VALUES ('Acme', 1000, 10, 5, 'blocked') RETURNING id`,
	).Scan(&blocked); err != nil {
		t.Fatal(err)
	}

	// A character of three bytes, so that the limit is seen to count
	// characters.
	wide := string(rune(0x4e2d))
	cases := []struct {
		name      string
		workspace string
		source    string
		want      error
	}{
		{"no name", owner, "", webhook.ErrSourceName},
		{"a name of 101 characters", owner, strings.Repeat(wide, 101), webhook.ErrSourceName},
		{"a name with a line break", owner, "Checkout\nof the shop", webhook.ErrSourceName},
		{"a name with a tab", owner, "Checkout\tof the shop", webhook.ErrSourceName},
		{"a name that is not text", owner, string([]byte{'a', 0xff}), webhook.ErrSourceName},
		{"a blocked workspace", blocked, "Checkout", link.ErrWorkspaceBlocked},
		{"a workspace that does not exist", "00000000-0000-7000-8000-000000000000", "Checkout", link.ErrWorkspaceNotFound},
		{"a workspace that is not an identifier", "acme", "Checkout", link.ErrWorkspaceNotFound},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			source, secret, err := sources.Create(t.Context(), c.workspace, c.source)
			if !errors.Is(err, c.want) || source.ID != "" || secret != (webhook.Secret{}) {
				t.Errorf("err = %v with the source %q, want %v, no source and no secret", err, source.ID, c.want)
			}
		})
	}
	t.Run("a random source that fails", func(t *testing.T) {
		broken := webhook.NewSources(pool, sealer(t), failing{})
		source, secret, err := broken.Create(t.Context(), owner, "Checkout")
		if !errors.Is(err, webhook.ErrRandomSource) || source.ID != "" || secret != (webhook.Secret{}) {
			t.Errorf("err = %v, want %v, no source and no secret", err, webhook.ErrRandomSource)
		}
	})

	var rows int
	if err := pool.QueryRow(t.Context(), `SELECT count(*) FROM webhook_sources`).Scan(&rows); err != nil {
		t.Fatal(err)
	}
	if rows != 0 {
		t.Errorf("the refused creations stored %d sources", rows)
	}

	t.Run("a name of 100 characters is a name", func(t *testing.T) {
		if _, _, err := sources.Create(t.Context(), owner, strings.Repeat(wide, 100)); err != nil {
			t.Errorf("err = %v, want none", err)
		}
	})
	t.Run("a name of one character is a name", func(t *testing.T) {
		if _, _, err := sources.Create(t.Context(), owner, "a"); err != nil {
			t.Errorf("err = %v, want none", err)
		}
	})
}

func TestTheQuotaOfSourcesHoldsUnderConcurrency(t *testing.T) {
	pool := database(t)
	sources := webhook.NewSources(pool, sealer(t), rand.Reader)
	owner := workspace(t, pool, 3)

	var (
		wait      sync.WaitGroup
		mu        sync.Mutex
		created   []string
		overQuota int
	)
	for range 20 {
		wait.Go(func() {
			source, _, err := sources.Create(t.Context(), owner, "Checkout")
			mu.Lock()
			defer mu.Unlock()
			switch {
			case err == nil:
				created = append(created, source.ID)
			case errors.Is(err, webhook.ErrSourceQuota):
				overQuota++
			default:
				t.Errorf("a creation failed with %v", err)
			}
		})
	}
	wait.Wait()
	if len(created) != 3 || overQuota != 17 {
		t.Fatalf("%d sources created and %d refused by the quota, want 3 and 17", len(created), overQuota)
	}

	// A disabled source still belongs to the workspace and takes its room.
	if _, err := sources.Disable(t.Context(), owner, created[0]); err != nil {
		t.Fatal(err)
	}
	if _, _, err := sources.Create(t.Context(), owner, "Checkout"); !errors.Is(err, webhook.ErrSourceQuota) {
		t.Errorf("with a disabled source among the three: err = %v, want %v", err, webhook.ErrSourceQuota)
	}
	// A deleted one does not: there is room for one more, and only one.
	if err := sources.Delete(t.Context(), owner, created[0]); err != nil {
		t.Fatal(err)
	}
	if _, _, err := sources.Create(t.Context(), owner, "Checkout"); err != nil {
		t.Errorf("after deleting a source: err = %v, want none", err)
	}
	if _, _, err := sources.Create(t.Context(), owner, "Checkout"); !errors.Is(err, webhook.ErrSourceQuota) {
		t.Errorf("with the room taken again: err = %v, want %v", err, webhook.ErrSourceQuota)
	}

	// A workspace without room for any, and the room of another.
	if _, _, err := sources.Create(t.Context(), workspace(t, pool, 0), "Checkout"); !errors.Is(err, webhook.ErrSourceQuota) {
		t.Errorf("in a workspace with a quota of none: err = %v, want %v", err, webhook.ErrSourceQuota)
	}
	if _, _, err := sources.Create(t.Context(), workspace(t, pool, 1), "Checkout"); err != nil {
		t.Errorf("in another workspace, which has room: err = %v, want none", err)
	}
}

func TestTheSourcesOfAWorkspaceAreListedTheOldestFirstAndReadByItAlone(t *testing.T) {
	pool := database(t)
	sources := webhook.NewSources(pool, sealer(t), rand.Reader)
	owner, other := workspace(t, pool, 5), workspace(t, pool, 5)

	if listed, err := sources.List(t.Context(), owner); err != nil || len(listed) != 0 {
		t.Errorf("a workspace without sources lists %d (%v)", len(listed), err)
	}
	var want []webhook.Source
	for _, name := range []string{"Checkout", "Billing", "Newsletter"} {
		source, _ := create(t, sources, owner, name)
		want = append(want, source)
	}
	theirs, _ := create(t, sources, other, "Checkout")
	// The second one is disabled, and is still listed where it was.
	disabled, err := sources.Disable(t.Context(), owner, want[1].ID)
	if err != nil {
		t.Fatal(err)
	}
	want[1] = disabled
	// With its statistics up to date the database reads so small a table
	// from its beginning to its end, in the order its rows were written.
	// That is not the order of their identifiers once a row was changed:
	// the list is in order because it asks for it.
	if _, err := pool.Exec(t.Context(), `ANALYZE webhook_sources`); err != nil {
		t.Fatal(err)
	}

	listed, err := sources.List(t.Context(), owner)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(listed, want) {
		t.Errorf("the workspace lists %+v, want %+v", listed, want)
	}
	if listed, err := sources.List(t.Context(), other); err != nil || !slices.Equal(listed, []webhook.Source{theirs}) {
		t.Errorf("the other workspace lists %+v (%v), want its one", listed, err)
	}
	if listed, err := sources.List(t.Context(), "acme"); err != nil || listed != nil {
		t.Errorf("a workspace that is not an identifier lists %+v (%v), want nothing", listed, err)
	}

	for _, source := range want {
		if found, err := sources.Get(t.Context(), owner, source.ID); err != nil || found != source {
			t.Errorf("the source %s is read as %+v (%v), want %+v", source.Name, found, err, source)
		}
	}
	for name, read := range map[string][2]string{
		"the source of another workspace":         {owner, theirs.ID},
		"a source from another workspace":         {other, want[0].ID},
		"a source that does not exist":            {owner, "00000000-0000-7000-8000-000000000000"},
		"a source that is not an identifier":      {owner, "checkout"},
		"a workspace that is not an identifier":   {"acme", want[0].ID},
		"the identifier of the workspace itself":  {owner, owner},
		"a source with the workspace left unsaid": {"", want[0].ID},
	} {
		if found, err := sources.Get(t.Context(), read[0], read[1]); !errors.Is(err, webhook.ErrSourceNotFound) || found.ID != "" {
			t.Errorf("%s: err = %v with the source %q, want %v and none", name, err, found.ID, webhook.ErrSourceNotFound)
		}
	}
}

func TestADisabledSourceSignsNothingUntilItIsEnabledAgain(t *testing.T) {
	pool := database(t)
	sources := webhook.NewSources(pool, sealer(t), rand.Reader)
	owner, other := workspace(t, pool, 5), workspace(t, pool, 5)
	source, shown := create(t, sources, owner, "Checkout")

	// Another workspace cannot, whichever way.
	for name, change := range map[string]func(context.Context, string, string) (webhook.Source, error){
		"disable": sources.Disable, "enable": sources.Enable,
	} {
		for _, target := range [][2]string{{other, source.ID}, {owner, "00000000-0000-7000-8000-000000000000"}, {owner, "checkout"}, {"acme", source.ID}} {
			if changed, err := change(t.Context(), target[0], target[1]); !errors.Is(err, webhook.ErrSourceNotFound) || changed.ID != "" {
				t.Errorf("%s the source %q in the workspace %q: err = %v, want %v", name, target[1], target[0], err, webhook.ErrSourceNotFound)
			}
		}
	}
	if found, err := sources.Get(t.Context(), owner, source.ID); err != nil || found != source {
		t.Fatalf("after the changes that were refused the source is %+v (%v), want %+v", found, err, source)
	}

	// Enabling a source that is active changes nothing.
	if same, err := sources.Enable(t.Context(), owner, source.ID); err != nil || same != source {
		t.Errorf("enabling an active source left %+v (%v), want %+v", same, err, source)
	}

	disabled, err := sources.Disable(t.Context(), owner, source.ID)
	if err != nil {
		t.Fatal(err)
	}
	if want := source; disabled.State != webhook.SourceDisabled || !disabled.UpdatedAt.After(source.UpdatedAt) ||
		disabled.ID != want.ID || disabled.WorkspaceID != want.WorkspaceID || disabled.Name != want.Name || !disabled.CreatedAt.Equal(want.CreatedAt) {
		t.Errorf("the source disabled is %+v, from %+v", disabled, source)
	}
	if found, secrets, err := sources.Signing(t.Context(), source.ID); !errors.Is(err, webhook.ErrSourceDisabled) || secrets != nil || found.ID != "" {
		t.Errorf("a disabled source: err = %v with %d secrets, want %v and none", err, len(secrets), webhook.ErrSourceDisabled)
	}
	// Disabling it again changes nothing, not even the moment of its last
	// change.
	if same, err := sources.Disable(t.Context(), owner, source.ID); err != nil || same != disabled {
		t.Errorf("disabling a disabled source left %+v (%v), want %+v", same, err, disabled)
	}

	// The secret of a disabled source is not opened: what cannot be opened
	// is found out when the source is asked to sign, and not before.
	var sealed []byte
	if err := pool.QueryRow(t.Context(), `SELECT sealed_secret FROM webhook_sources WHERE id = $1`, source.ID).Scan(&sealed); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(t.Context(),
		`UPDATE webhook_sources SET sealed_secret = decode('01' || repeat('00', 60), 'hex') WHERE id = $1`, source.ID); err != nil {
		t.Fatal(err)
	}
	if _, _, err := sources.Signing(t.Context(), source.ID); !errors.Is(err, webhook.ErrSourceDisabled) {
		t.Errorf("a disabled source whose secret does not open: err = %v, want %v", err, webhook.ErrSourceDisabled)
	}
	if _, err := pool.Exec(t.Context(), `UPDATE webhook_sources SET sealed_secret = $2 WHERE id = $1`, source.ID, sealed); err != nil {
		t.Fatal(err)
	}

	enabled, err := sources.Enable(t.Context(), owner, source.ID)
	if err != nil {
		t.Fatal(err)
	}
	if enabled.State != webhook.SourceActive || !enabled.UpdatedAt.After(disabled.UpdatedAt) || !enabled.CreatedAt.Equal(source.CreatedAt) {
		t.Errorf("the source enabled is %+v, from %+v", enabled, disabled)
	}
	// It signs again, with the secret it had.
	found, secrets, err := sources.Signing(t.Context(), source.ID)
	if err != nil || found != enabled || len(secrets) != 1 || secrets[0].Text() != shown.Text() {
		t.Errorf("the source enabled again signs as %+v with %d secrets (%v), want %+v with the secret it was created with", found, len(secrets), err, enabled)
	}
}

func TestADeletedSourceIsGoneWithItsSecret(t *testing.T) {
	pool := database(t)
	sources := webhook.NewSources(pool, sealer(t), rand.Reader)
	owner, other := workspace(t, pool, 5), workspace(t, pool, 5)
	source, _ := create(t, sources, owner, "Checkout")
	kept, _ := create(t, sources, owner, "Billing")
	theirs, _ := create(t, sources, other, "Checkout")

	for name, target := range map[string][2]string{
		"the source of another workspace":       {other, source.ID},
		"a source that does not exist":          {owner, "00000000-0000-7000-8000-000000000000"},
		"a source that is not an identifier":    {owner, "checkout"},
		"a workspace that is not an identifier": {"acme", source.ID},
	} {
		if err := sources.Delete(t.Context(), target[0], target[1]); !errors.Is(err, webhook.ErrSourceNotFound) {
			t.Errorf("deleting %s: err = %v, want %v", name, err, webhook.ErrSourceNotFound)
		}
	}
	if rows := stored(t, pool, owner) + stored(t, pool, other); rows != 3 {
		t.Fatalf("after the deletions that were refused there are %d sources, want 3", rows)
	}

	if err := sources.Delete(t.Context(), owner, source.ID); err != nil {
		t.Fatal(err)
	}
	var rows int
	if err := pool.QueryRow(t.Context(), `SELECT count(*) FROM webhook_sources WHERE id = $1`, source.ID).Scan(&rows); err != nil {
		t.Fatal(err)
	}
	if rows != 0 {
		t.Error("a deleted source keeps its row, and its sealed secret in it")
	}
	if _, err := sources.Get(t.Context(), owner, source.ID); !errors.Is(err, webhook.ErrSourceNotFound) {
		t.Errorf("reading a deleted source: err = %v, want %v", err, webhook.ErrSourceNotFound)
	}
	if _, secrets, err := sources.Signing(t.Context(), source.ID); !errors.Is(err, webhook.ErrSourceNotFound) || secrets != nil {
		t.Errorf("a deleted source: err = %v with %d secrets, want %v and none", err, len(secrets), webhook.ErrSourceNotFound)
	}
	if err := sources.Delete(t.Context(), owner, source.ID); !errors.Is(err, webhook.ErrSourceNotFound) {
		t.Errorf("deleting a source twice: err = %v, want %v", err, webhook.ErrSourceNotFound)
	}
	// The others are as they were.
	for _, source := range []webhook.Source{kept, theirs} {
		if found, _, err := sources.Signing(t.Context(), source.ID); err != nil || found != source {
			t.Errorf("the source %s of %s signs as %+v (%v), want %+v", source.Name, source.WorkspaceID, found, err, source)
		}
	}
}

// A message names its source by an identifier and by nothing else, so what
// is refused there is refused whoever asks.
func TestOnlyASourceThatIsThereInAWorkspaceThatIsNotBlockedSigns(t *testing.T) {
	pool := database(t)
	sources := webhook.NewSources(pool, sealer(t), rand.Reader)
	owner, blocked := workspace(t, pool, 5), workspace(t, pool, 5)
	source, _ := create(t, sources, owner, "Checkout")
	inBlocked, _ := create(t, sources, blocked, "Checkout")
	if _, err := pool.Exec(t.Context(), `UPDATE workspaces SET state = 'blocked' WHERE id = $1`, blocked); err != nil {
		t.Fatal(err)
	}

	for name, id := range map[string]string{
		"a source that does not exist":       "00000000-0000-7000-8000-000000000000",
		"a source that is not an identifier": "checkout",
		"no identifier":                      "",
		"the identifier of a workspace":      owner,
		"the source of a blocked workspace":  inBlocked.ID,
	} {
		if found, secrets, err := sources.Signing(t.Context(), id); !errors.Is(err, webhook.ErrSourceNotFound) || secrets != nil || found.ID != "" {
			t.Errorf("%s: err = %v with %d secrets, want %v and none", name, err, len(secrets), webhook.ErrSourceNotFound)
		}
	}
	if found, secrets, err := sources.Signing(t.Context(), source.ID); err != nil || found != source || len(secrets) != 1 {
		t.Errorf("the source of a workspace that is not blocked signs as %+v with %d secrets (%v)", found, len(secrets), err)
	}
	// The workspace is active again, and so is what it holds.
	if _, err := pool.Exec(t.Context(), `UPDATE workspaces SET state = 'active' WHERE id = $1`, blocked); err != nil {
		t.Fatal(err)
	}
	if found, _, err := sources.Signing(t.Context(), inBlocked.ID); err != nil || found != inBlocked {
		t.Errorf("the source of a workspace that is no longer blocked signs as %+v (%v), want %+v", found, err, inBlocked)
	}
}

func TestTheSchemaAndTheCodeNameTheSameStates(t *testing.T) {
	pool := database(t)
	var check string
	if err := pool.QueryRow(t.Context(),
		`SELECT pg_get_constraintdef(oid) FROM pg_constraint
		  WHERE conrelid = 'webhook_sources'::regclass AND conname = 'webhook_sources_state_check'`).Scan(&check); err != nil {
		t.Fatalf("read the check of the states: %v", err)
	}
	var inSchema []webhook.SourceState
	for _, match := range regexp.MustCompile(`'([a-z]+)'`).FindAllStringSubmatch(check, -1) {
		inSchema = append(inSchema, webhook.SourceState(match[1]))
	}
	if inCode := []webhook.SourceState{webhook.SourceActive, webhook.SourceDisabled}; !slices.Equal(inSchema, inCode) {
		t.Errorf("the schema accepts %v and the code knows %v", inSchema, inCode)
	}
}

// The sources of a demo workspace are deleted, rows and all, for the seed
// that creates the workspace again. The sources of any other are not.
func TestOnlyTheSourcesOfADemoWorkspaceAreDeleted(t *testing.T) {
	pool := database(t)
	sources := webhook.NewSources(pool, sealer(t), rand.Reader)
	demo, ordinary := workspace(t, pool, 5), workspace(t, pool, 5)
	if _, err := pool.Exec(t.Context(), `UPDATE workspaces SET demo = true WHERE id = $1::uuid`, demo); err != nil {
		t.Fatal(err)
	}
	active, _ := create(t, sources, demo, "Checkout")
	disabled, _ := create(t, sources, demo, "Billing")
	if _, err := sources.Disable(t.Context(), demo, disabled.ID); err != nil {
		t.Fatal(err)
	}
	theirs, _ := create(t, sources, ordinary, "Checkout")

	for _, workspaceID := range []string{ordinary, demo} {
		tx, err := pool.Begin(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		if err := webhook.DeleteDemoSources(t.Context(), tx, workspaceID); err != nil {
			t.Fatal(err)
		}
		if err := tx.Commit(t.Context()); err != nil {
			t.Fatal(err)
		}
	}
	// The disabled one too: a workspace with a row of a source cannot be
	// deleted.
	if rows := stored(t, pool, demo); rows != 0 {
		t.Errorf("the demo workspace still has %d sources", rows)
	}
	if _, _, err := sources.Signing(t.Context(), active.ID); !errors.Is(err, webhook.ErrSourceNotFound) {
		t.Errorf("a source of the demo workspace: err = %v, want %v", err, webhook.ErrSourceNotFound)
	}
	if rows := stored(t, pool, ordinary); rows != 1 {
		t.Errorf("the workspace that is not a demo has %d sources, want its one", rows)
	}
	if found, _, err := sources.Signing(t.Context(), theirs.ID); err != nil || found != theirs {
		t.Errorf("the source of the workspace that is not a demo signs as %+v (%v), want %+v", found, err, theirs)
	}
	// And the workspace can now be deleted.
	if _, err := pool.Exec(t.Context(), `DELETE FROM workspaces WHERE id = $1`, demo); err != nil {
		t.Errorf("deleting the demo workspace without its sources: %v", err)
	}
}
