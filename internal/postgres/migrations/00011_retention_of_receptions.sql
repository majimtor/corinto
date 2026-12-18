-- +goose Up

-- What the daily run deletes of the receptions (PLAN.md section 5): the
-- receipts that have been kept for their time, which is as long as the
-- identifier of a message is remembered, and the conversions and the
-- counts of the days whose aggregates are due. The same run erases the
-- figures of the links that were deleted.

-- The receipts by the moment they arrived, whatever their source: what a
-- run deletes, the oldest first.
CREATE INDEX webhook_receipts_received_at_idx ON webhook_receipts (received_at);

-- The receipts of a source by the moment they arrived: what the counts of
-- its days are read from.
CREATE INDEX webhook_receipts_source_id_received_at_idx ON webhook_receipts (source_id, received_at);

-- What a run deleted of each, next to the rest of what it deleted. The
-- last is the rows of the figures of links that were deleted, from every
-- table that holds some: they were not due, and are counted apart.
ALTER TABLE retention_runs
    ADD COLUMN receipts bigint NOT NULL DEFAULT 0 CHECK (receipts >= 0),
    ADD COLUMN conversion_rows bigint NOT NULL DEFAULT 0 CHECK (conversion_rows >= 0),
    ADD COLUMN reception_counts bigint NOT NULL DEFAULT 0 CHECK (reception_counts >= 0),
    ADD COLUMN erased_rows bigint NOT NULL DEFAULT 0 CHECK (erased_rows >= 0);
