package main

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gofiber/fiber/v3"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
)

func TestSubtitleCacheExpiryAndAdmission(t *testing.T) {
	cache := newSubtitleCache(2)
	key := subtitleCacheKey{ratingKey: "1"}
	cache.setForCaller(key, []SubtitleEntry{{Text: "cue", Start: 10, End: 20}}, "caller")
	cache.expires[subtitleCacheEntryKey{key: key, callerID: "caller"}] = time.Now().Add(-time.Second)
	if _, ok := cache.getForCaller(key, "caller"); ok {
		t.Fatal("expired cues returned")
	}
	largeKey := subtitleCacheKey{ratingKey: "2"}
	cache.setForCaller(largeKey, []SubtitleEntry{{Text: strings.Repeat("x", 4<<20)}}, "caller")
	if _, ok := cache.getForCaller(largeKey, "caller"); ok {
		t.Fatal("oversized cues admitted")
	}
}

func TestStoredSubtitleBrowseAndPreviewPostgres(t *testing.T) {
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
	schema := "cue_test_" + strings.ReplaceAll(uuid.NewString(), "-", "")
	if _, err = admin.Exec(ctx, `CREATE SCHEMA "`+schema+`"`); err != nil {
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
	_, err = pool.Exec(ctx, `CREATE TABLE subtitle_cue_cache (
		machine_identifier text NOT NULL, caller_id text NOT NULL, rating_key text NOT NULL,
		media_id bigint NOT NULL, part_id bigint NOT NULL, subtitle_index integer NOT NULL,
		revision text NOT NULL, cues bytea NOT NULL, logical_bytes integer NOT NULL,
		stored_at timestamptz NOT NULL,
		PRIMARY KEY (machine_identifier, caller_id, rating_key, media_id, part_id, subtitle_index))`)
	if err != nil {
		t.Fatal(err)
	}
	freshPool, err := pgxpool.NewWithConfig(ctx, config)
	if err != nil {
		t.Fatal(err)
	}
	defer freshPool.Close()
	localFile := filepath.Join(t.TempDir(), "video.mkv")
	if err := os.WriteFile(localFile, []byte("video"), 0600); err != nil {
		t.Fatal(err)
	}
	var requests atomic.Int32
	var deny atomic.Bool
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/identity":
			_, _ = io.WriteString(w, `{"MediaContainer":{"machineIdentifier":"pms-1"}}`)
		case "/library/metadata/movie-1":
			requests.Add(1)
			if deny.Load() {
				http.Error(w, "denied", http.StatusForbidden)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			_, _ = fmt.Fprintf(w, `{"MediaContainer":{"Metadata":[{"ratingKey":"movie-1","type":"movie","title":"Movie","Media":[{"id":10,"Part":[{"id":20,"key":"/library/parts/20/file","file":%q,"Stream":[{"streamType":3,"codec":"srt","index":2}]}]}]}]}}`, localFile)
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()
	resolver, err := NewPlexResourceResolver(server.URL)
	if err != nil {
		t.Fatal(err)
	}
	resolver.client.Transport = &http.Transport{TLSClientConfig: &tls.Config{InsecureSkipVerify: true}}
	if err := resolver.SetTrustedOrigins("pms-1", []string{server.URL}); err != nil {
		t.Fatal(err)
	}
	newApp := func(p *pgxpool.Pool) *Application {
		a := &Application{plexResources: resolver, machineIdentifier: "pms-1", subtitleCache: newSubtitleCache(10), ffmpegLimiter: newFFmpegLimiter(1), subtitleSearch: &subtitleSearchStore{pool: p}}
		a.config.Plex.Host = server.URL
		return a
	}
	makeContext := func(id string) context.Context {
		ctx := ContextWithUser(ContextWithAuthToken(context.Background(), "token"), User{Uuid: id})
		return ContextWithPlexAccess(ctx, &PlexAccess{baseOrigin: server.URL, secretToken: "token", accountToken: "token", callerUUID: id, machineIdentifier: "pms-1"})
	}
	oldExtract := extractSubtitleFullContextFn
	defer func() { extractSubtitleFullContextFn = oldExtract }()
	extractions := 0
	extractSubtitleFullContextFn = func(_ context.Context, source string, _ int) (string, error) {
		extractions++
		if extractions != 1 {
			return "", errors.New("unexpected extraction")
		}
		if source != localFile {
			t.Errorf("source = %q, want %q", source, localFile)
		}
		file, err := os.CreateTemp(t.TempDir(), "full-*.srt")
		if err != nil {
			return "", err
		}
		_, err = io.WriteString(file, "1\n00:00:00,200 --> 00:00:00,800\ncached cue\n")
		_ = file.Close()
		return file.Name(), err
	}
	want := []SubtitleEntry{{Start: 200, End: 800, Text: "cached cue"}}
	entries, err := newApp(pool).GetSubtitleEntriesForSource(makeContext("caller-a"), "movie-1", "10", "20", 0)
	if err != nil || !reflect.DeepEqual(entries, want) {
		t.Fatalf("initial browse = %#v, %v", entries, err)
	}
	app := newApp(freshPool)
	entries, err = app.GetSubtitleEntriesForSource(makeContext("caller-a"), "movie-1", "10", "20", 0)
	if err != nil || !reflect.DeepEqual(entries, want) || extractions != 1 {
		t.Fatalf("fresh browse = %#v, %v, extractions %d", entries, err, extractions)
	}
	api := &API{app: newApp(freshPool), previewRunner: func(_ context.Context, _, _, _, sub string, _ int, _ Codec, out io.Writer, _ AudioMode) error {
		cues, err := ParseSRT(sub)
		if err != nil || !reflect.DeepEqual(cues, want) {
			t.Errorf("preview cues = %#v, %v", cues, err)
		}
		_, err = out.Write([]byte("preview"))
		return err
	}}
	api.config = api.app.config
	httpApp := fiber.New()
	httpApp.Get("/preview/:ratingKey/:from/:to", func(c fiber.Ctx) error {
		c.SetUserContext(makeContext("caller-a"))
		return api.preview(c)
	})
	before := requests.Load()
	resp, err := httpApp.Test(httptest.NewRequest(http.MethodGet, "/preview/movie-1/00:00:00/00:00:01?mediaId=10&partId=20&subtitle=0", nil))
	if err != nil {
		t.Fatal(err)
	}
	_, _ = io.Copy(io.Discard, resp.Body)
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK || requests.Load()-before != 1 || extractions != 1 {
		t.Fatalf("preview status %d, metadata requests %d, extractions %d", resp.StatusCode, requests.Load()-before, extractions)
	}
	if _, err := newApp(freshPool).GetSubtitleEntriesForSource(makeContext("caller-b"), "movie-1", "10", "20", 0); err == nil {
		t.Fatal("different caller reused stored cues")
	}
	deny.Store(true)
	beforeExtractions := extractions
	if _, err := newApp(freshPool).GetSubtitleEntriesForSource(makeContext("caller-a"), "movie-1", "10", "20", 0); err == nil {
		t.Fatal("denied caller reused stored cues")
	}
	if extractions != beforeExtractions {
		t.Fatal("denied metadata triggered extraction")
	}
}

func TestResolvedSubtitlePreviewAndLocalExtraction(t *testing.T) {
	localFile := filepath.Join(t.TempDir(), "video.mkv")
	if err := os.WriteFile(localFile, []byte("video"), 0600); err != nil {
		t.Fatal(err)
	}
	var metadataRequests atomic.Int32
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/identity":
			_, _ = io.WriteString(w, `{"MediaContainer":{"machineIdentifier":"pms-1"}}`)
		case "/library/metadata/movie-1":
			metadataRequests.Add(1)
			_, _ = fmt.Fprintf(w, `{"MediaContainer":{"Metadata":[{"ratingKey":"movie-1","type":"movie","title":"Movie","Media":[{"id":10,"Part":[{"id":20,"key":"/library/parts/20/file","file":%q,"Stream":[{"streamType":3,"codec":"srt","index":2}]}]}]}]}}`, localFile)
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
	app := &Application{plexResources: resolver, machineIdentifier: "pms-1", subtitleCache: newSubtitleCache(10), ffmpegLimiter: newFFmpegLimiter(1)}
	app.config.Plex.Host = server.URL
	makeContext := func(id string) context.Context {
		ctx := ContextWithUser(ContextWithAuthToken(context.Background(), "token"), User{Uuid: id})
		return ContextWithPlexAccess(ctx, &PlexAccess{baseOrigin: server.URL, secretToken: "token", accountToken: "token", callerUUID: id, machineIdentifier: "pms-1"})
	}
	oldExtract := extractSubtitleFullContextFn
	t.Cleanup(func() { extractSubtitleFullContextFn = oldExtract })
	extractions := 0
	extractSubtitleFullContextFn = func(_ context.Context, source string, _ int) (string, error) {
		extractions++
		if source != localFile {
			t.Errorf("source = %q, want local file %q", source, localFile)
		}
		file, err := os.CreateTemp(t.TempDir(), "sub-*.srt")
		if err != nil {
			return "", err
		}
		_, err = io.WriteString(file, "1\n00:00:00,000 --> 00:00:01,000\ncached cue\n")
		_ = file.Close()
		return file.Name(), err
	}
	if _, err := app.GetSubtitleEntriesForSource(makeContext("caller-a"), "movie-1", "10", "20", 0); err != nil {
		t.Fatal(err)
	}
	api := &API{app: app, config: app.config, previewRunner: func(_ context.Context, _, _, _, sub string, _ int, _ Codec, out io.Writer, _ AudioMode) error {
		data, err := os.ReadFile(sub)
		if err != nil || !strings.Contains(string(data), "cached cue") {
			t.Errorf("preview subtitle = %q, err %v", data, err)
		}
		_, err = out.Write([]byte("preview"))
		return err
	}}
	httpApp := fiber.New()
	httpApp.Get("/preview/:ratingKey/:from/:to", func(c fiber.Ctx) error {
		c.SetUserContext(makeContext("caller-a"))
		return api.preview(c)
	})
	before := metadataRequests.Load()
	resp, err := httpApp.Test(httptest.NewRequest(http.MethodGet, "/preview/movie-1/00:00:00/00:00:01?mediaId=10&partId=20&subtitle=0", nil))
	if err != nil {
		t.Fatal(err)
	}
	_, _ = io.Copy(io.Discard, resp.Body)
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK || metadataRequests.Load()-before != 1 {
		t.Fatalf("preview status %d, metadata requests %d", resp.StatusCode, metadataRequests.Load()-before)
	}
	if _, ok := app.GetCachedSubtitleEntries(makeContext("caller-b"), "movie-1", "10", "20", 0); ok {
		t.Fatal("another caller accessed cached entries")
	}
	if extractions != 1 || app.mediaProxy != nil {
		t.Fatalf("extractions=%d proxy=%v", extractions, app.mediaProxy)
	}
}
