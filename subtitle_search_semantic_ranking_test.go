package main

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"
)

func TestSemanticRankingInterleavesAfterDeduplication(t *testing.T) {
	var candidates []subtitleSearchCandidate
	add := func(id string, tier, rank int) {
		candidates = append(candidates, subtitleSearchCandidate{
			Hit: subtitleSearchHit{RatingKey: id, Title: id}, Tier: tier, Rank: rank,
		})
	}
	add("literal", 0, 0)
	for i := 0; i < 60; i++ {
		add(fmt.Sprintf("phrase-%d", i), 1, i)
	}
	add("phrase-0", 2, 0)
	add("literal", 2, 1)
	add("semantic", 2, 2)

	merged := mergeSubtitleSearchCandidates(candidates)
	if merged[0].Hit.RatingKey != "literal" || merged[1].Hit.RatingKey != "phrase-0" || merged[2].Hit.RatingKey != "semantic" {
		t.Fatalf("unexpected leading results: %+v", merged[:3])
	}
	selected := diversifyHybridSubtitleSearchCandidates(merged, 3)
	if len(selected) != 3 || selected[2].Hit.RatingKey != "semantic" {
		t.Fatalf("semantic result lost to final cap: %+v", selected)
	}
}

func TestPrivateSubtitleRetrievalEmbeddingFallbackIntegration(t *testing.T) {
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
	// A connection-local temporary table avoids touching any persistent data.
	_, err = pool.Exec(ctx, `CREATE TEMP TABLE subtitle_chunks (
		id bigserial primary key, owner_uuid text not null, rating_key text not null,
		media_id bigint not null, part_id bigint not null, subtitle_index int not null,
		title text not null, show_title text, season int, episode int, year int,
		start_ms bigint not null, end_ms bigint not null, text text not null,
		text_search tsvector generated always as (to_tsvector('simple', text)) stored,
		embedding vector(2) not null
	)`)
	if err != nil {
		t.Fatalf("create temporary fixture (pgvector must be installed): %v", err)
	}
	_, err = pool.Exec(ctx, `INSERT INTO subtitle_chunks
		(owner_uuid, rating_key, media_id, part_id, subtitle_index, title, start_ms, end_ms, text, embedding)
		VALUES ('owner', 'visible', 1, 1, 0, 'Visible', 0, 1000, 'hello brave world', '[1,0]'),
		       ('other', 'hidden', 2, 2, 0, 'Hidden', 0, 1000, 'secret needle', '[1,0]')`)
	if err != nil {
		t.Fatal(err)
	}
	var fail atomic.Bool
	fail.Store(true)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if fail.Load() {
			http.Error(w, "unavailable", http.StatusServiceUnavailable)
			return
		}
		fmt.Fprint(w, `[[1,0]]`)
	}))
	defer server.Close()
	client, err := newEmbeddingClient(server.URL, embeddingsProviderTEI, "", "", 2)
	if err != nil {
		t.Fatal(err)
	}
	app := &Application{subtitleSearch: &subtitleSearchStore{pool: pool, embeddings: client}}
	ctx = ContextWithUser(ctx, User{Uuid: "owner"})

	hits, err := app.searchSubtitleIndex(ctx, "hello brave world")
	if err != nil || len(hits) != 1 || hits[0].RatingKey != "visible" {
		t.Fatalf("lexical fallback: hits=%+v err=%v", hits, err)
	}
	hits, err = app.searchSubtitleIndex(ctx, "secret needle")
	if err == nil || !strings.Contains(err.Error(), "503") || len(hits) != 0 {
		t.Fatalf("missing authorized lexical match must return provider error: hits=%+v err=%v", hits, err)
	}
	fail.Store(false)
	hits, err = app.searchSubtitleIndex(ctx, "unrelated concept")
	if err != nil || len(hits) != 1 || hits[0].RatingKey != "visible" {
		t.Fatalf("vector-only retrieval: hits=%+v err=%v", hits, err)
	}
}
