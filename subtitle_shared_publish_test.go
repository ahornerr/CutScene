package main

import (
	"context"
	"os"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
)

// CUTSCENE_TEST_POSTGRES_URL must point to a disposable database where the
// test user can create schemas. Each run uses and drops its own schema.
func TestSharedSubtitlePublicationPostgres(t *testing.T) {
	dsn := os.Getenv("CUTSCENE_TEST_POSTGRES_URL")
	if dsn == "" {
		t.Skip("set CUTSCENE_TEST_POSTGRES_URL to run PostgreSQL publication tests")
	}
	ctx := context.Background()
	admin, err := pgxpool.New(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer admin.Close()
	schema := "subtitle_test_" + uuid.NewString()[:8]
	if _, err := admin.Exec(ctx, `CREATE SCHEMA "`+schema+`"`); err != nil {
		t.Fatal(err)
	}
	defer admin.Exec(ctx, `DROP SCHEMA "`+schema+`" CASCADE`)
	config, err := pgxpool.ParseConfig(dsn)
	if err != nil {
		t.Fatal(err)
	}
	config.ConnConfig.RuntimeParams["search_path"] = schema + ",public"
	pool, err := pgxpool.NewWithConfig(ctx, config)
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()
	// Only columns used by the publication and abort queries are required.
	_, err = pool.Exec(ctx, `
CREATE TABLE subtitle_shared_sections (machine_identifier text, section_uuid text, state text, scan_id uuid, ready_scan_id uuid, ready boolean, ready_at timestamptz, PRIMARY KEY (machine_identifier, section_uuid));
CREATE TABLE subtitle_shared_sources (machine_identifier text, section_uuid text, scan_id uuid, rating_key text, media_id bigint, part_id bigint, subtitle_index integer);
CREATE TABLE subtitle_shared_chunks (machine_identifier text, section_uuid text, scan_id uuid, rating_key text, media_id bigint, part_id bigint, subtitle_index integer);
`)
	if err != nil {
		t.Fatal(err)
	}
	app := &Application{sharedCorpus: true, machineIdentifier: "machine", subtitleSearch: &subtitleSearchStore{pool: pool}}
	ready, stale, current := uuid.NewString(), uuid.NewString(), uuid.NewString()
	exec := func(sql string, args ...any) {
		t.Helper()
		if _, err := pool.Exec(ctx, sql, args...); err != nil {
			t.Fatal(err)
		}
	}
	exec(`INSERT INTO subtitle_shared_sections VALUES ('machine','section','ready',$1,$2,true,now())`, current, ready)
	for _, id := range []string{ready, stale, current} {
		exec(`INSERT INTO subtitle_shared_sources VALUES ('machine','section',$1,'item',1,1,1)`, id)
		exec(`INSERT INTO subtitle_shared_chunks VALUES ('machine','section',$1,'item',1,1,1)`, id)
	}
	check := func(wantReady string, wantCount int) {
		t.Helper()
		var gotReady string
		var count int
		if err := pool.QueryRow(ctx, `SELECT ready_scan_id::text FROM subtitle_shared_sections`).Scan(&gotReady); err != nil {
			t.Fatal(err)
		}
		if err := pool.QueryRow(ctx, `SELECT count(*) FROM subtitle_shared_chunks`).Scan(&count); err != nil {
			t.Fatal(err)
		}
		if gotReady != wantReady || count != wantCount {
			t.Fatalf("ready=%s chunks=%d; want %s, %d", gotReady, count, wantReady, wantCount)
		}
	}
	if err := app.publishSharedSubtitleScan(ctx, "section", stale); err == nil {
		t.Fatal("stale scan published")
	}
	check(ready, 3)
	if err := app.abortSharedSubtitleScan(ctx, "section", ready); err != nil {
		t.Fatal(err)
	}
	check(ready, 3)
	if err := app.abortSharedSubtitleScan(ctx, "section", stale); err != nil {
		t.Fatal(err)
	}
	check(ready, 2)
	// A row lock blocks garbage collection, but must not block committing the
	// visibility restoration or endanger the prior ready generation.
	lockTx, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer lockTx.Rollback(ctx)
	if _, err := lockTx.Exec(ctx, `SELECT 1 FROM subtitle_shared_chunks WHERE scan_id=$1 FOR UPDATE`, current); err != nil {
		t.Fatal(err)
	}
	if err := app.abortSharedSubtitleScan(ctx, "section", current); err == nil {
		t.Fatal("expected bounded garbage collection to fail on locked chunk")
	}
	var gotScan, gotReady string
	if err := pool.QueryRow(ctx, `SELECT scan_id::text, ready_scan_id::text FROM subtitle_shared_sections`).Scan(&gotScan, &gotReady); err != nil {
		t.Fatal(err)
	}
	if gotScan != ready || gotReady != ready {
		t.Fatalf("scan=%s ready=%s; want prior ready %s", gotScan, gotReady, ready)
	}
	check(ready, 2)
	if err := lockTx.Rollback(ctx); err != nil {
		t.Fatal(err)
	}
	// Restore the active generation for the publication rollback assertions.
	exec(`UPDATE subtitle_shared_sections SET scan_id=$1`, current)
	// Force the final delete to fail after the section update and chunk cleanup.
	exec(`CREATE FUNCTION fail_prune() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN RAISE EXCEPTION 'injected failure'; END $$`)
	exec(`CREATE TRIGGER fail_prune BEFORE DELETE ON subtitle_shared_sources FOR EACH ROW EXECUTE FUNCTION fail_prune()`)
	if err := app.publishSharedSubtitleScan(ctx, "section", current); err == nil {
		t.Fatal("expected injected prune failure")
	}
	check(ready, 2)
	exec(`DROP TRIGGER fail_prune ON subtitle_shared_sources`)
	if err := app.publishSharedSubtitleScan(ctx, "section", current); err != nil {
		t.Fatal(err)
	}
	check(current, 1)
}
