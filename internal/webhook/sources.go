package webhook

import (
	"context"
	"errors"
	"fmt"
	"io"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/majimtor/corinto/internal/link"
)

// MaxSourceNameLength bounds the name of a source, in characters: the
// bound of the name of a key and of a workspace. A name tells the sources
// of a workspace apart in a list; it is not a description.
const MaxSourceNameLength = 100

// Why the sources refuse.
var (
	// ErrSourceNotFound covers a source that does not exist and one of
	// another workspace. For Signing, which is not asked by a workspace, it
	// also covers the source of a workspace that is blocked.
	ErrSourceNotFound = errors.New("there is no such source")
	// ErrSourceDisabled means that the source exists and takes no message
	// until it is enabled again.
	ErrSourceDisabled = errors.New("the source is disabled")
	ErrSourceName     = errors.New("the name of a source has between 1 and 100 printable characters")
	ErrSourceQuota    = errors.New("the workspace has reached its quota of sources")
)

// SourceState is whether a source takes messages.
type SourceState string

// The states of a source. They are repeated in the schema, which refuses
// any other.
const (
	SourceActive   SourceState = "active"
	SourceDisabled SourceState = "disabled"
)

// A Source is a system that reports conversions to a workspace, as it is
// stored: everything but its secret, which is shown when the source is
// created and read again only to verify a message.
type Source struct {
	ID          string
	WorkspaceID string
	Name        string
	State       SourceState
	CreatedAt   time.Time
	// UpdatedAt is the last time the source was changed.
	UpdatedAt time.Time
}

// Sources creates, reads, disables and deletes the sources of the
// workspaces, and gives the reception the secret of each.
type Sources struct {
	pool   *pgxpool.Pool
	sealer *Sealer
	random io.Reader
}

// NewSources returns the sources of a database. The sealer is the one of
// the key this installation seals its secrets under, and random is the
// source of the secrets; everything but a test passes crypto/rand.Reader.
func NewSources(pool *pgxpool.Pool, sealer *Sealer, random io.Reader) *Sources {
	return &Sources{pool: pool, sealer: sealer, random: random}
}

// Create stores a new source in a workspace and returns it with its secret.
// The secret exists in the clear only in that return value: what is stored
// is sealed, and no operation of a workspace reads it back. A workspace
// that does not exist or is blocked gives the errors of link.LockWorkspace.
func (s *Sources) Create(ctx context.Context, workspaceID, name string) (Source, Secret, error) {
	// The names of a key and of a workspace have the same rule with another
	// bound, each in its package: rules that happen to agree, not one to
	// share.
	if !utf8.ValidString(name) || name == "" || utf8.RuneCountInString(name) > MaxSourceNameLength ||
		strings.ContainsFunc(name, func(r rune) bool { return !unicode.IsPrint(r) }) {
		return Source{}, Secret{}, ErrSourceName
	}

	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return Source{}, Secret{}, fmt.Errorf("begin the creation of a source: %w", err)
	}
	// After a commit this does nothing; before one it undoes everything.
	defer func() { _ = tx.Rollback(context.WithoutCancel(ctx)) }()

	// The row of the workspace is locked until the commit, so the count
	// below cannot be passed by two creations at once.
	workspace, err := link.LockWorkspace(ctx, tx, workspaceID)
	if err != nil {
		return Source{}, Secret{}, err
	}

	// A disabled source belongs to the workspace and takes its room; a
	// deleted one has no row. The identifier is asked for before the row
	// is written because the secret is sealed for it.
	var (
		held int
		id   pgtype.UUID
	)
	if err := tx.QueryRow(ctx,
		`SELECT count(*), uuidv7() FROM webhook_sources WHERE workspace_id = $1`, workspaceID,
	).Scan(&held, &id); err != nil {
		return Source{}, Secret{}, fmt.Errorf("count the sources of the workspace: %w", err)
	}
	if held >= workspace.MaxSources {
		return Source{}, Secret{}, ErrSourceQuota
	}

	secret, err := NewSecret(s.random)
	if err != nil {
		return Source{}, Secret{}, err
	}
	source, err := scanSource(tx.QueryRow(ctx,
		`INSERT INTO webhook_sources (id, workspace_id, name, sealed_secret)
		 VALUES ($1, $2, $3, $4)
		 RETURNING `+sourceColumns,
		id, workspaceID, name, s.sealer.seal(secret, id.Bytes)))
	if err != nil {
		return Source{}, Secret{}, fmt.Errorf("insert the source: %w", err)
	}
	if err := tx.Commit(ctx); err != nil {
		return Source{}, Secret{}, fmt.Errorf("commit the creation of a source: %w", err)
	}
	return source, secret, nil
}

// sourceColumns are the columns of a source, in the order scanSource takes
// them. The sealed secret is not among them: only Signing reads it.
const sourceColumns = `id, workspace_id, name, state, created_at, updated_at`

// scanSource reads a source from a row of sourceColumns.
func scanSource(row pgx.Row) (Source, error) {
	var (
		source    Source
		id, owner pgtype.UUID
	)
	if err := row.Scan(&id, &owner, &source.Name, &source.State, &source.CreatedAt, &source.UpdatedAt); err != nil {
		return Source{}, err
	}
	source.ID, source.WorkspaceID = id.String(), owner.String()
	return source, nil
}

// List returns the sources of a workspace, the oldest first: an identifier
// begins with the time it was made at. The disabled ones are among them,
// so the list is never longer than the quota of the workspace.
func (s *Sources) List(ctx context.Context, workspaceID string) ([]Source, error) {
	workspace, ok := parseID(workspaceID)
	if !ok {
		return nil, nil
	}
	rows, err := s.pool.Query(ctx,
		`SELECT `+sourceColumns+` FROM webhook_sources WHERE workspace_id = $1 ORDER BY id`, workspace)
	if err != nil {
		return nil, fmt.Errorf("list the sources of the workspace: %w", err)
	}
	sources, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (Source, error) { return scanSource(row) })
	if err != nil {
		return nil, fmt.Errorf("list the sources of the workspace: %w", err)
	}
	return sources, nil
}

// Get returns a source of a workspace. One that does not exist and one of
// another workspace are ErrSourceNotFound.
func (s *Sources) Get(ctx context.Context, workspaceID, id string) (Source, error) {
	workspace, ok := parseID(workspaceID)
	source, ok2 := parseID(id)
	if !ok || !ok2 {
		return Source{}, ErrSourceNotFound
	}
	found, err := scanSource(s.pool.QueryRow(ctx,
		`SELECT `+sourceColumns+` FROM webhook_sources WHERE workspace_id = $1 AND id = $2`, workspace, source))
	if errors.Is(err, pgx.ErrNoRows) {
		return Source{}, ErrSourceNotFound
	}
	if err != nil {
		return Source{}, fmt.Errorf("read the source: %w", err)
	}
	return found, nil
}

// Disable makes a source of a workspace take no message, from the next one
// on, and returns it. Its row and its secret stay: Enable brings it back as
// it was. Disabling a source that is disabled changes nothing.
func (s *Sources) Disable(ctx context.Context, workspaceID, id string) (Source, error) {
	return s.setState(ctx, workspaceID, id, SourceDisabled)
}

// Enable makes a disabled source of a workspace take messages again, signed
// with the secret it had, and returns it. Enabling a source that is active
// changes nothing.
func (s *Sources) Enable(ctx context.Context, workspaceID, id string) (Source, error) {
	return s.setState(ctx, workspaceID, id, SourceActive)
}

// setState leaves a source of a workspace in a state. The moment of its
// last change moves only when the state does.
func (s *Sources) setState(ctx context.Context, workspaceID, id string, state SourceState) (Source, error) {
	workspace, ok := parseID(workspaceID)
	source, ok2 := parseID(id)
	if !ok || !ok2 {
		return Source{}, ErrSourceNotFound
	}
	changed, err := scanSource(s.pool.QueryRow(ctx,
		`UPDATE webhook_sources
		    SET state = $3, updated_at = CASE WHEN state = $3 THEN updated_at ELSE now() END
		  WHERE workspace_id = $1 AND id = $2
		 RETURNING `+sourceColumns, workspace, source, state))
	if errors.Is(err, pgx.ErrNoRows) {
		return Source{}, ErrSourceNotFound
	}
	if err != nil {
		return Source{}, fmt.Errorf("change the state of the source: %w", err)
	}
	return changed, nil
}

// Delete deletes a source of a workspace, row, secret and all: nothing it
// posts is taken again, its secret cannot be read again by anyone, and it
// leaves its room in the quota.
func (s *Sources) Delete(ctx context.Context, workspaceID, id string) error {
	workspace, ok := parseID(workspaceID)
	source, ok2 := parseID(id)
	if !ok || !ok2 {
		return ErrSourceNotFound
	}
	tag, err := s.pool.Exec(ctx,
		`DELETE FROM webhook_sources WHERE workspace_id = $1 AND id = $2`, workspace, source)
	if err != nil {
		return fmt.Errorf("delete the source: %w", err)
	}
	if tag.RowsAffected() == 0 {
		return ErrSourceNotFound
	}
	return nil
}

// Signing returns a source that takes messages and the secrets its messages
// may be signed with. It is asked with the identifier of the source alone,
// which is all a message names it by.
//
// A source that does not exist and one whose workspace is blocked are
// ErrSourceNotFound: nothing acts in a blocked workspace. A disabled one is
// ErrSourceDisabled, and its secret is not opened. A secret that does not
// open under the key of this process is ErrSealed.
func (s *Sources) Signing(ctx context.Context, id string) (Source, []Secret, error) {
	source, ok := parseID(id)
	if !ok {
		return Source{}, nil, ErrSourceNotFound
	}
	var (
		found  Source
		owner  pgtype.UUID
		sealed []byte
	)
	err := s.pool.QueryRow(ctx,
		`SELECT s.workspace_id, s.name, s.state, s.created_at, s.updated_at, s.sealed_secret
		   FROM webhook_sources s JOIN workspaces w ON w.id = s.workspace_id
		  WHERE s.id = $1 AND w.state = 'active'`, source,
	).Scan(&owner, &found.Name, &found.State, &found.CreatedAt, &found.UpdatedAt, &sealed)
	if errors.Is(err, pgx.ErrNoRows) {
		return Source{}, nil, ErrSourceNotFound
	}
	if err != nil {
		return Source{}, nil, fmt.Errorf("read the source: %w", err)
	}
	if found.State != SourceActive {
		return Source{}, nil, ErrSourceDisabled
	}
	secret, err := s.sealer.open(sealed, source.Bytes)
	if err != nil {
		return Source{}, nil, fmt.Errorf("open the secret of the source %s: %w", source, err)
	}
	found.ID, found.WorkspaceID = source.String(), owner.String()
	return found, []Secret{secret}, nil
}

// parseID reads an identifier of the database. One that is not well formed
// names nothing, which is how the caller treats it. The packages of the
// links and of the keys have the same few lines: sharing them would tie the
// packages for less than it saves.
func parseID(id string) (pgtype.UUID, bool) {
	var parsed pgtype.UUID
	if err := parsed.Scan(id); err != nil || !parsed.Valid {
		return pgtype.UUID{}, false
	}
	return parsed, true
}
