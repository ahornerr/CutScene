package main

import (
	"context"
	"crypto/tls"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
)

func TestUnchangedSubtitleCueBackfillPostgres(t *testing.T) {
	dsn := os.Getenv("CUTSCENE_TEST_POSTGRES_URL")
	if dsn == "" {
		t.Skip("set CUTSCENE_TEST_POSTGRES_URL to a disposable PostgreSQL database")
	}
	ctx := context.Background()
	admin, err := pgxpool.New(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer admin.Close()
	schema := "cue_backfill_" + strings.ReplaceAll(uuid.NewString(), "-", "")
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
	cueSchema := subtitleSearchSchema(1)
	cueSchema = cueSchema[strings.Index(cueSchema, "CREATE TABLE IF NOT EXISTS subtitle_cue_cache"):]
	if _, err := pool.Exec(ctx, cueSchema); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `CREATE TABLE subtitle_index_sources (
		owner_uuid text NOT NULL, rating_key text NOT NULL, media_id bigint NOT NULL,
		part_id bigint NOT NULL, subtitle_index integer NOT NULL, fingerprint text NOT NULL,
		chunk_count integer NOT NULL, scan_id uuid, indexed_at timestamptz NOT NULL,
		PRIMARY KEY(owner_uuid,rating_key,media_id,part_id,subtitle_index))`); err != nil {
		t.Fatal(err)
	}

	var downloads atomic.Int32
	var failDownload atomic.Bool
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/library/metadata/movie-1":
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{"MediaContainer":{"Metadata":[{"ratingKey":"movie-1","type":"movie","title":"Movie","Media":[{"id":10,"Part":[{"id":20,"key":"/library/parts/20/file","Stream":[{"id":3,"streamType":3,"codec":"unknown","format":"srt","languageCode":"eng","key":"/sidecar.srt"}]}]}]}]}}`)
		case "/sidecar.srt":
			downloads.Add(1)
			if r.Header.Get("X-Plex-Token") != "token" {
				t.Errorf("sidecar request did not use caller token")
			}
			if failDownload.Load() {
				http.Error(w, "unavailable", http.StatusServiceUnavailable)
				return
			}
			_, _ = io.WriteString(w, "1\n00:00:01,000 --> 00:00:02,000\nbackfilled dialogue\n")
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()
	resolver, err := NewPlexResourceResolver(server.URL)
	if err != nil {
		t.Fatal(err)
	}
	resolver.client.Transport = &http.Transport{TLSClientConfig: &tls.Config{InsecureSkipVerify: true}} // test server
	if err := resolver.SetTrustedOrigins("pms-1", []string{server.URL}); err != nil {
		t.Fatal(err)
	}
	app := &Application{plexResources: resolver, machineIdentifier: "pms-1", subtitleSearch: &subtitleSearchStore{pool: pool, dimensions: 1}}
	app.config.Plex.Host = server.URL
	ctx = ContextWithUser(ContextWithAuthToken(ctx, "token"), User{Uuid: "caller"})
	ctx = ContextWithPlexAccess(ctx, &PlexAccess{baseOrigin: server.URL, secretToken: "token", accountToken: "token", callerUUID: "caller", machineIdentifier: "pms-1"})
	metadata, err := app.getMetadataItem(ctx, "movie-1", true)
	if err != nil {
		t.Fatal(err)
	}
	media, part, err := resolveLibraryMetadataSource(metadata, 10, 20)
	if err != nil {
		t.Fatal(err)
	}
	plan := enumerateSubtitleTrackPlans(part.Stream)[0]
	request := subtitleSearchIndexRequest{RatingKey: "movie-1", MediaID: 10, PartID: 20, ScanID: uuid.NewString()}
	fingerprint := subtitleSourceFingerprintWithDimensions(request.RatingKey, 10, 20, plan.Stream, subtitleEmbeddingContext(metadata), 1, subtitleSourceRevision(metadata, 10, 20))
	if err := app.recordSubtitleFingerprint(ctx, "caller", request, plan.PublicIndex, fingerprint, 4); err != nil {
		t.Fatal(err)
	}
	// A nil embedding client makes any accidental embedding attempt fail.
	for run := 1; run <= 2; run++ {
		result, err := app.indexSubtitleSource(ctx, request)
		if err != nil {
			t.Fatalf("run %d: %v", run, err)
		}
		if result.UnchangedTracks != 1 || result.Indexed != 0 || result.FailedTracks != 0 || result.EmptyTracks != 0 || result.UnsupportedTracks != 0 {
			t.Fatalf("run %d: unexpected result %+v", run, result)
		}
		if downloads.Load() != 1 {
			t.Fatalf("run %d: sidecar downloads = %d, want 1", run, downloads.Load())
		}
		entries, ok := app.readStoredSubtitleCues(ctx, request.RatingKey, metadata, media, part, plan.PublicIndex)
		if !ok || len(entries) != 1 || entries[0].Text != "backfilled dialogue" {
			t.Fatalf("run %d: durable cues = %#v, found %v", run, entries, ok)
		}
	}
	var count int
	var scan string
	if err := pool.QueryRow(ctx, `SELECT chunk_count, scan_id::text FROM subtitle_index_sources`).Scan(&count, &scan); err != nil {
		t.Fatal(err)
	}
	if count != 4 || scan != request.ScanID {
		t.Fatalf("fingerprint record changed: chunk_count=%d scan_id=%s", count, scan)
	}
	// A cache database error is not a confirmed miss and must not trigger work.
	if _, err := pool.Exec(ctx, `ALTER TABLE subtitle_cue_cache RENAME TO unavailable_cues`); err != nil {
		t.Fatal(err)
	}
	result, err := app.indexSubtitleSource(ctx, request)
	if err != nil || result.UnchangedTracks != 1 || result.FailedTracks != 0 || downloads.Load() != 1 {
		t.Fatalf("unavailable cache: result=%+v err=%v downloads=%d", result, err, downloads.Load())
	}
	if _, err := pool.Exec(ctx, `ALTER TABLE unavailable_cues RENAME TO subtitle_cue_cache`); err != nil {
		t.Fatal(err)
	}
	// A changed semantic index must fetch the sidecar even if browse populated
	// the cache under the same metadata revision.
	app.storeSubtitleCues(ctx, request.RatingKey, metadata, media, part, plan.PublicIndex, []SubtitleEntry{{Start: 1000, End: 2000, Text: "stale dialogue"}})
	if _, err := pool.Exec(ctx, `UPDATE subtitle_index_sources SET fingerprint='old'`); err != nil {
		t.Fatal(err)
	}
	var embeddingBody atomic.Value
	embeddingServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		embeddingBody.Store(string(body))
		http.Error(w, "injected embedding failure", http.StatusInternalServerError)
	}))
	defer embeddingServer.Close()
	app.subtitleSearch.embeddings = &teiClient{url: embeddingServer.URL, provider: embeddingsProviderTEI, dimensions: 1, client: embeddingServer.Client()}
	result, err = app.indexSubtitleSource(ctx, request)
	body, _ := embeddingBody.Load().(string)
	if err == nil || !strings.Contains(body, "backfilled dialogue") || strings.Contains(body, "stale dialogue") || downloads.Load() != 2 {
		t.Fatalf("changed sidecar: result=%+v err=%v embedding=%q downloads=%d", result, err, body, downloads.Load())
	}
	entries, ok := app.readStoredSubtitleCues(ctx, request.RatingKey, metadata, media, part, plan.PublicIndex)
	if !ok || len(entries) != 1 || entries[0].Text != "backfilled dialogue" {
		t.Fatalf("fresh sidecar not stored before failed embedding: %#v, found %v", entries, ok)
	}
	if err := pool.QueryRow(ctx, `SELECT chunk_count FROM subtitle_index_sources`).Scan(&count); err != nil || count != 4 {
		t.Fatalf("failed embedding changed existing index: count=%d err=%v", count, err)
	}
	if _, err := pool.Exec(ctx, `UPDATE subtitle_index_sources SET fingerprint=$1`, fingerprint); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `DELETE FROM subtitle_cue_cache`); err != nil {
		t.Fatal(err)
	}
	failDownload.Store(true)
	result, err = app.indexSubtitleSource(ctx, request)
	if err != nil || result.UnchangedTracks != 1 || result.Indexed != 0 || result.FailedTracks != 0 || result.EmptyTracks != 0 || result.UnsupportedTracks != 0 {
		t.Fatalf("failed warm-only download changed result: %+v, err %v", result, err)
	}
	if downloads.Load() != 3 {
		t.Fatalf("failed warm-only download count = %d, want 3", downloads.Load())
	}
	if err := pool.QueryRow(ctx, `SELECT chunk_count FROM subtitle_index_sources`).Scan(&count); err != nil || count != 4 {
		t.Fatalf("failed warm-only download changed fingerprint: count=%d err=%v", count, err)
	}
}
