//go:build integration

package postgres_test

import (
	"errors"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/majimtor/corinto/internal/postgres"
	"github.com/majimtor/corinto/internal/postgres/postgrestest"
)

// The codes PostgreSQL gives to the violations the schema must produce.
const (
	foreignKeyViolation = "23503"
	uniqueViolation     = "23505"
	checkViolation      = "23514"
)

func TestMain(m *testing.M) { postgrestest.Main(m) }

// connect returns a pool on an empty database of its own.
func connect(t *testing.T) *pgxpool.Pool {
	t.Helper()
	pool, err := pgxpool.New(t.Context(), postgrestest.NewDatabase(t))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	return pool
}

// migrated returns a pool on a database with the whole schema.
func migrated(t *testing.T) *pgxpool.Pool {
	t.Helper()
	pool := connect(t)
	if _, err := postgres.Migrate(t.Context(), pool); err != nil {
		t.Fatal(err)
	}
	return pool
}

// violation runs a statement that must fail and returns the code of its
// error.
func violation(t *testing.T, pool *pgxpool.Pool, sql string, args ...any) string {
	t.Helper()
	_, err := pool.Exec(t.Context(), sql, args...)
	var pgErr *pgconn.PgError
	if !errors.As(err, &pgErr) {
		t.Fatalf("the statement did not fail in the database: %v\n%s", err, sql)
	}
	return pgErr.Code
}

func TestMigrateAppliesEverythingOnceAndThenNothing(t *testing.T) {
	pool := connect(t)
	built, err := postgres.BuiltVersion()
	if err != nil {
		t.Fatal(err)
	}

	applied, err := postgres.Migrate(t.Context(), pool)
	if err != nil {
		t.Fatal(err)
	}
	if int64(len(applied)) != built || applied[len(applied)-1].Version != built {
		t.Errorf("the first run applied %d migrations up to %d, want %d", len(applied), applied[len(applied)-1].Version, built)
	}
	again, err := postgres.Migrate(t.Context(), pool)
	if err != nil {
		t.Fatal(err)
	}
	if len(again) != 0 {
		t.Errorf("the second run applied %d migrations, want none", len(again))
	}
}

func TestCheckSchemaOnlyAcceptsTheVersionOfTheBinary(t *testing.T) {
	pool := connect(t)

	if err := postgres.CheckSchema(t.Context(), pool); !errors.Is(err, postgres.ErrSchemaVersion) {
		t.Errorf("an empty database: err = %v, want %v", err, postgres.ErrSchemaVersion)
	}
	// The check only reads. A process other than migrate creates nothing,
	// not even the table that keeps the version.
	var created bool
	if err := pool.QueryRow(t.Context(), `SELECT to_regclass('goose_db_version') IS NOT NULL`).Scan(&created); err != nil {
		t.Fatal(err)
	}
	if created {
		t.Error("checking the schema created the version table")
	}

	if _, err := postgres.Migrate(t.Context(), pool); err != nil {
		t.Fatal(err)
	}
	if err := postgres.CheckSchema(t.Context(), pool); err != nil {
		t.Errorf("a migrated database: err = %v, want none", err)
	}
}

func TestTheSchemaKeepsTheRulesOfALink(t *testing.T) {
	pool := migrated(t)
	ctx := t.Context()

	var workspace string
	if err := pool.QueryRow(ctx,
		`INSERT INTO workspaces (name, max_links, max_keys, max_sources) VALUES ('Acme', 1000, 10, 5) RETURNING id`).Scan(&workspace); err != nil {
		t.Fatal(err)
	}
	const insert = `INSERT INTO links (workspace_id, domain, identifier, destination, resolved_destination)
		VALUES ($1, 'go.example.dev', $2, 'https://example.com/', 'https://example.com/') RETURNING id`
	var first string
	if err := pool.QueryRow(ctx, insert, workspace, "k7m2xq9d").Scan(&first); err != nil {
		t.Fatal(err)
	}

	t.Run("two links cannot share a domain and an identifier", func(t *testing.T) {
		if code := violation(t, pool, insert, workspace, "k7m2xq9d"); code != uniqueViolation {
			t.Errorf("code = %s, want %s", code, uniqueViolation)
		}
	})
	t.Run("the same identifier on another domain is another link", func(t *testing.T) {
		_, err := pool.Exec(ctx, `INSERT INTO links (workspace_id, domain, identifier, destination, resolved_destination)
			VALUES ($1, 'other.example.dev', 'k7m2xq9d', 'https://example.com/', 'https://example.com/')`, workspace)
		if err != nil {
			t.Errorf("err = %v, want none", err)
		}
	})
	t.Run("a link belongs to a workspace that exists", func(t *testing.T) {
		code := violation(t, pool, insert, "00000000-0000-7000-8000-000000000000", "bcdfghjk")
		if code != foreignKeyViolation {
			t.Errorf("code = %s, want %s", code, foreignKeyViolation)
		}
	})
	t.Run("a state outside the four is refused", func(t *testing.T) {
		if code := violation(t, pool, `UPDATE links SET state = 'expired' WHERE id = $1`, first); code != checkViolation {
			t.Errorf("code = %s, want %s", code, checkViolation)
		}
	})
	t.Run("a link that is not deleted has a destination", func(t *testing.T) {
		if code := violation(t, pool, `UPDATE links SET destination = NULL WHERE id = $1`, first); code != checkViolation {
			t.Errorf("code = %s, want %s", code, checkViolation)
		}
	})
	t.Run("a deleted link cannot keep what it led to", func(t *testing.T) {
		if code := violation(t, pool, `UPDATE links SET state = 'deleted' WHERE id = $1`, first); code != checkViolation {
			t.Errorf("code = %s, want %s", code, checkViolation)
		}
	})
	t.Run("a tombstone keeps its identifier for ever", func(t *testing.T) {
		_, err := pool.Exec(ctx, `UPDATE links SET state = 'deleted', destination = NULL,
			resolved_destination = NULL, version = version + 1 WHERE id = $1`, first)
		if err != nil {
			t.Fatalf("deleting a link: %v", err)
		}
		if code := violation(t, pool, insert, workspace, "k7m2xq9d"); code != uniqueViolation {
			t.Errorf("code = %s, want %s: the identifier of a deleted link was issued again", code, uniqueViolation)
		}
	})
}

func TestTheSchemaKeepsTheRulesOfAWorkspace(t *testing.T) {
	pool := migrated(t)
	cases := []struct {
		name string
		sql  string
	}{
		{"a state outside the two", `INSERT INTO workspaces (name, max_links, max_keys, max_sources, state) VALUES ('Acme', 10, 10, 5, 'paused')`},
		{"an empty name", `INSERT INTO workspaces (name, max_links, max_keys, max_sources) VALUES ('', 10, 10, 5)`},
		{"a negative quota of links", `INSERT INTO workspaces (name, max_links, max_keys, max_sources) VALUES ('Acme', -1, 10, 5)`},
		{"a negative quota of keys", `INSERT INTO workspaces (name, max_links, max_keys, max_sources) VALUES ('Acme', 10, -1, 5)`},
		{"a negative quota of sources", `INSERT INTO workspaces (name, max_links, max_keys, max_sources) VALUES ('Acme', 10, 10, -1)`},
		{"an allowlist that is not a list", `INSERT INTO workspaces (name, max_links, max_keys, max_sources, allowed_destinations) VALUES ('Acme', 10, 10, 5, '{}')`},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if code := violation(t, pool, c.sql); code != checkViolation {
				t.Errorf("code = %s, want %s", code, checkViolation)
			}
		})
	}
}

func TestTheSchemaKeepsTheRulesOfAKey(t *testing.T) {
	pool := migrated(t)
	ctx := t.Context()

	var workspace string
	if err := pool.QueryRow(ctx,
		`INSERT INTO workspaces (name, max_links, max_keys, max_sources) VALUES ('Acme', 1000, 10, 5) RETURNING id`).Scan(&workspace); err != nil {
		t.Fatal(err)
	}
	// The hash of no secret: 32 bytes of zeros.
	const insert = `INSERT INTO api_keys (workspace_id, name, secret_hash, scopes, expires_at)
		VALUES ($1, $2, decode(repeat('00', $3), 'hex'), $4, $5)`
	if _, err := pool.Exec(ctx, insert, workspace, "Deploy pipeline", 32, []string{"links:read"}, nil); err != nil {
		t.Fatalf("a key within the rules: %v", err)
	}

	cases := []struct {
		name      string
		workspace string
		key       string
		hashBytes int
		scopes    []string
		expiry    any
		want      string
	}{
		{"a scope outside the five", workspace, "Deploy pipeline", 32, []string{"links:read", "links:delete"}, nil, checkViolation},
		{"no scope", workspace, "Deploy pipeline", 32, []string{}, nil, checkViolation},
		{"a hash that is not 32 bytes", workspace, "Deploy pipeline", 20, []string{"links:read"}, nil, checkViolation},
		{"an empty name", workspace, "", 32, []string{"links:read"}, nil, checkViolation},
		{"an expiry before the key exists", workspace, "Deploy pipeline", 32, []string{"links:read"}, "2020-01-01T00:00:00Z", checkViolation},
		{"a workspace that does not exist", "00000000-0000-7000-8000-000000000000", "Deploy pipeline", 32, []string{"links:read"}, nil, foreignKeyViolation},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if code := violation(t, pool, insert, c.workspace, c.key, c.hashBytes, c.scopes, c.expiry); code != c.want {
				t.Errorf("code = %s, want %s", code, c.want)
			}
		})
	}
}

func TestTheSchemaKeepsTheRulesOfASession(t *testing.T) {
	pool := migrated(t)
	ctx := t.Context()

	var workspace string
	if err := pool.QueryRow(ctx,
		`INSERT INTO workspaces (name, max_links, max_keys, max_sources) VALUES ('Acme', 1000, 10, 5) RETURNING id`).Scan(&workspace); err != nil {
		t.Fatal(err)
	}
	// The hash of no token: a byte repeated 32 times. A session opened an
	// hour ago, which ends so long after it was opened and was last used
	// so long after.
	const insert = `INSERT INTO sessions (workspace_id, token_hash, created_at, expires_at, last_seen_at)
		VALUES ($1, decode(repeat($2, $3), 'hex'), now() - interval '1 hour',
		        now() - interval '1 hour' + make_interval(secs => $4), now() - interval '1 hour' + make_interval(secs => $5))`
	if _, err := pool.Exec(ctx, insert, workspace, "00", 32, 3600.0, 60.0); err != nil {
		t.Fatalf("a session within the rules: %v", err)
	}

	cases := []struct {
		name          string
		workspace     string
		hashByte      string
		hashBytes     int
		lasts, seenAt float64
		want          string
	}{
		{"the token of another session", workspace, "00", 32, 3600, 60, uniqueViolation},
		{"a hash that is not 32 bytes", workspace, "01", 20, 3600, 60, checkViolation},
		{"an end that is not after the beginning", workspace, "02", 32, 0, 0, checkViolation},
		{"a last request before the beginning", workspace, "03", 32, 3600, -1, checkViolation},
		{"a workspace that does not exist", "00000000-0000-7000-8000-000000000000", "04", 32, 3600, 60, foreignKeyViolation},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if code := violation(t, pool, insert, c.workspace, c.hashByte, c.hashBytes, c.lasts, c.seenAt); code != c.want {
				t.Errorf("code = %s, want %s", code, c.want)
			}
		})
	}
}

func TestTheSchemaKeepsTheRulesOfASource(t *testing.T) {
	pool := migrated(t)
	ctx := t.Context()

	var workspace string
	if err := pool.QueryRow(ctx,
		`INSERT INTO workspaces (name, max_links, max_keys, max_sources) VALUES ('Acme', 1000, 10, 5) RETURNING id`).Scan(&workspace); err != nil {
		t.Fatal(err)
	}
	// What no secret is sealed as: the byte of the version and then a byte
	// repeated. A source created an hour ago, whose state changed so long
	// after.
	const insert = `INSERT INTO webhook_sources (workspace_id, name, state, sealed_secret, created_at, updated_at)
		VALUES ($1, $2, $3, decode($4 || repeat('00', $5), 'hex'),
		        now() - interval '1 hour', now() - interval '1 hour' + make_interval(secs => $6))`
	for _, state := range []string{"active", "disabled"} {
		if _, err := pool.Exec(ctx, insert, workspace, "Checkout", state, "01", 60, 60.0); err != nil {
			t.Fatalf("a source within the rules that is %s: %v", state, err)
		}
	}

	cases := []struct {
		name      string
		workspace string
		source    string
		state     string
		version   string
		rest      int
		changedAt float64
		want      string
	}{
		{"an empty name", workspace, "", "active", "01", 60, 60, checkViolation},
		{"a state outside the two", workspace, "Checkout", "deleted", "01", 60, 60, checkViolation},
		{"a sealed secret one byte short", workspace, "Checkout", "active", "01", 59, 60, checkViolation},
		{"a sealed secret one byte long", workspace, "Checkout", "active", "01", 61, 60, checkViolation},
		{"a way of sealing that there is not", workspace, "Checkout", "active", "02", 60, 60, checkViolation},
		{"no way of sealing", workspace, "Checkout", "active", "00", 60, 60, checkViolation},
		{"a change before it was created", workspace, "Checkout", "active", "01", 60, -1, checkViolation},
		{"a workspace that does not exist", "00000000-0000-7000-8000-000000000000", "Checkout", "active", "01", 60, 60, foreignKeyViolation},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if code := violation(t, pool, insert, c.workspace, c.source, c.state, c.version, c.rest, c.changedAt); code != c.want {
				t.Errorf("code = %s, want %s", code, c.want)
			}
		})
	}

	// A workspace that holds a source is not deleted from under it.
	if code := violation(t, pool, `DELETE FROM workspaces WHERE id = $1`, workspace); code != foreignKeyViolation {
		t.Errorf("deleting a workspace with sources: code = %s, want %s", code, foreignKeyViolation)
	}
}

func TestTheSchemaKeepsTheRulesOfAReception(t *testing.T) {
	pool := migrated(t)
	ctx := t.Context()

	var workspace, link, source string
	if err := pool.QueryRow(ctx,
		`INSERT INTO workspaces (name, max_links, max_keys, max_sources) VALUES ('Acme', 1000, 10, 5) RETURNING id`).Scan(&workspace); err != nil {
		t.Fatal(err)
	}
	if err := pool.QueryRow(ctx,
		`INSERT INTO links (workspace_id, domain, identifier, destination, resolved_destination)
		 VALUES ($1, 'go.example.dev', 'k7m2xq9d', 'https://example.com/', 'https://example.com/') RETURNING id`, workspace).Scan(&link); err != nil {
		t.Fatal(err)
	}
	if err := pool.QueryRow(ctx,
		`INSERT INTO webhook_sources (workspace_id, name, sealed_secret)
		 VALUES ($1, 'Checkout', decode('01' || repeat('00', 60), 'hex')) RETURNING id`, workspace).Scan(&source); err != nil {
		t.Fatal(err)
	}
	const (
		nobody  = "00000000-0000-7000-8000-000000000000"
		day     = "2026-11-12"
		receipt = `INSERT INTO webhook_receipts (source_id, workspace_id, received_at, message_id, body_bytes, outcome, reason,
		                                         link_id, kind, day, conversions, attributed)
			VALUES ($1, $2, now(), $3, $4, $5, $6, $7, $8, $9, $10, $11)`
		conversion = `INSERT INTO conversion_daily (link_id, workspace_id, day, kind, conversions) VALUES ($1, $2, $3, $4, $5)`
		count      = `INSERT INTO webhook_reception_counts (day, source_id, workspace_id, reason, receptions) VALUES ($1, $2, $3, $4, $5)`
	)
	long := func(characters int) string { return strings.Repeat("k", characters) }

	// What is within the rules: an accepted reception that counts for a
	// link and one that names nobody's, a duplicate of the first, one
	// refused for its signature under the same identifier and one refused
	// for its headers, which has none; a conversion; a count of a source
	// and one of none.
	within := []struct {
		name string
		sql  string
		args []any
	}{
		{"an accepted reception", receipt, []any{source, workspace, "msg_1", 120, "accepted", nil, link, "signup", day, 1, true}},
		{"one that is not attributed", receipt, []any{source, workspace, long(256), 120, "accepted", nil, nobody, long(40), day, 1000, false}},
		{"a duplicate", receipt, []any{source, workspace, "msg_1", 120, "duplicate", nil, nil, nil, nil, nil, nil}},
		{"one refused under the same identifier", receipt, []any{source, workspace, "msg_1", 0, "refused", "signature_invalid", nil, nil, nil, nil, nil}},
		{"one refused for its headers", receipt, []any{source, workspace, nil, 120, "refused", "webhook_headers_invalid", nil, nil, nil, nil, nil}},
		{"a conversion", conversion, []any{link, workspace, day, long(40), 1}},
		{"a count of a source", count, []any{day, source, workspace, "rate_limited", 1}},
		{"a count of no source", count, []any{day, nil, nil, "source_not_found", 1}},
	}
	for _, c := range within {
		if _, err := pool.Exec(ctx, c.sql, c.args...); err != nil {
			t.Fatalf("%s within the rules: %v", c.name, err)
		}
	}

	cases := []struct {
		name string
		sql  string
		args []any
		want string
	}{
		{"an outcome outside the three", receipt, []any{source, workspace, "msg_3", 120, "pending", nil, nil, nil, nil, nil, nil}, checkViolation},
		{"a reason outside the four", receipt, []any{source, workspace, "msg_3", 120, "refused", "source_disabled", nil, nil, nil, nil, nil}, checkViolation},
		{"a refused reception without a reason", receipt, []any{source, workspace, "msg_3", 120, "refused", nil, nil, nil, nil, nil, nil}, checkViolation},
		{"an accepted reception with a reason", receipt, []any{source, workspace, "msg_3", 120, "accepted", "payload_invalid", link, "signup", day, 1, true}, checkViolation},
		{"a duplicate with a reason", receipt, []any{source, workspace, "msg_1", 120, "duplicate", "payload_invalid", nil, nil, nil, nil, nil}, checkViolation},
		{"an accepted reception that does not say what it reported", receipt, []any{source, workspace, "msg_3", 120, "accepted", nil, nil, nil, nil, nil, nil}, checkViolation},
		{"an accepted reception without its kind", receipt, []any{source, workspace, "msg_3", 120, "accepted", nil, link, nil, day, 1, true}, checkViolation},
		{"an accepted reception that does not say whether it counted", receipt, []any{source, workspace, "msg_3", 120, "accepted", nil, link, "signup", day, 1, nil}, checkViolation},
		{"a duplicate that keeps what it reported", receipt, []any{source, workspace, "msg_1", 120, "duplicate", nil, link, "signup", day, 1, true}, checkViolation},
		{"a refused reception that keeps a link", receipt, []any{source, workspace, "msg_3", 120, "refused", "payload_invalid", link, nil, nil, nil, nil}, checkViolation},
		{"a reception refused for its headers with an identifier", receipt, []any{source, workspace, "msg_3", 120, "refused", "webhook_headers_invalid", nil, nil, nil, nil, nil}, checkViolation},
		{"a reception refused for its signature without an identifier", receipt, []any{source, workspace, nil, 120, "refused", "signature_invalid", nil, nil, nil, nil, nil}, checkViolation},
		{"an accepted reception without an identifier", receipt, []any{source, workspace, nil, 120, "accepted", nil, link, "signup", day, 1, true}, checkViolation},
		{"an empty identifier", receipt, []any{source, workspace, "", 120, "duplicate", nil, nil, nil, nil, nil, nil}, checkViolation},
		{"an identifier one character too long", receipt, []any{source, workspace, long(257), 120, "duplicate", nil, nil, nil, nil, nil, nil}, checkViolation},
		{"a negative size", receipt, []any{source, workspace, "msg_3", -1, "duplicate", nil, nil, nil, nil, nil, nil}, checkViolation},
		{"an accepted reception of an empty kind", receipt, []any{source, workspace, "msg_3", 120, "accepted", nil, link, "", day, 1, true}, checkViolation},
		{"an accepted reception of a kind one character too long", receipt, []any{source, workspace, "msg_3", 120, "accepted", nil, link, long(41), day, 1, true}, checkViolation},
		{"an accepted reception of no conversion", receipt, []any{source, workspace, "msg_3", 120, "accepted", nil, link, "signup", day, 0, true}, checkViolation},
		{"a second accepted reception under an identifier of the source", receipt, []any{source, workspace, "msg_1", 120, "accepted", nil, link, "signup", day, 1, true}, uniqueViolation},
		{"a receipt of a source that does not exist", receipt, []any{nobody, workspace, "msg_3", 120, "duplicate", nil, nil, nil, nil, nil, nil}, foreignKeyViolation},
		{"a receipt of a workspace that does not exist", receipt, []any{source, nobody, "msg_3", 120, "duplicate", nil, nil, nil, nil, nil, nil}, foreignKeyViolation},

		{"conversions of an empty kind", conversion, []any{link, workspace, day, "", 1}, checkViolation},
		{"conversions of a kind one character too long", conversion, []any{link, workspace, day, long(41), 1}, checkViolation},
		{"a row of no conversion", conversion, []any{link, workspace, day, "signup", 0}, checkViolation},
		{"a second row for a link, a day and a kind", conversion, []any{link, workspace, day, long(40), 1}, uniqueViolation},
		{"conversions of a link that does not exist", conversion, []any{nobody, workspace, day, "signup", 1}, foreignKeyViolation},
		{"conversions of a workspace that does not exist", conversion, []any{link, nobody, day, "signup", 1}, foreignKeyViolation},

		{"a count for a reason outside the four", count, []any{day, source, workspace, "payload_invalid", 1}, checkViolation},
		{"a count of no reception", count, []any{day, source, workspace, "body_too_large", 0}, checkViolation},
		{"a count of a source that was not found", count, []any{day, source, workspace, "source_not_found", 1}, checkViolation},
		{"a count of a limit that is of no source", count, []any{day, nil, nil, "rate_limited", 1}, checkViolation},
		{"a count of a source and of no workspace", count, []any{day, source, nil, "body_too_large", 1}, checkViolation},
		{"a count of a workspace and of no source", count, []any{day, nil, workspace, "source_not_found", 1}, checkViolation},
		{"a second count of a source, a day and a reason", count, []any{day, source, workspace, "rate_limited", 1}, uniqueViolation},
		{"a second count of no source, a day and a reason", count, []any{day, nil, nil, "source_not_found", 1}, uniqueViolation},
		{"a count of a source that does not exist", count, []any{day, nobody, workspace, "rate_limited", 1}, foreignKeyViolation},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if code := violation(t, pool, c.sql, c.args...); code != c.want {
				t.Errorf("code = %s, want %s", code, c.want)
			}
		})
	}

	// A link and a workspace that have conversions are not deleted from
	// under them.
	if code := violation(t, pool, `DELETE FROM links WHERE id = $1`, link); code != foreignKeyViolation {
		t.Errorf("deleting a link with conversions: code = %s, want %s", code, foreignKeyViolation)
	}
	// A source is, and takes its receipts and its counts with it. The
	// conversions stay, and so does the count that is of no source.
	if _, err := pool.Exec(ctx, `DELETE FROM webhook_sources WHERE id = $1`, source); err != nil {
		t.Fatalf("deleting a source with receipts and counts: %v", err)
	}
	var receipts, counts, conversions int
	if err := pool.QueryRow(ctx,
		`SELECT (SELECT count(*) FROM webhook_receipts), (SELECT count(*) FROM webhook_reception_counts),
		        (SELECT count(*) FROM conversion_daily)`).Scan(&receipts, &counts, &conversions); err != nil {
		t.Fatal(err)
	}
	if receipts != 0 || counts != 1 || conversions != 1 {
		t.Errorf("after deleting the source there are %d receipts, %d counts and %d rows of conversions, want 0, 1 and 1", receipts, counts, conversions)
	}
	if code := violation(t, pool, `DELETE FROM workspaces WHERE id = $1`, workspace); code != foreignKeyViolation {
		t.Errorf("deleting a workspace with conversions: code = %s, want %s", code, foreignKeyViolation)
	}
}
