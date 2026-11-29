package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gofiber/fiber/v3"
)

func TestGetSubtitleEntriesForSourceDiskCachePersistsAndIsolatesCallers(t *testing.T) {
	origExtract := extractSubtitleFullContextFn
	t.Cleanup(func() { extractSubtitleFullContextFn = origExtract })

	var updatedAt atomic.Int64
	updatedAt.Store(100)

	plex := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/library/metadata/movie-1" {
			w.Header().Set("Content-Type", "application/json")
			_, _ = fmt.Fprintf(w, `{"MediaContainer":{"Metadata":[{"ratingKey":"movie-1","type":"movie","title":"Cached Movie","updatedAt":%d,"Media":[{"id":10,"duration":60000,"Part":[{"id":20,"key":"/library/parts/20/file","size":1234,"duration":60000,"Stream":[{"streamType":3,"codec":"srt","embeddedInVideo":"1"}]}]}]}]}}`, updatedAt.Load())
			return
		}
		http.NotFound(w, r)
	}))
	defer plex.Close()

	var cfg Config
	cfg.Plex.Host = plex.URL
	storageRoot := t.TempDir()

	app := &Application{
		config:                 cfg,
		subtitleCache:          newSubtitleCache(16),
		subtitleDiskCache:      newSubtitleDiskCache(storageRoot, 32),
		subtitleExtractLimiter: newFFmpegLimiter(4),
	}

	var extractCount atomic.Int32
	extractSubtitleFullContextFn = func(ctx context.Context, fileURL string, subtitleIndex int) (string, error) {
		count := extractCount.Add(1)
		f, err := os.CreateTemp(t.TempDir(), "sub-*.srt")
		if err != nil {
			return "", err
		}
		_, _ = fmt.Fprintf(f, "1\n00:00:01,000 --> 00:00:02,000\nExtract #%d\n\n", count)
		_ = f.Close()
		return f.Name(), nil
	}

	userA := ContextWithUser(ContextWithAuthToken(context.Background(), "token-a"), User{Uuid: "user-a"})
	userB := ContextWithUser(ContextWithAuthToken(context.Background(), "token-b"), User{Uuid: "user-b"})

	// Cold fetch for user A populates both memory and disk cache.
	entries, err := app.GetSubtitleEntriesForSource(userA, "movie-1", "10", "20", 0)
	if err != nil || len(entries) != 1 || entries[0].Text != "Extract #1" {
		t.Fatalf("initial fetch = %+v, %v", entries, err)
	}
	if extractCount.Load() != 1 {
		t.Fatalf("extractCount = %d, want 1", extractCount.Load())
	}

	// Simulate restart by replacing the in-memory cache while keeping disk cache.
	app.subtitleCache = newSubtitleCache(16)
	entries, err = app.GetSubtitleEntriesForSource(userA, "movie-1", "10", "20", 0)
	if err != nil || len(entries) != 1 || entries[0].Text != "Extract #1" {
		t.Fatalf("disk-cached fetch = %+v, %v", entries, err)
	}
	if extractCount.Load() != 1 {
		t.Fatalf("disk cache missed after restart: extractCount = %d, want 1", extractCount.Load())
	}

	// Caller B must NOT read Caller A's disk cache entry.
	entriesB, err := app.GetSubtitleEntriesForSource(userB, "movie-1", "10", "20", 0)
	if err != nil || len(entriesB) != 1 || entriesB[0].Text != "Extract #2" {
		t.Fatalf("user B fetch = %+v, %v", entriesB, err)
	}
	if extractCount.Load() != 2 {
		t.Fatalf("caller isolation violated: extractCount = %d, want 2", extractCount.Load())
	}

	// Updating Plex metadata revision invalidates the disk cache for user A.
	updatedAt.Store(200)
	app.subtitleCache = newSubtitleCache(16)
	entriesRefreshed, err := app.GetSubtitleEntriesForSource(userA, "movie-1", "10", "20", 0)
	if err != nil || len(entriesRefreshed) != 1 || entriesRefreshed[0].Text != "Extract #3" {
		t.Fatalf("revised fetch = %+v, %v", entriesRefreshed, err)
	}
	if extractCount.Load() != 3 {
		t.Fatalf("revision invalidation failed: extractCount = %d, want 3", extractCount.Load())
	}
}

func TestGetSubtitleEntriesForSourceCoalescesConcurrentExtractions(t *testing.T) {
	origExtract := extractSubtitleFullContextFn
	t.Cleanup(func() { extractSubtitleFullContextFn = origExtract })

	plex := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/library/metadata/movie-1" {
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{"MediaContainer":{"Metadata":[{"ratingKey":"movie-1","type":"movie","title":"Movie","updatedAt":1,"Media":[{"id":10,"duration":60000,"Part":[{"id":20,"key":"/library/parts/20/file","size":100,"duration":60000,"Stream":[{"streamType":3,"codec":"srt","embeddedInVideo":"1"}]}]}]}]}}`)
			return
		}
		http.NotFound(w, r)
	}))
	defer plex.Close()

	var cfg Config
	cfg.Plex.Host = plex.URL
	app := &Application{
		config:                 cfg,
		subtitleCache:          newSubtitleCache(16),
		subtitleExtractLimiter: newFFmpegLimiter(4),
	}

	started := make(chan struct{})
	release := make(chan struct{})
	var calls atomic.Int32

	extractSubtitleFullContextFn = func(ctx context.Context, fileURL string, subtitleIndex int) (string, error) {
		if calls.Add(1) == 1 {
			close(started)
		}
		select {
		case <-release:
		case <-ctx.Done():
			return "", ctx.Err()
		}
		f, err := os.CreateTemp(t.TempDir(), "sub-*.srt")
		if err != nil {
			return "", err
		}
		_, _ = f.WriteString("1\n00:00:01,000 --> 00:00:02,000\nShared line\n\n")
		_ = f.Close()
		return f.Name(), nil
	}

	baseCtx := ContextWithUser(ContextWithAuthToken(context.Background(), "tok"), User{Uuid: "user-1"})
	firstCtx, cancelFirst := context.WithCancel(baseCtx)

	var wg sync.WaitGroup
	errs := make([]error, 4)
	results := make([][]SubtitleEntry, 4)

	// Start first waiter and wait until extraction is running.
	wg.Add(1)
	go func() {
		defer wg.Done()
		results[0], errs[0] = app.GetSubtitleEntriesForSource(firstCtx, "movie-1", "10", "20", 0)
	}()
	<-started

	// Launch three more concurrent waiters for the exact same track.
	for i := 1; i < 4; i++ {
		idx := i
		wg.Add(1)
		go func() {
			defer wg.Done()
			results[idx], errs[idx] = app.GetSubtitleEntriesForSource(baseCtx, "movie-1", "10", "20", 0)
		}()
	}

	// Give the extra waiters a moment to join the in-flight extraction.
	time.Sleep(50 * time.Millisecond)

	// Cancelling the first waiter must NOT abort the flight for remaining waiters.
	cancelFirst()
	time.Sleep(25 * time.Millisecond)
	close(release)
	wg.Wait()

	if calls.Load() != 1 {
		t.Fatalf("expected 1 coalesced extraction call, got %d", calls.Load())
	}
	if !errors.Is(errs[0], context.Canceled) {
		t.Fatalf("cancelled waiter error = %v, want context.Canceled", errs[0])
	}
	for i := 1; i < 4; i++ {
		if errs[i] != nil {
			t.Fatalf("waiter %d error = %v", i, errs[i])
		}
		if len(results[i]) != 1 || results[i][0].Text != "Shared line" {
			t.Fatalf("waiter %d entries = %+v", i, results[i])
		}
	}
}

func TestSubtitleExtractionDoesNotCompeteWithFFmpegEncoderSlots(t *testing.T) {
	origExtract := extractSubtitleFullContextFn
	t.Cleanup(func() { extractSubtitleFullContextFn = origExtract })

	plex := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/library/metadata/movie-1" {
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{"MediaContainer":{"Metadata":[{"ratingKey":"movie-1","type":"movie","title":"Movie","Media":[{"id":10,"duration":60000,"Part":[{"id":20,"key":"/library/parts/20/file","duration":60000,"Stream":[{"streamType":3,"codec":"srt","embeddedInVideo":"1"}]}]}]}]}}`)
			return
		}
		http.NotFound(w, r)
	}))
	defer plex.Close()

	var cfg Config
	cfg.Plex.Host = plex.URL
	app := &Application{
		config:                 cfg,
		subtitleCache:          newSubtitleCache(8),
		ffmpegLimiter:          newFFmpegLimiter(1),
		subtitleExtractLimiter: newFFmpegLimiter(4),
	}

	// Occupy the sole video-encode FFmpeg slot.
	releaseEncode, err := app.acquireFFmpeg(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	defer releaseEncode()

	extractSubtitleFullContextFn = func(ctx context.Context, fileURL string, subtitleIndex int) (string, error) {
		f, err := os.CreateTemp(t.TempDir(), "sub-*.srt")
		if err != nil {
			return "", err
		}
		_, _ = f.WriteString("1\n00:00:01,000 --> 00:00:02,000\nUnblocked\n\n")
		_ = f.Close()
		return f.Name(), nil
	}

	ctx, cancel := context.WithTimeout(
		ContextWithUser(ContextWithAuthToken(context.Background(), "tok"), User{Uuid: "user-1"}),
		2*time.Second,
	)
	defer cancel()
	entries, err := app.GetSubtitleEntriesForSource(ctx, "movie-1", "10", "20", 0)
	if err != nil {
		t.Fatalf("subtitle extraction blocked on encoder limiter: %v", err)
	}
	if len(entries) != 1 || entries[0].Text != "Unblocked" {
		t.Fatalf("unexpected entries: %+v", entries)
	}
}

func TestPreviewStreamUsesDiskCacheWithoutExtraMetadataFetch(t *testing.T) {
	origRaw := extractSubtitleContextRawFn
	t.Cleanup(func() { extractSubtitleContextRawFn = origRaw })

	var metadataRequests atomic.Int32
	plex := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/library/metadata/movie-1" {
			metadataRequests.Add(1)
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{"MediaContainer":{"Metadata":[{"ratingKey":"movie-1","type":"movie","title":"Movie","updatedAt":42,"Media":[{"id":10,"duration":60000,"Part":[{"id":20,"key":"/library/parts/20/file","size":500,"duration":60000,"Stream":[{"streamType":3,"codec":"srt","embeddedInVideo":"1"}]}]}]}]}}`)
			return
		}
		http.NotFound(w, r)
	}))
	defer plex.Close()

	var cfg Config
	cfg.Plex.Host = plex.URL
	cfg.Ffmpeg.Codec = CodecLibx264
	storageRoot := t.TempDir()

	app := &Application{
		config:                 cfg,
		subtitleCache:          newSubtitleCache(8),
		subtitleDiskCache:      newSubtitleDiskCache(storageRoot, 32),
		ffmpegLimiter:          newFFmpegLimiter(2),
		subtitleExtractLimiter: newFFmpegLimiter(4),
	}

	// Pre-populate disk cache for user-1 by fetching metadata once, then reset counter & memory cache.
	userCtx := ContextWithUser(ContextWithAuthToken(context.Background(), "tok"), User{Uuid: "user-1"})
	meta, err := app.getMetadataItem(userCtx, "movie-1", true)
	if err != nil {
		t.Fatal(err)
	}
	app.cacheResolvedSubtitleEntries(userCtx, "movie-1", meta, &meta.Media[0], &meta.Media[0].Part[0], 0, []SubtitleEntry{
		{Start: 1000, End: 4000, Text: "From disk cache"},
	}, true)
	app.subtitleCache = newSubtitleCache(8) // force memory miss -> disk hit
	metadataRequests.Store(0)

	extractSubtitleContextRawFn = func(ctx context.Context, url, from, to string, subtitleIndex int) (string, error) {
		t.Fatal("previewStream should have used disk-cached subtitles instead of invoking FFmpeg extraction")
		return "", nil
	}

	var burnedSubtitleContent string
	api := &API{
		config: cfg,
		app:    app,
		previewRunner: func(ctx context.Context, fileURL, from, to, subtitleFile string, subtitleIndex int, codec Codec, writer io.Writer, audioMode AudioMode) error {
			data, readErr := os.ReadFile(subtitleFile)
			if readErr != nil {
				return readErr
			}
			burnedSubtitleContent = string(data)
			_, _ = writer.Write([]byte("fake-mp4-bytes"))
			return nil
		},
	}

	httpApp := fiber.New()
	httpApp.Use(func(c fiber.Ctx) error {
		c.SetUserContext(userCtx)
		return c.Next()
	})
	httpApp.Get("/preview/:ratingKey/:from/:to", api.preview)

	req := httptest.NewRequest(http.MethodGet, "/preview/movie-1/00:00:00/00:00:05?mediaId=10&partId=20&subtitle=0", nil)
	resp, err := httpApp.Test(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d, want 200", resp.StatusCode)
	}
	if metadataRequests.Load() != 1 {
		t.Fatalf("Plex metadata requests = %d, want 1 (no redundant cache lookup request)", metadataRequests.Load())
	}
	if !strings.Contains(burnedSubtitleContent, "From disk cache") {
		t.Fatalf("burned subtitle content = %q, want disk-cached cue", burnedSubtitleContent)
	}
}

func TestPreviewStreamCachesExternalSubtitlesForSubsequentRequests(t *testing.T) {
	var streamDownloads atomic.Int32
	plex := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/library/metadata/movie-ext":
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{"MediaContainer":{"Metadata":[{"ratingKey":"movie-ext","type":"movie","title":"External Movie","updatedAt":7,"Media":[{"id":10,"duration":60000,"Part":[{"id":20,"key":"/library/parts/20/file","size":500,"duration":60000,"Stream":[{"streamType":3,"key":"/library/streams/77","codec":"srt"}]}]}]}]}}`)
		case "/library/streams/77":
			streamDownloads.Add(1)
			w.Header().Set("Content-Type", "text/plain")
			_, _ = io.WriteString(w, "1\n00:00:01,000 --> 00:00:03,000\nExternal cached line\n\n")
		default:
			http.NotFound(w, r)
		}
	}))
	defer plex.Close()

	var cfg Config
	cfg.Plex.Host = plex.URL
	cfg.Ffmpeg.Codec = CodecLibx264

	app := &Application{
		config:                 cfg,
		subtitleCache:          newSubtitleCache(8),
		subtitleDiskCache:      newSubtitleDiskCache(t.TempDir(), 32),
		ffmpegLimiter:          newFFmpegLimiter(2),
		subtitleExtractLimiter: newFFmpegLimiter(4),
	}
	userCtx := ContextWithUser(ContextWithAuthToken(context.Background(), "tok"), User{Uuid: "user-1"})

	api := &API{
		config: cfg,
		app:    app,
		previewRunner: func(ctx context.Context, fileURL, from, to, subtitleFile string, subtitleIndex int, codec Codec, writer io.Writer, audioMode AudioMode) error {
			_, _ = writer.Write([]byte("fake-mp4-bytes"))
			return nil
		},
	}

	httpApp := fiber.New()
	httpApp.Use(func(c fiber.Ctx) error {
		c.SetUserContext(userCtx)
		return c.Next()
	})
	httpApp.Get("/preview/:ratingKey/:from/:to", api.preview)

	req := httptest.NewRequest(http.MethodGet, "/preview/movie-ext/00:00:00/00:00:05?mediaId=10&partId=20&subtitle=0", nil)
	resp, err := httpApp.Test(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d, want 200", resp.StatusCode)
	}
	if streamDownloads.Load() != 1 {
		t.Fatalf("streamDownloads after cold preview = %d, want 1", streamDownloads.Load())
	}

	// Subsequent subtitle list fetch should hit the cache populated by preview.
	entries, err := app.GetSubtitleEntriesForSource(userCtx, "movie-ext", "10", "20", 0)
	if err != nil || len(entries) != 1 || entries[0].Text != "External cached line" {
		t.Fatalf("subsequent GetSubtitleEntriesForSource = %+v, %v", entries, err)
	}
	if streamDownloads.Load() != 1 {
		t.Fatalf("streamDownloads after cached fetch = %d, want 1", streamDownloads.Load())
	}
}

func TestParseSRTSkipsZeroDurationCue(t *testing.T) {
	srtPath := filepath.Join(t.TempDir(), "zero.srt")
	content := `1
00:00:01,000 --> 00:00:02,500
Before

2
00:00:05,000 --> 00:00:05,000
Zero duration sign

3
00:00:06,000 --> 00:00:08,000
After
`
	if err := os.WriteFile(srtPath, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	entries, err := ParseSRT(srtPath)
	if err != nil {
		t.Fatalf("ParseSRT returned unexpected error on zero-duration cue: %v", err)
	}
	if len(entries) != 2 || entries[0].Text != "Before" || entries[1].Text != "After" {
		t.Fatalf("unexpected entries: %+v", entries)
	}
}

func TestSubtitleCacheLRUEviction(t *testing.T) {
	cache := newSubtitleCache(2)
	keyA := subtitleCacheKey{ratingKey: "a", mediaId: 1, subtitleIndex: 0}
	keyB := subtitleCacheKey{ratingKey: "b", mediaId: 1, subtitleIndex: 0}
	keyC := subtitleCacheKey{ratingKey: "c", mediaId: 1, subtitleIndex: 0}

	cache.set(keyA, []SubtitleEntry{{Start: 0, End: 1000, Text: "A"}})
	cache.set(keyB, []SubtitleEntry{{Start: 0, End: 1000, Text: "B"}})
	// Touch A so B becomes least-recently-used.
	if _, ok := cache.get(keyA); !ok {
		t.Fatal("expected keyA in cache")
	}
	cache.set(keyC, []SubtitleEntry{{Start: 0, End: 1000, Text: "C"}})

	if _, ok := cache.get(keyB); ok {
		t.Fatal("expected least-recently-used keyB to be evicted")
	}
	if _, ok := cache.get(keyA); !ok {
		t.Fatal("expected recently-used keyA to remain cached")
	}
	if _, ok := cache.get(keyC); !ok {
		t.Fatal("expected newly-inserted keyC to be cached")
	}
}

func TestExtractSubtitleContextFastInputSeekE2E(t *testing.T) {
	if _, err := exec.LookPath("ffmpeg"); err != nil {
		t.Skip("ffmpeg is not installed; skipping real seek subtitle extraction test")
	}

	dir := t.TempDir()
	srtFile := filepath.Join(dir, "source.srt")
	sourceSRT := `1
00:00:05,000 --> 00:00:08,000
Way before

2
00:00:58,000 --> 00:01:02,500
Overlaps start

3
00:01:03,000 --> 00:01:05,500
Inside clip

4
00:01:08,000 --> 00:01:12,000
Overlaps end

5
00:01:20,000 --> 00:01:24,000
After clip
`
	if err := os.WriteFile(srtFile, []byte(sourceSRT), 0o600); err != nil {
		t.Fatal(err)
	}

	containers := []struct {
		name  string
		ext   string
		codec string
	}{
		{"mkv-srt", "mkv", "srt"},
		{"mkv-ass", "mkv", "ass"},
		{"mp4-mov_text", "mp4", "mov_text"},
	}

	for _, tc := range containers {
		t.Run(tc.name, func(t *testing.T) {
			mediaFile := filepath.Join(dir, tc.name+"."+tc.ext)
			out, err := exec.Command(
				"ffmpeg", "-y", "-hide_banner", "-loglevel", "error",
				"-f", "lavfi", "-i", "color=c=black:s=160x120:d=90:r=24",
				"-i", srtFile,
				"-c:v", "libx264", "-preset", "ultrafast", "-g", "48",
				"-c:s", tc.codec,
				mediaFile,
			).CombinedOutput()
			if err != nil {
				t.Fatalf("creating %s failed: %v\n%s", tc.name, err, out)
			}

			// Zero offset extraction across 00:01:00..00:01:10.
			extracted, err := ExtractSubtitleContext(context.Background(), mediaFile, "00:01:00.000", "00:01:10.000", 0)
			if err != nil {
				t.Fatalf("ExtractSubtitleContext failed: %v", err)
			}
			defer os.Remove(extracted)

			entries, err := ParseSRT(extracted)
			if err != nil {
				t.Fatalf("ParseSRT failed: %v", err)
			}
			want := []SubtitleEntry{
				{Start: 0, End: 2500, Text: "Overlaps start"},
				{Start: 3000, End: 5500, Text: "Inside clip"},
				{Start: 8000, End: 10000, Text: "Overlaps end"},
			}
			if len(entries) != len(want) {
				t.Fatalf("got %d entries (%+v), want %d (%+v)", len(entries), entries, len(want), want)
			}
			for i := range want {
				if entries[i] != want[i] {
					t.Errorf("entry[%d] = %+v, want %+v", i, entries[i], want[i])
				}
			}

			// Positive offset (+500ms) delays cues by 500ms within the clip.
			shifted, err := ExtractSubtitleContext(context.Background(), mediaFile, "00:01:00.000", "00:01:10.000", 0, 500)
			if err != nil {
				t.Fatalf("ExtractSubtitleContext(+500ms) failed: %v", err)
			}
			defer os.Remove(shifted)

			shiftedEntries, err := ParseSRT(shifted)
			if err != nil {
				t.Fatalf("ParseSRT(+500ms) failed: %v", err)
			}
			if len(shiftedEntries) != 3 || shiftedEntries[1].Start != 3500 || shiftedEntries[1].End != 6000 {
				t.Fatalf("unexpected shifted entries: %+v", shiftedEntries)
			}
		})
	}
}
