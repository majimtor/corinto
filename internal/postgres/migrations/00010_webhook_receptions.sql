-- +goose Up

-- A receipt: the record of a reception, which is a request to the endpoint
-- of a source (docs/delivery-semantics.md, section "Conversions"). It says
-- when the reception came, to which source, under which identifier, how
-- large it was, what became of it and why. A reception refused before its
-- body is read leaves none: webhook_reception_counts counts it.
CREATE TABLE webhook_receipts (
    id uuid PRIMARY KEY DEFAULT uuidv7(),
    -- A source that is deleted takes its receipts with it.
    source_id uuid NOT NULL REFERENCES webhook_sources (id) ON DELETE CASCADE,
    workspace_id uuid NOT NULL REFERENCES workspaces (id),
    received_at timestamptz NOT NULL,
    -- The identifier of the message, which stays the same however many
    -- times the message is sent. Empty when the reception was refused for
    -- its headers: nothing in them is known to be an identifier.
    message_id text CHECK (message_id <> '' AND length(message_id) <= 256),
    -- The size of the body, in bytes. The body itself is not kept.
    body_bytes integer NOT NULL CHECK (body_bytes >= 0),
    -- The enumerations are code, not rows, repeated here as in event_inbox.
    outcome text NOT NULL CHECK (outcome IN ('accepted', 'duplicate', 'refused')),
    -- Why a refused reception was: the code its sender was answered with.
    reason text CHECK (
        reason IN ('webhook_headers_invalid', 'signature_invalid', 'timestamp_out_of_tolerance', 'payload_invalid')
    ),
    -- What an accepted reception reported, and nothing of any other: the
    -- link it names, which has the form of an identifier and may be that of
    -- no link, the kind, the UTC day the conversion occurred on and how
    -- many conversions the message stands for.
    link_id uuid,
    kind text CHECK (kind <> '' AND length(kind) <= 40),
    day date,
    conversions integer CHECK (conversions > 0),
    -- Whether it was counted for that link. It was not when the workspace
    -- of the source has no such link, or has deleted it.
    attributed boolean,

    CONSTRAINT webhook_receipts_reason CHECK ((outcome = 'refused') = (reason IS NOT NULL)),
    CONSTRAINT webhook_receipts_message_id
        CHECK ((reason IS NOT DISTINCT FROM 'webhook_headers_invalid') = (message_id IS NULL)),
    CONSTRAINT webhook_receipts_reported CHECK (
        num_nonnulls(link_id, kind, day, conversions, attributed) = CASE WHEN outcome = 'accepted' THEN 5 ELSE 0 END
    )
);

-- The pair of source and identifier is unique among the accepted
-- receptions, so that a message counts once however many times it is sent
-- (statement C2). The receipts of the duplicates and of the refused repeat
-- an identifier freely: a refused reception takes none (statement C4).
CREATE UNIQUE INDEX webhook_receipts_accepted_key ON webhook_receipts (source_id, message_id)
    WHERE outcome = 'accepted';

-- The receipts of a source in the order they came: what the deletion of a
-- source finds them by, and what a list of them reads.
CREATE INDEX webhook_receipts_source_id_idx ON webhook_receipts (source_id, id);

-- The conversions of a link: how many of a kind its sources reported for a
-- UTC day (PLAN.md section 5). A row is the sum of the receipts attributed
-- to its link, day and kind, and it is written by the transaction that
-- writes each of them (statement C1). The form of a kind is a rule of the
-- contract; here it is only bounded.
CREATE TABLE conversion_daily (
    link_id uuid NOT NULL REFERENCES links (id),
    workspace_id uuid NOT NULL REFERENCES workspaces (id),
    day date NOT NULL,
    kind text NOT NULL CHECK (kind <> '' AND length(kind) <= 40),
    conversions bigint NOT NULL CHECK (conversions > 0),

    PRIMARY KEY (link_id, day, kind)
);

-- The receptions refused before their body is read, which leave no receipt:
-- how many a source had in a UTC day, for each reason. The day is the one
-- they came on.
CREATE TABLE webhook_reception_counts (
    day date NOT NULL,
    -- Empty for the receptions to a source that does not exist, which are
    -- of no workspace either. A source that is deleted takes its counts
    -- with it, like its receipts.
    source_id uuid REFERENCES webhook_sources (id) ON DELETE CASCADE,
    workspace_id uuid REFERENCES workspaces (id),
    reason text NOT NULL CHECK (reason IN ('source_not_found', 'source_disabled', 'body_too_large', 'rate_limited')),
    receptions bigint NOT NULL CHECK (receptions > 0),

    CONSTRAINT webhook_reception_counts_key UNIQUE NULLS NOT DISTINCT (day, source_id, reason),
    CONSTRAINT webhook_reception_counts_owner CHECK (
        (reason = 'source_not_found') = (source_id IS NULL) AND (source_id IS NULL) = (workspace_id IS NULL)
    )
);
