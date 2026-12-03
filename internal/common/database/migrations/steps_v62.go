package migration

import "context"

func migrateV62(ctx context.Context, q querier) error {
	if q.Dialect() != DialectSQLite {
		return migrateV62Postgres(ctx, q)
	}
	statements := []string{
		"ALTER TABLE jargons ADD COLUMN scope_kind TEXT NOT NULL DEFAULT 'chat'",
		"ALTER TABLE jargons ADD COLUMN scope_id TEXT NOT NULL DEFAULT ''",
		"ALTER TABLE jargons ADD COLUMN baseline_id INTEGER",
		"ALTER TABLE jargons ADD COLUMN archived BOOLEAN NOT NULL DEFAULT FALSE",
		"ALTER TABLE jargons ADD COLUMN revision INTEGER NOT NULL DEFAULT 0",
		`CREATE TABLE jargon_learning_records (
			id INTEGER PRIMARY KEY, content TEXT NOT NULL, session_id TEXT, scope_kind TEXT NOT NULL,
			scope_id TEXT NOT NULL, evidence TEXT, excerpt TEXT NOT NULL DEFAULT '', recorded_at DATETIME)`,
		`CREATE TABLE jargon_evidence_links (
			jargon_id INTEGER NOT NULL REFERENCES jargons(id),
			record_id INTEGER NOT NULL REFERENCES jargon_learning_records(id), PRIMARY KEY(jargon_id,record_id))`,
		`CREATE INDEX ix_jargon_evidence_links_record_id ON jargon_evidence_links(record_id)`,
		`CREATE TABLE jargon_deferred_learning (
			record_id INTEGER PRIMARY KEY REFERENCES jargon_learning_records(id) ON DELETE CASCADE,
			source_session_id TEXT NOT NULL, needs_dispatch BOOLEAN NOT NULL DEFAULT TRUE)`,
		`CREATE INDEX ix_jargon_deferred_learning_source_session_id ON jargon_deferred_learning(source_session_id)`,
		`UPDATE jargons SET archived=TRUE,baseline_id=id,scope_kind='baseline',scope_id=CAST(id AS TEXT)`,
		`CREATE TEMP TABLE jargon_targets AS
			SELECT id AS source,'global' AS kind,'' AS target FROM jargons WHERE is_global
			UNION ALL SELECT j.id,'chat',e.key FROM jargons j,json_each(
				CASE WHEN json_valid(j.session_id_dict) THEN j.session_id_dict ELSE '{}' END) e
				WHERE NOT j.is_global AND typeof(e.key)='text' AND trim(e.key)!=''`,
		`INSERT INTO jargon_learning_records(id,content,session_id,scope_kind,scope_id,evidence,excerpt,recorded_at)
			SELECT j.id,j.content,CASE WHEN COUNT(t.source)=1 AND MIN(t.kind)='chat' THEN MIN(t.target) END,
				'baseline',CAST(j.id AS TEXT),j.evidence_messages,'',NULL
			FROM jargons j LEFT JOIN jargon_targets t ON t.source=j.id
			WHERE j.evidence_messages IS NOT NULL GROUP BY j.id`,
		`INSERT INTO jargons(content,meaning,session_id_dict,count,is_jargon,is_complete,is_global,last_inference_count,
			created_timestamp,updated_timestamp,created_by,scope_kind,scope_id,baseline_id,archived)
			SELECT j.content,j.meaning,j.session_id_dict,j.count,j.is_jargon,j.is_complete,j.is_global,j.last_inference_count,
			j.created_timestamp,j.updated_timestamp,j.created_by,t.kind,t.target,j.id,
			ROW_NUMBER() OVER(PARTITION BY lower(trim(j.content)),t.kind,t.target
				ORDER BY (j.is_jargon IS TRUE AND trim(j.meaning)!='') DESC,j.count DESC,j.id DESC)>1
			FROM jargon_targets t JOIN jargons j ON j.id=t.source`,
		`INSERT INTO jargon_evidence_links SELECT j.id,j.baseline_id FROM jargons j
			JOIN jargon_learning_records r ON r.id=j.baseline_id WHERE j.scope_kind IN ('chat','group','global')`,
		`CREATE UNIQUE INDEX ux_jargon_active_scope ON jargons(scope_kind,scope_id,lower(trim(content))) WHERE archived=FALSE`,
		`CREATE INDEX ix_jargon_scope_term ON jargons(scope_kind,scope_id,lower(trim(content)))`,
		`DROP TABLE jargon_targets`,
	}
	for _, statement := range statements {
		if err := q.Exec(ctx, statement); err != nil {
			return err
		}
	}
	return nil
}

func migrateV62Postgres(ctx context.Context, q querier) error {
	statements := []string{
		"ALTER TABLE jargons ADD COLUMN scope_kind TEXT NOT NULL DEFAULT 'chat'",
		"ALTER TABLE jargons ADD COLUMN scope_id TEXT NOT NULL DEFAULT ''",
		"ALTER TABLE jargons ADD COLUMN baseline_id BIGINT",
		"ALTER TABLE jargons ADD COLUMN archived BOOLEAN NOT NULL DEFAULT FALSE",
		"ALTER TABLE jargons ADD COLUMN revision INTEGER NOT NULL DEFAULT 0",
		`CREATE TABLE jargon_learning_records (
			id BIGINT PRIMARY KEY, content TEXT NOT NULL, session_id TEXT, scope_kind TEXT NOT NULL,
			scope_id TEXT NOT NULL, evidence TEXT, excerpt TEXT NOT NULL DEFAULT '', recorded_at TIMESTAMP)`,
		`CREATE TABLE jargon_evidence_links (
			jargon_id BIGINT NOT NULL REFERENCES jargons(id), record_id BIGINT NOT NULL REFERENCES jargon_learning_records(id),
			PRIMARY KEY(jargon_id,record_id))`,
		`CREATE INDEX ix_jargon_evidence_links_record_id ON jargon_evidence_links(record_id)`,
		`CREATE TABLE jargon_deferred_learning (
			record_id BIGINT PRIMARY KEY REFERENCES jargon_learning_records(id) ON DELETE CASCADE,
			source_session_id TEXT NOT NULL, needs_dispatch BOOLEAN NOT NULL DEFAULT TRUE)`,
		`CREATE INDEX ix_jargon_deferred_learning_source_session_id ON jargon_deferred_learning(source_session_id)`,
		`UPDATE jargons SET archived=TRUE,baseline_id=id,scope_kind='baseline',scope_id=id::text`,
		`CREATE TEMP TABLE jargon_targets AS
			SELECT id AS source,'global' AS kind,'' AS target FROM jargons WHERE is_global
			UNION ALL SELECT j.id,'chat',e.key FROM jargons j CROSS JOIN LATERAL jsonb_each_text(
				CASE WHEN jsonb_typeof(j.session_id_dict::jsonb)='object' THEN j.session_id_dict::jsonb ELSE '{}'::jsonb END) e
				WHERE NOT j.is_global AND trim(e.key)!=''`,
		`INSERT INTO jargon_learning_records(id,content,session_id,scope_kind,scope_id,evidence,excerpt,recorded_at)
			SELECT j.id,j.content,CASE WHEN COUNT(t.source)=1 AND MIN(t.kind)='chat' THEN MIN(t.target) END,
				'baseline',j.id::text,j.evidence_messages,'',NULL
			FROM jargons j LEFT JOIN jargon_targets t ON t.source=j.id
			WHERE j.evidence_messages IS NOT NULL GROUP BY j.id`,
		`INSERT INTO jargons(content,meaning,session_id_dict,count,is_jargon,is_complete,is_global,last_inference_count,
			created_timestamp,updated_timestamp,created_by,scope_kind,scope_id,baseline_id,archived)
			SELECT j.content,j.meaning,j.session_id_dict,j.count,j.is_jargon,j.is_complete,j.is_global,j.last_inference_count,
			j.created_timestamp,j.updated_timestamp,j.created_by,t.kind,t.target,j.id,
			ROW_NUMBER() OVER(PARTITION BY lower(trim(j.content)),t.kind,t.target
				ORDER BY (j.is_jargon IS TRUE AND trim(j.meaning)!='') DESC,j.count DESC,j.id DESC)>1
			FROM jargon_targets t JOIN jargons j ON j.id=t.source`,
		`INSERT INTO jargon_evidence_links SELECT j.id,j.baseline_id FROM jargons j
			JOIN jargon_learning_records r ON r.id=j.baseline_id WHERE j.scope_kind IN ('chat','group','global')`,
		`CREATE UNIQUE INDEX ux_jargon_active_scope ON jargons(scope_kind,scope_id,lower(trim(content))) WHERE archived=FALSE`,
		`CREATE INDEX ix_jargon_scope_term ON jargons(scope_kind,scope_id,lower(trim(content)))`,
		`DROP TABLE jargon_targets`,
	}
	for _, statement := range statements {
		if err := q.Exec(ctx, statement); err != nil {
			return err
		}
	}
	return nil
}
