package migration

import "context"

func migrateV61(ctx context.Context, q querier) error {
	return q.Exec(ctx, `UPDATE jargons SET is_jargon = NULL
		WHERE is_jargon = FALSE AND is_complete = FALSE AND trim(coalesce(meaning, '')) = ''`)
}
