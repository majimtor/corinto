package webhook

import (
	"context"
	"fmt"

	"github.com/jackc/pgx/v5"
)

// DeleteDemoSources deletes the sources of a demo workspace, rows and all,
// for the seed that is about to delete the workspace. Their receipts and
// the counts of their receptions go with them, as they do with any source
// that is deleted. The sources of a workspace that is not a demo are left
// as they are.
func DeleteDemoSources(ctx context.Context, tx pgx.Tx, workspaceID string) error {
	_, err := tx.Exec(ctx,
		`DELETE FROM webhook_sources WHERE workspace_id = $1::uuid AND (SELECT demo FROM workspaces WHERE id = $1::uuid)`, workspaceID)
	if err != nil {
		return fmt.Errorf("delete the sources of a demo workspace: %w", err)
	}
	return nil
}

// DeleteDemoConversions deletes the conversions counted for the links of a
// demo workspace, for the seed that is about to delete the workspace and
// its links. Deleting a source leaves its conversions counted, so they are
// deleted here. The conversions of a workspace that is not a demo are left
// as they are.
func DeleteDemoConversions(ctx context.Context, tx pgx.Tx, workspaceID string) error {
	_, err := tx.Exec(ctx,
		`DELETE FROM conversion_daily WHERE workspace_id = $1::uuid AND (SELECT demo FROM workspaces WHERE id = $1::uuid)`, workspaceID)
	if err != nil {
		return fmt.Errorf("delete the conversions of a demo workspace: %w", err)
	}
	return nil
}
