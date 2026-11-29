package main

import (
	"context"
	"os"
	"reflect"
	"strings"
	"testing"

	"github.com/LukeHagar/plexgo/models/components"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
)

func cueTestSource() (*components.Metadata, *components.Media, *components.Part) {
	m := &components.Metadata{Media: []components.Media{{ID: 1, Part: []components.Part{{ID: 2, Stream: []components.Stream{{ID: 3, StreamType: 3, Codec: "srt", Key: "/secret"}}}}}}}
	return m, &m.Media[0], &m.Media[0].Part[0]
}

func TestSubtitleCueRevision(t *testing.T) {
	metadata, media, part := cueTestSource()
	original := subtitleCueRevision(metadata, media, part, 0)
	if original == "" || strings.Contains(original, "secret") {
		t.Fatal("invalid revision", original)
	}
	part.Stream[0].Key = "/other"
	if subtitleCueRevision(metadata, media, part, 0) == original {
		t.Fatal("stream key did not change revision")
	}
	part.Stream[0].Codec = "pgs"
	if subtitleCueRevision(metadata, media, part, 0) != "" {
		t.Fatal("unsupported track accepted")
	}
}

func TestSubtitleCueStorePostgres(t *testing.T) {
	dsn := os.Getenv("CUTSCENE_TEST_POSTGRES_URL")
	if dsn == "" {
		t.Skip("set CUTSCENE_TEST_POSTGRES_URL to run PostgreSQL cue cache tests")
	}
	ctx := context.Background()
	admin, err := pgxpool.New(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer admin.Close()
	schema := "cue_test_" + uuid.NewString()[:8]
	if _, err = admin.Exec(ctx, `CREATE SCHEMA "`+schema+`"`); err != nil {
		t.Fatal(err)
	}
	defer admin.Exec(ctx, `DROP SCHEMA "`+schema+`" CASCADE`)
	cfg, err := pgxpool.ParseConfig(dsn)
	if err != nil {
		t.Fatal(err)
	}
	cfg.ConnConfig.RuntimeParams["search_path"] = schema + ",public"
	pool1, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer pool1.Close()
	pool2, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer pool2.Close()
	sql := subtitleSearchSchema(1)
	sql = sql[strings.Index(sql, "CREATE TABLE IF NOT EXISTS subtitle_cue_cache"):]
	if _, err = pool1.Exec(ctx, sql); err != nil {
		t.Fatal(err)
	}
	app1 := &Application{machineIdentifier: "machine", subtitleSearch: &subtitleSearchStore{pool: pool1}}
	app2 := &Application{machineIdentifier: "machine", subtitleSearch: &subtitleSearchStore{pool: pool2}}
	auth := func(id string) context.Context {
		return ContextWithUser(ContextWithAuthToken(ctx, "token"), User{Uuid: id})
	}
	m, media, part := cueTestSource()
	if present, known := app1.subtitleCuesPresent(auth("one"), "rating", m, media, part, 0); !known || present {
		t.Fatalf("missing cue presence: present=%v known=%v", present, known)
	}
	entries := []SubtitleEntry{{Start: 100, End: 200, Text: "hello"}}
	app1.storeSubtitleCues(auth("one"), "rating", m, media, part, 0, entries)
	if present, known := app1.subtitleCuesPresent(auth("one"), "rating", m, media, part, 0); !known || !present {
		t.Fatalf("stored cue presence: present=%v known=%v", present, known)
	}
	if _, known := app1.subtitleCuesPresent(ctx, "rating", m, media, part, 0); known {
		t.Fatal("unauthorized cue presence check reported a known result")
	}
	if got, ok := app2.readStoredSubtitleCues(auth("one"), "rating", m, media, part, 0); !ok || !reflect.DeepEqual(got, entries) {
		t.Fatalf("roundtrip: %#v %v", got, ok)
	}
	for _, bad := range []context.Context{ctx, auth("two"), ContextWithUser(ctx, User{Uuid: "one"}), ContextWithAuthToken(ctx, "token")} {
		if _, ok := app2.readStoredSubtitleCues(bad, "rating", m, media, part, 0); ok {
			t.Fatal("unauthorized hit")
		}
	}
	part.Stream[0].Key = "/changed"
	if present, known := app1.subtitleCuesPresent(auth("one"), "rating", m, media, part, 0); !known || present {
		t.Fatalf("revision mismatch presence: present=%v known=%v", present, known)
	}
	if _, ok := app2.readStoredSubtitleCues(auth("one"), "rating", m, media, part, 0); ok {
		t.Fatal("revision mismatch hit")
	}
	app1.storeSubtitleCues(auth("one"), "rating", m, media, part, 0, nil)
	if got, ok := app2.readStoredSubtitleCues(auth("one"), "rating", m, media, part, 0); !ok || got == nil || len(got) != 0 {
		t.Fatalf("empty: %#v %v", got, ok)
	}
	app2.machineIdentifier = "other"
	if _, ok := app2.readStoredSubtitleCues(auth("one"), "rating", m, media, part, 0); ok {
		t.Fatal("machine mismatch hit")
	}
	app2.machineIdentifier = "machine"
	if _, err = pool1.Exec(ctx, `UPDATE subtitle_cue_cache SET stored_at=NOW()-INTERVAL '31 days'`); err != nil {
		t.Fatal(err)
	}
	if _, ok := app2.readStoredSubtitleCues(auth("one"), "rating", m, media, part, 0); ok {
		t.Fatal("expired cue hit")
	}
	app1.storeSubtitleCues(auth("one"), "fresh", m, media, part, 0, entries)
	app1.storeSubtitleCues(auth("one"), "oversized", m, media, part, 0, []SubtitleEntry{{Text: strings.Repeat("x", subtitleCueMaxBytes)}, {Text: "x"}})
	app1.storeSubtitleCues(auth("one"), "encoded-oversized", m, media, part, 0, []SubtitleEntry{{Text: strings.Repeat(`"`, subtitleCueMaxBytes/2)}})
	for _, key := range []string{"oversized", "encoded-oversized"} {
		if _, ok := app2.readStoredSubtitleCues(auth("one"), key, m, media, part, 0); ok {
			t.Fatalf("oversized track stored: %s", key)
		}
	}
	var count int
	if err = pool1.QueryRow(ctx, `SELECT count(*) FROM subtitle_cue_cache WHERE rating_key='rating'`).Scan(&count); err != nil || count != 0 {
		t.Fatalf("expired row not removed: %d, %v", count, err)
	}
	// Insert older rows in one statement so the next admission must evict
	// exactly one row and retain the newly written track.
	_, err = pool1.Exec(ctx, `INSERT INTO subtitle_cue_cache
 (machine_identifier,caller_id,rating_key,media_id,part_id,subtitle_index,revision,cues,logical_bytes,stored_at)
 SELECT 'machine','fixture','fixture-' || n,1,2,0,'r',convert_to('[]','UTF8'),2,
 NOW() - (n || ' seconds')::interval FROM generate_series(1,$1) n`, subtitleCueGlobalRows)
	if err != nil {
		t.Fatal(err)
	}
	app1.storeSubtitleCues(auth("one"), "newest", m, media, part, 0, entries)
	if err = pool1.QueryRow(ctx, `SELECT count(*) FROM subtitle_cue_cache`).Scan(&count); err != nil || count != subtitleCueGlobalRows {
		t.Fatalf("row budget: %d, %v", count, err)
	}
	if _, ok := app2.readStoredSubtitleCues(auth("one"), "newest", m, media, part, 0); !ok {
		t.Fatal("newest track evicted")
	}
	if err = pool1.QueryRow(ctx, `SELECT count(*) FROM subtitle_cue_cache WHERE rating_key=$1`, "fixture-1000").Scan(&count); err != nil || count != 0 {
		t.Fatalf("oldest row not evicted: %d, %v", count, err)
	}
}
