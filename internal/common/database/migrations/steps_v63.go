package migration

import (
	"context"
	"encoding/json"
	"fmt"
	"sort"
)

func migrateV63(ctx context.Context, q querier) error {
	statements := []string{
		"ALTER TABLE jargons ADD COLUMN contributing_chats TEXT",
		"ALTER TABLE jargons ADD COLUMN allow_update BOOLEAN NOT NULL DEFAULT TRUE",
		"CREATE TABLE jargon_snapshot_members (end_id INTEGER PRIMARY KEY, shift INTEGER NOT NULL, snapshot TEXT NOT NULL, chat TEXT UNIQUE)",
		"CREATE INDEX ix_jargon_snapshot_members_snapshot ON jargon_snapshot_members(snapshot)",
		"CREATE INDEX ix_jargon_snapshot_term ON jargons(scope_id,lower(trim(content))) WHERE scope_kind='snapshot'",
		"UPDATE jargons SET allow_update=FALSE WHERE created_by='MANUAL'",
		"UPDATE jargons SET is_complete=FALSE WHERE scope_kind='global' AND archived=FALSE AND allow_update=TRUE AND is_complete=TRUE",
	}
	if q.Dialect() == DialectPostgres {
		statements[2] = "CREATE TABLE jargon_snapshot_members (end_id BIGINT PRIMARY KEY, shift BIGINT NOT NULL, snapshot TEXT NOT NULL, chat TEXT UNIQUE)"
	}
	for _, statement := range statements {
		if err := q.Exec(ctx, statement); err != nil {
			return err
		}
	}
	if err := migrateJargonScopeInheritance(ctx, q); err != nil {
		return err
	}
	return q.Exec(ctx, `UPDATE jargons SET archived=TRUE, revision=revision+1
		WHERE archived=FALSE AND scope_kind='group' AND scope_id NOT IN (
			SELECT g.id FROM sharing_groups g JOIN sharing_group_capabilities c ON c.group_id=g.id
			WHERE g.enabled=TRUE AND c.enabled=TRUE AND c.capability='jargon')`)
}

func migrateJargonScopeInheritance(ctx context.Context, q querier) error {
	query := `WITH active AS (
			SELECT g.id FROM sharing_groups g JOIN sharing_group_capabilities cap ON cap.group_id=g.id
			WHERE g.enabled=TRUE AND cap.capability='jargon' AND cap.enabled=TRUE
		), members AS (
			SELECT m.group_id, m.session_id FROM sharing_group_members m JOIN active ON active.id=m.group_id
			UNION
			SELECT r.group_id, c.session_id FROM sharing_group_rules r JOIN active ON active.id=r.group_id
			JOIN chat_sessions c ON (r.platform='*' OR r.platform=c.platform)
				AND (r.rule_type='all' OR r.rule_type=CASE WHEN coalesce(c.group_id,'')!='' THEN 'group' ELSE 'private' END)
				AND (r.item_id='*' OR r.item_id=coalesce(nullif(c.group_id,''),c.user_id))
			UNION
			SELECT r.group_id, h.scope_id FROM sharing_group_rules r JOIN active ON active.id=r.group_id
			CROSS JOIN (SELECT DISTINCT scope_id FROM jargons WHERE scope_kind='chat' AND archived=FALSE) h
			WHERE r.platform='*' AND r.item_id='*' AND r.rule_type='all'
		), unique_chats AS (
			SELECT session_id FROM members GROUP BY session_id HAVING count(DISTINCT group_id)=1
		)
		SELECT m.group_id,m.session_id FROM members m JOIN unique_chats u ON u.session_id=m.session_id
		ORDER BY m.group_id,m.session_id`
	rows, err := q.Query(ctx, query)
	if err != nil {
		return fmt.Errorf("读取黑话相通组成员失败: %w", err)
	}
	groupChats := make(map[string][]string)
	for rows.Next() {
		var groupID, chatID string
		if err := rows.Scan(&groupID, &chatID); err != nil {
			rows.Close()
			return fmt.Errorf("读取黑话相通组成员失败: %w", err)
		}
		groupChats[groupID] = append(groupChats[groupID], chatID)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return fmt.Errorf("读取黑话相通组成员失败: %w", err)
	}
	if err := rows.Close(); err != nil {
		return err
	}
	groupIDs := make([]string, 0, len(groupChats))
	for groupID := range groupChats {
		groupIDs = append(groupIDs, groupID)
	}
	sort.Strings(groupIDs)
	for _, groupID := range groupIDs {
		chats := groupChats[groupID]
		if err := inheritJargonMigrationGroup(ctx, q, groupID, chats); err != nil {
			return fmt.Errorf("继承黑话相通组 %q 失败: %w", groupID, err)
		}
	}
	return nil
}

func inheritJargonMigrationGroup(ctx context.Context, q querier, groupID string, chats []string) error {
	temporaryTables := []string{
		`CREATE TEMP TABLE jargon_migration_chats (session_id TEXT PRIMARY KEY)`,
		`CREATE TEMP TABLE jargon_join_sources (id BIGINT NOT NULL, term TEXT NOT NULL)`,
	}
	for _, statement := range temporaryTables {
		if err := q.Exec(ctx, statement); err != nil {
			return err
		}
	}
	for _, chat := range chats {
		if err := q.Exec(ctx, "INSERT INTO jargon_migration_chats(session_id) VALUES(?) ON CONFLICT(session_id) DO NOTHING", chat); err != nil {
			return err
		}
	}
	if err := q.Exec(ctx, `INSERT INTO jargon_join_sources(id,term)
		SELECT id,lower(trim(content)) FROM jargons
		WHERE archived=FALSE AND scope_kind='chat' AND scope_id IN (SELECT session_id FROM jargon_migration_chats)
		UNION
		SELECT id,lower(trim(content)) FROM jargons
		WHERE archived=FALSE AND scope_kind='group' AND scope_id=?`, groupID); err != nil {
		return err
	}
	if err := q.Exec(ctx, `CREATE INDEX IF NOT EXISTS ix_jargon_join_sources_term ON jargon_join_sources(term)`); err != nil {
		return err
	}
	if err := q.Exec(ctx, `CREATE TEMP TABLE jargon_winners AS
		SELECT id,term,scope_kind FROM (
			SELECT j.id,s.term,j.scope_kind,row_number() OVER (PARTITION BY s.term ORDER BY
				(j.allow_update=FALSE) DESC,
				(j.is_jargon IS TRUE AND trim(j.meaning)!='') DESC,
				(j.is_jargon IS NOT NULL) DESC,
				(j.scope_kind='group') DESC,j.count DESC,j.id DESC) AS priority
			FROM jargon_join_sources s JOIN jargons j ON j.id=s.id
		) ranked WHERE priority=1`); err != nil {
		return err
	}
	if err := q.Exec(ctx, `INSERT INTO jargons(content,meaning,session_id_dict,count,is_jargon,is_complete,is_global,
		last_inference_count,created_timestamp,updated_timestamp,created_by,allow_update,scope_kind,scope_id,baseline_id,archived,revision)
		SELECT j.content,j.meaning,j.session_id_dict,j.count,j.is_jargon,j.is_complete,FALSE,
		j.last_inference_count,j.created_timestamp,j.updated_timestamp,j.created_by,j.allow_update,
		'group',?,coalesce(j.baseline_id,j.id),FALSE,0
		FROM jargon_winners w JOIN jargons j ON j.id=w.id WHERE w.scope_kind!='group'`, groupID); err != nil {
		return err
	}
	if err := q.Exec(ctx, `UPDATE jargons SET archived=TRUE,revision=revision+1
		WHERE id IN (SELECT id FROM jargon_join_sources) AND scope_kind!='snapshot'
		AND id NOT IN (SELECT id FROM jargon_winners WHERE scope_kind='group')`); err != nil {
		return err
	}
	if err := q.Exec(ctx, `INSERT INTO jargon_evidence_links(jargon_id,record_id)
		SELECT g.id,e.record_id FROM jargon_winners w
		JOIN jargon_join_sources s ON s.term=w.term
		JOIN jargons source ON source.id=s.id
		JOIN jargon_evidence_links e ON e.jargon_id=source.id
		JOIN jargons g ON g.scope_kind='group' AND g.scope_id=? AND lower(trim(g.content))=w.term
		ON CONFLICT(jargon_id,record_id) DO NOTHING`, groupID); err != nil {
		return err
	}
	if q.Dialect() == DialectPostgres {
		if err := q.Exec(ctx, `UPDATE jargons AS target SET contributing_chats=owners.chats
			FROM (SELECT s.term,json_agg(DISTINCT source.scope_id)::text AS chats
				FROM jargon_join_sources s JOIN jargons source ON source.id=s.id
				WHERE source.scope_kind='chat' GROUP BY s.term) owners
			WHERE target.scope_kind='group' AND target.scope_id=? AND lower(trim(target.content))=owners.term`, groupID); err != nil {
			return err
		}
	} else {
		if err := updateMigrationContributingChats(ctx, q, groupID); err != nil {
			return err
		}
	}
	if err := q.Exec(ctx, `UPDATE jargons SET revision=revision+1
		WHERE id IN (SELECT id FROM jargon_winners WHERE scope_kind='group')`); err != nil {
		return err
	}
	for _, statement := range []string{
		"DROP TABLE jargon_winners",
		"DROP TABLE jargon_join_sources",
		"DROP TABLE jargon_migration_chats",
	} {
		if err := q.Exec(ctx, statement); err != nil {
			return err
		}
	}
	return nil
}

func updateMigrationContributingChats(ctx context.Context, q querier, groupID string) error {
	rows, err := q.Query(ctx, `SELECT s.term AS term,source.scope_id AS chat
		FROM jargon_join_sources s JOIN jargons source ON source.id=s.id
		WHERE source.scope_kind='chat'`)
	if err != nil {
		return err
	}
	owners := make(map[string]map[string]struct{})
	for rows.Next() {
		var term, chat string
		if err := rows.Scan(&term, &chat); err != nil {
			rows.Close()
			return err
		}
		if owners[term] == nil {
			owners[term] = make(map[string]struct{})
		}
		owners[term][chat] = struct{}{}
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return err
	}
	if err := rows.Close(); err != nil {
		return err
	}
	targets, err := q.Query(ctx, `SELECT id,lower(trim(content)) FROM jargons
		WHERE scope_kind='group' AND scope_id=?`, groupID)
	if err != nil {
		return err
	}
	type targetRow struct {
		id   int64
		term string
	}
	targetList := make([]targetRow, 0)
	for targets.Next() {
		var row targetRow
		if err := targets.Scan(&row.id, &row.term); err != nil {
			targets.Close()
			return err
		}
		targetList = append(targetList, row)
	}
	if err := targets.Err(); err != nil {
		targets.Close()
		return err
	}
	if err := targets.Close(); err != nil {
		return err
	}
	for _, target := range targetList {
		chats := make([]string, 0, len(owners[target.term]))
		for chat := range owners[target.term] {
			chats = append(chats, chat)
		}
		sort.Strings(chats)
		raw, err := json.Marshal(chats)
		if err != nil {
			return err
		}
		if err := q.Exec(ctx, "UPDATE jargons SET contributing_chats=? WHERE id=?", string(raw), target.id); err != nil {
			return err
		}
	}
	return nil
}
