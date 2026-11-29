package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/gofiber/fiber/v3"
)

func TestTruncateSubtitleSnippetMultiByteUTF8DoesNotPanic(t *testing.T) {
	cases := []string{
		strings.Repeat("日本語の字幕テスト ", 20),
		strings.Repeat("“Café naïve — résumé” ", 15),
		strings.Repeat("Привет мир это длинная строка субтитров ", 10),
	}
	for _, input := range cases {
		got := truncateSubtitleSnippet(input)
		if got == "" {
			t.Fatalf("truncateSubtitleSnippet(%q) returned empty string", input)
		}
		if utf8.RuneCountInString(got) > maxSubtitleSnippetRunes {
			t.Fatalf("truncateSubtitleSnippet rune count = %d, want <= %d (%q)", utf8.RuneCountInString(got), maxSubtitleSnippetRunes, got)
		}
		if !utf8.ValidString(got) {
			t.Fatalf("truncateSubtitleSnippet returned invalid UTF-8: %q", got)
		}
	}
}

func TestParseASSDuplicateFormatHeaderDoesNotPanic(t *testing.T) {
	ass := `[Script Info]
Title: Duplicate Format

[Events]
Format: Layer, Start, End, Style, Name, MarginL, MarginR, MarginV, Effect, Text
Dialogue: 0,0:00:01.00,0:00:03.00,Default,,0,0,0,,First line
Format: Layer, Text
Dialogue: 0,Second line
`
	_, err := ParseASS([]byte(ass))
	if err == nil {
		t.Fatal("expected error for second Format line missing Start/End, got nil")
	}
}

func TestPlexCapabilityProxyIssueWithTTLAtExpiredDeadlineNeverReturnsNilErr(t *testing.T) {
	resolver, err := NewPlexResourceResolver("http://127.0.0.1:32400")
	if err != nil {
		t.Fatal(err)
	}
	proxy, err := newPlexCapabilityProxy(resolver)
	if err != nil {
		t.Fatal(err)
	}
	defer proxy.Close()

	ctx, cancel := context.WithDeadline(context.Background(), time.Now().Add(-time.Millisecond))
	defer cancel()
	access := &PlexAccess{baseOrigin: "http://127.0.0.1:32400", secretToken: "tok"}
	_, release, issueErr := proxy.IssueWithTTL(ctx, access, "/library/parts/1/file.mkv", time.Minute)
	if issueErr == nil {
		if release != nil {
			release()
		}
		t.Fatal("expected non-nil error for already-elapsed deadline")
	}
	if release != nil {
		t.Fatal("expected nil release func on error")
	}
}

func TestResolveLocalRawPathRequiresDirectoryBoundary(t *testing.T) {
	root := t.TempDir()
	mappedDir := filepath.Join(root, "mapped")
	if err := os.MkdirAll(mappedDir, 0o755); err != nil {
		t.Fatal(err)
	}
	siblingDir := filepath.Join(mappedDir, "2")
	if err := os.MkdirAll(siblingDir, 0o755); err != nil {
		t.Fatal(err)
	}
	// Create a file that would wrongly match if "/media" matched "/media2/movie.mkv".
	if err := os.WriteFile(filepath.Join(siblingDir, "movie.mkv"), []byte("wrong"), 0o600); err != nil {
		t.Fatal(err)
	}
	realFile := filepath.Join(mappedDir, "movie.mkv")
	if err := os.WriteFile(realFile, []byte("right"), 0o600); err != nil {
		t.Fatal(err)
	}

	var cfg Config
	cfg.Plex.PathMappings = map[string]string{"/media": mappedDir}
	app := &Application{config: cfg}

	if got, ok := app.resolveLocalRawPath("/media2/movie.mkv"); ok {
		t.Fatalf("resolveLocalRawPath wrongly matched sibling prefix: %q", got)
	}
	got, ok := app.resolveLocalRawPath("/media/movie.mkv")
	if !ok || got != realFile {
		t.Fatalf("resolveLocalRawPath(/media/movie.mkv) = %q, %v; want %q, true", got, ok, realFile)
	}
}

func TestChunkSubtitleEntriesDeduplicatesIdenticalChunks(t *testing.T) {
	entries := []SubtitleEntry{
		{Start: 1000, End: 3000, Text: "Layered dialogue"},
		{Start: 500, End: 2500, Text: "Earlier overlapping cue"},
		{Start: 1000, End: 3000, Text: "Layered dialogue"},
	}
	chunks := chunkSubtitleEntries(entries)
	seen := make(map[string]int)
	for _, c := range chunks {
		key := fmt.Sprintf("%d:%d:%s", c.Start, c.End, c.Text)
		seen[key]++
		if seen[key] > 1 {
			t.Fatalf("duplicate chunk emitted: %+v", c)
		}
	}
	if len(chunks) != 2 {
		t.Fatalf("len(chunks) = %d, want 2 (%+v)", len(chunks), chunks)
	}
}

func TestUsersHasUserRejectsPendingInviteAndEmptyIDs(t *testing.T) {
	users := Users{}
	users.User = append(users.User, struct {
		ID        string `xml:"id,attr"`
		Username  string `xml:"username,attr"`
		Email     string `xml:"email,attr"`
		AllowSync string `xml:"allowSync,attr"`
		Server    []struct {
			ID                string `xml:"id,attr"`
			ServerId          string `xml:"serverId,attr"`
			MachineIdentifier string `xml:"machineIdentifier,attr"`
			Name              string `xml:"name,attr"`
			Owned             string `xml:"owned,attr"`
			Pending           string `xml:"pending,attr"`
		} `xml:"Server"`
	}{
		ID: "101",
		Server: []struct {
			ID                string `xml:"id,attr"`
			ServerId          string `xml:"serverId,attr"`
			MachineIdentifier string `xml:"machineIdentifier,attr"`
			Name              string `xml:"name,attr"`
			Owned             string `xml:"owned,attr"`
			Pending           string `xml:"pending,attr"`
		}{
			{MachineIdentifier: "machine-pending", Pending: "1"},
			{MachineIdentifier: "machine-accepted", Pending: "0"},
		},
	})

	if users.HasUser("101", "machine-pending") {
		t.Fatal("HasUser accepted a pending invite")
	}
	if !users.HasUser("101", "machine-accepted") {
		t.Fatal("HasUser rejected an accepted invite")
	}
	if users.HasUser("", "machine-accepted") || users.HasUser("101", "") {
		t.Fatal("HasUser accepted empty userId or machineId")
	}
}

func TestPlexTVHTTPClientDoesNotFollowRedirects(t *testing.T) {
	if plexTVHTTPClient.CheckRedirect == nil {
		t.Fatal("plexTVHTTPClient.CheckRedirect must be set to prevent X-Plex-Token redirect leaks")
	}
	if err := plexTVHTTPClient.CheckRedirect(&http.Request{}, nil); !errors.Is(err, http.ErrUseLastResponse) {
		t.Fatalf("CheckRedirect returned %v, want http.ErrUseLastResponse", err)
	}
}

func TestSearchLibraryNonVideoHubsDoNotConsumeVideoCandidateBudget(t *testing.T) {
	// Emit 120 non-video items before a valid movie hub; the movie must still be returned.
	var actors []string
	for i := 0; i < maxLibrarySearchCandidates+20; i++ {
		actors = append(actors, fmt.Sprintf(`{"ratingKey":"a-%d","type":"actor","title":"Actor %d"}`, i, i))
	}
	body := fmt.Sprintf(`{"MediaContainer":{"Hub":[{"type":"actor","Metadata":[%s]},{"type":"movie","Metadata":[{"ratingKey":"m-1","type":"movie","title":"Target Movie","year":2024,"duration":60000,"Media":[{"id":10,"duration":60000,"Part":[{"id":20,"key":"/library/parts/20/file.mp4","duration":60000}]}]}]}]}}`, strings.Join(actors, ","))

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, body)
	}))
	defer server.Close()

	var cfg Config
	cfg.Plex.Host = server.URL
	cfg.Plex.Token = "tok"
	app := &Application{config: cfg}

	ctx := ContextWithUser(ContextWithAuthToken(context.Background(), "tok"), User{Uuid: "u-1"})
	results, err := app.SearchLibrary(ctx, "target")
	if err != nil {
		t.Fatalf("SearchLibrary failed: %v", err)
	}
	if len(results) != 1 || results[0].RatingKey != "m-1" {
		t.Fatalf("results = %+v, want Target Movie (m-1)", results)
	}
}

func TestAuthorizeSharedSubtitleCandidatesEnforcesPerSourceQuota(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case strings.HasPrefix(r.URL.Path, "/library/sections/1/all"):
			id := r.URL.Query().Get("id")
			fmt.Fprintf(w, `{"MediaContainer":{"totalSize":1,"size":1,"Metadata":[{"ratingKey":%q,"type":"movie","title":"Movie %s","duration":60000,"Media":[{"id":10,"duration":60000,"Part":[{"id":20,"duration":60000,"key":"/library/parts/20/file.mp4"}]}]}]}}`, id, id)
		case strings.HasPrefix(r.URL.Path, "/library/metadata/"):
			id := strings.TrimPrefix(r.URL.Path, "/library/metadata/")
			fmt.Fprintf(w, `{"MediaContainer":{"Metadata":[{"ratingKey":%q,"type":"movie","title":"Movie %s","duration":60000,"Media":[{"id":10,"duration":60000,"Part":[{"id":20,"duration":60000,"key":"/library/parts/20/file.mp4"}]}]}]}}`, id, id)
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()

	resolver, err := NewPlexResourceResolver(server.URL)
	if err != nil {
		t.Fatal(err)
	}
	_ = resolver.SetTrustedOrigins("pms-1", []string{server.URL})

	var cfg Config
	cfg.Plex.Host = server.URL
	app := &Application{config: cfg, plexResources: resolver, machineIdentifier: "pms-1"}

	ctx := ContextWithUser(ContextWithAuthToken(context.Background(), "tok"), User{Uuid: "u-1"})
	ctx = ContextWithPlexAccess(ctx, &PlexAccess{baseOrigin: server.URL, secretToken: "tok", accountToken: "tok", callerUUID: "u-1", machineIdentifier: "pms-1"})

	// 60 literal candidates from movie 1 followed by 2 literal candidates from movie 2.
	candidates := make([]sharedSubtitleCandidate, 0, 62)
	for i := 0; i < 60; i++ {
		candidates = append(candidates, sharedSubtitleCandidate{
			MachineIdentifier: "pms-1", SectionUUID: "sec-1", SectionKey: "1", SectionType: "movie",
			ScanID: "scan-1", RatingKey: "1", MediaID: 10, PartID: 20, SubtitleIndex: 0,
			StartMs: int64(i * 1000), EndMs: int64(i*1000 + 500), Tier: 0,
		})
	}
	for i := 0; i < 2; i++ {
		candidates = append(candidates, sharedSubtitleCandidate{
			MachineIdentifier: "pms-1", SectionUUID: "sec-1", SectionKey: "1", SectionType: "movie",
			ScanID: "scan-1", RatingKey: "2", MediaID: 10, PartID: 20, SubtitleIndex: 0,
			StartMs: int64(i * 1000), EndMs: int64(i*1000 + 500), Tier: 0,
		})
	}

	got, err := app.authorizeSharedSubtitleCandidatesBySection(ctx, resolver, candidates, map[string]string{"sec-1": "movie"}, map[string]string{"sec-1": "1"})
	if err != nil {
		t.Fatalf("authorizeSharedSubtitleCandidatesBySection failed: %v", err)
	}
	var movie1Count, movie2Count int
	for _, c := range got {
		switch c.RatingKey {
		case "1":
			movie1Count++
		case "2":
			movie2Count++
		}
	}
	if movie1Count != 3 || movie2Count != 2 {
		t.Fatalf("movie1=%d movie2=%d, want 3 and 2 (movie 2 must not be starved)", movie1Count, movie2Count)
	}
}

func TestResolveQueryInstructionOpenAIDefaultAndCaseInsensitive(t *testing.T) {
	if got := resolveQueryInstruction(SemanticSearchConfig{EmbeddingsProvider: "openai"}, 768); got != bgeQueryInstruction {
		t.Fatalf("default openai 768 instruction = %q, want %q", got, bgeQueryInstruction)
	}
	if got := resolveQueryInstruction(SemanticSearchConfig{EmbeddingsProvider: "OpenAI", EmbeddingsModel: "text-embedding-3-small"}, 1536); got != "" {
		t.Fatalf("non-bge OpenAI instruction = %q, want empty", got)
	}
}

func TestTEIClientSendsTruncateTrue(t *testing.T) {
	var payload map[string]any
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if err := json.NewDecoder(r.Body).Decode(&payload); err != nil {
			t.Errorf("decode body: %v", err)
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `[[0.1, 0.2]]`)
	}))
	defer server.Close()

	client, err := newEmbeddingClient(server.URL, "tei", "", "", 2)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := client.embed(context.Background(), []string{"hello"}); err != nil {
		t.Fatalf("embed failed: %v", err)
	}
	if truncate, ok := payload["truncate"].(bool); !ok || !truncate {
		t.Fatalf("TEI payload truncate = %#v, want true", payload["truncate"])
	}
}

func TestThumbRejectsNonImageContentTypeAndSetsNoSniff(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("url") == "/svg" {
			w.Header().Set("Content-Type", "image/svg+xml")
			_, _ = io.WriteString(w, "<svg onload=alert(1)></svg>")
			return
		}
		w.Header().Set("Content-Type", "image/jpeg")
		_, _ = io.WriteString(w, "jpeg-bytes")
	}))
	defer server.Close()

	var cfg Config
	cfg.Plex.Host = server.URL
	cfg.Plex.Token = "tok"
	app := &Application{config: cfg}
	api := &API{config: cfg, app: app}

	httpApp := fiber.New()
	httpApp.Get("/thumb", api.thumb)

	svgResp, err := httpApp.Test(httptest.NewRequest(http.MethodGet, "/thumb?path=/svg", nil))
	if err != nil {
		t.Fatal(err)
	}
	svgResp.Body.Close()
	if svgResp.StatusCode != http.StatusServiceUnavailable {
		t.Fatalf("SVG thumb status = %d, want 503", svgResp.StatusCode)
	}

	okResp, err := httpApp.Test(httptest.NewRequest(http.MethodGet, "/thumb?path=/ok", nil))
	if err != nil {
		t.Fatal(err)
	}
	okResp.Body.Close()
	if okResp.StatusCode != http.StatusOK {
		t.Fatalf("JPEG thumb status = %d, want 200", okResp.StatusCode)
	}
	if okResp.Header.Get("X-Content-Type-Options") != "nosniff" {
		t.Fatalf("X-Content-Type-Options = %q, want nosniff", okResp.Header.Get("X-Content-Type-Options"))
	}
}
