package migration

import "context"

func migrateV60(ctx context.Context, q querier) error {
	return q.Exec(ctx, "ALTER TABLE images ADD COLUMN is_locked BOOLEAN NOT NULL DEFAULT FALSE")
}
