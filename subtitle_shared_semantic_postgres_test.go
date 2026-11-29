package main

import (
	"context"
	"os"
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"
	pgvector "github.com/pgvector/pgvector-go"
)

func TestSharedSemanticRetrievalPostgres(t *testing.T) {
	dsn := os.Getenv("CUTSCENE_TEST_POSTGRES_URL")
	if dsn == "" {
		t.Skip("set CUTSCENE_TEST_POSTGRES_URL to a disposable pgvector database")
	}
	ctx := context.Background()
	cfg, err := pgxpool.ParseConfig(dsn)
	if err != nil {
		t.Fatal(err)
	}
	cfg.MaxConns = 1
	pool, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()
	_, err = pool.Exec(ctx, `
CREATE TEMP TABLE subtitle_shared_chunks (machine_identifier text, section_uuid text, section_key text,
 scan_id text, rating_key text, media_id bigint, part_id bigint, subtitle_index int,
 start_ms bigint, end_ms bigint, embedding vector(2));
CREATE TEMP TABLE subtitle_shared_sections (machine_identifier text, section_uuid text,
 state text, scan_id text, ready_scan_id text, section_type text);
CREATE TEMP TABLE subtitle_shared_sources (machine_identifier text, section_uuid text,
 scan_id text, rating_key text, media_id bigint, part_id bigint, subtitle_index int, chunk_count int);
INSERT INTO subtitle_shared_sections VALUES ('m','s','scanning','active','ready','movie'),
 ('m','failed','failed','active',NULL,'movie');
INSERT INTO subtitle_shared_chunks VALUES
 ('m','s','1','active','active',1,1,0,0,1,'[1,0]'),
 ('m','s','1','ready','fallback',2,2,0,0,1,'[1,0.1]'),
 ('m','s','1','ready','replaced',3,3,0,0,1,'[1,0.2]'),
 ('m','s','1','active','replaced',3,3,0,0,1,'[1,0.3]'),
 ('m','s','1','stale','stale',4,4,0,0,1,'[1,0.4]'),
 ('m','s','1','active','zero',5,5,0,0,1,'[1,0.5]'),
 ('other','s','1','active','other',6,6,0,0,1,'[1,0]'),
 ('m','wrong','1','active','wrong',7,7,0,0,1,'[1,0]'),
 ('m','failed','1','active','failed',8,8,0,0,1,'[1,0]');
INSERT INTO subtitle_shared_sources SELECT machine_identifier,section_uuid,scan_id,rating_key,
 media_id,part_id,subtitle_index,CASE WHEN rating_key='zero' THEN 0 ELSE 1 END FROM subtitle_shared_chunks;
CREATE INDEX ON subtitle_shared_chunks USING hnsw (embedding vector_cosine_ops);`)
	if err != nil {
		t.Fatal(err)
	}
	vector := pgvector.NewVector([]float32{1, 0})
	var before, after string
	if err := pool.QueryRow(ctx, `SELECT current_setting('hnsw.ef_search')`).Scan(&before); err != nil {
		t.Fatal(err)
	}
	got, err := retrieveSharedSemanticCandidates(ctx, pool, vector, "m", []string{"s", "failed"})
	if err != nil {
		t.Fatal(err)
	}
	if err := pool.QueryRow(ctx, `SELECT current_setting('hnsw.ef_search')`).Scan(&after); err != nil || before != after {
		t.Fatalf("connection GUC leaked: before=%q after=%q err=%v", before, after, err)
	}
	if len(got) != 3 || got[0].RatingKey != "active" || got[1].RatingKey != "fallback" || got[2].RatingKey != "replaced" || got[2].ScanID != "active" {
		t.Fatalf("unexpected candidates: %+v", got)
	}
	// Tiny fixtures need not choose HNSW. Record the actual plan for inspection.
	rows, err := pool.Query(ctx, "EXPLAIN "+sharedSemanticQuery, vector, "m", []string{"s"}, 800, maxSharedSubtitleCandidates)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	for rows.Next() {
		var line string
		if err := rows.Scan(&line); err != nil {
			t.Fatal(err)
		}
		t.Log(line)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
}
