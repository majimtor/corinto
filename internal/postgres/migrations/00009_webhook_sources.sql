-- +goose Up

-- A quota of the workspace, like max_links and max_keys: the sources it
-- holds. The workspaces that already exist take the initial value of
-- PLAN.md section 9. The default is then dropped: whoever creates a
-- workspace gives the value, so that defaults have one source.
ALTER TABLE workspaces ADD COLUMN max_sources integer NOT NULL DEFAULT 5 CHECK (max_sources >= 0);
ALTER TABLE workspaces ALTER COLUMN max_sources DROP DEFAULT;

-- A webhook source: a system that reports conversions to a workspace
-- (PLAN.md section 6). It posts to an endpoint of its own, which the
-- identifier of this row names, and it is authenticated by the signature
-- of each message and by nothing else.
CREATE TABLE webhook_sources (
    id uuid PRIMARY KEY DEFAULT uuidv7(),
    workspace_id uuid NOT NULL REFERENCES workspaces (id),
    name text NOT NULL CHECK (name <> ''),
    -- A disabled source keeps its row and its secret, and what it posts is
    -- refused until it is enabled again. Deleting a source deletes its row.
    state text NOT NULL DEFAULT 'active' CHECK (state IN ('active', 'disabled')),
    -- The secret its messages are signed with, sealed with AES-256-GCM
    -- under a key that only the processes hold: whoever reads this table
    -- does not read a secret. It is a byte that names how the rest was
    -- sealed, 12 bytes drawn at random for each secret, the 32 of the
    -- secret and 16 that authenticate them. What is authenticated includes
    -- the identifier of this row, so that a sealed secret copied to another
    -- row does not open there.
    sealed_secret bytea NOT NULL,
    created_at timestamptz NOT NULL DEFAULT now(),
    -- The last time the source was changed.
    updated_at timestamptz NOT NULL DEFAULT now(),

    -- The one way of sealing there is. Another arrives with the migration
    -- that admits it here.
    CONSTRAINT webhook_sources_sealed_secret CHECK (
        octet_length(sealed_secret) = 61 AND get_byte(sealed_secret, 0) = 1
    ),
    CONSTRAINT webhook_sources_updated CHECK (updated_at >= created_at)
);

-- The sources of a workspace, the oldest first: what its list reads and
-- what its quota counts.
CREATE INDEX webhook_sources_workspace_id_idx ON webhook_sources (workspace_id, id);
