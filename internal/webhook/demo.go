package webhook

import (
	"context"
	"fmt"

	"github.com/jackc/pgx/v5"
)

// DeleteDemoSources deletes the sources of a demo workspace, rows and all,
// for the seed that is about to delete the workspace. The sources of a
// workspace that is not a demo are left as they are.
func DeleteDemoSources(ctx context.Context, tx pgx.Tx, workspaceID string) error {
	_, err := tx.Exec(ctx,
		`DELETE FROM webhook_sources WHERE workspace_id = $1::uuid AND (SELECT demo FROM workspaces WHERE id = $1::uuid)`, workspaceID)
	if err != nil {
		return fmt.Errorf("delete the sources of a demo workspace: %w", err)
	}
	return nil
}
