package main

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestSharedVisibilityExactSectionFilter(t *testing.T) {
	item := `{"ratingKey":"23852","type":"episode","title":"Episode","duration":60000,"Media":[{"id":10,"duration":60000,"Part":[{"id":20,"duration":60000,"key":"/library/parts/20/file.mp4"}]}]}`
	tests := []struct {
		name, body       string
		visible, wantErr bool
	}{
		{"late item", `{"MediaContainer":{"totalSize":1,"size":1,"Metadata":[` + item + `]}}`, true, false},
		{"empty", `{"MediaContainer":{"totalSize":0,"size":0}}`, false, false},
		{"ignored filter", `{"MediaContainer":{"totalSize":23852,"size":1,"Metadata":[` + item + `]}}`, false, true},
		{"missing total", `{"MediaContainer":{"size":1,"Metadata":[` + item + `]}}`, false, true},
		{"wrong item", `{"MediaContainer":{"totalSize":1,"Metadata":[{"ratingKey":"1","type":"episode"}]}}`, false, false},
		{"wrong part", `{"MediaContainer":{"totalSize":1,"Metadata":[{"ratingKey":"23852","type":"episode","Media":[{"id":10,"Part":[{"id":21,"key":"/library/parts/21/file.mp4"}]}]}]}}`, false, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path != "/library/sections/7/all" || r.URL.Query().Get("type") != "4" || r.URL.Query().Get("id") != "23852" || r.URL.Query().Get("ratingKey") != "" {
					t.Errorf("unexpected request %s", r.URL.String())
				}
				if q := r.URL.Query(); q.Get("X-Plex-Container-Start") != "0" || q.Get("X-Plex-Container-Size") != "2" {
					t.Errorf("membership request did not ask Plex for bounded pagination: %s", r.URL.String())
				}
				w.Header().Set("Content-Type", "application/json")
				fmt.Fprint(w, tt.body)
			}))
			defer server.Close()
			resolver, err := NewPlexResourceResolver(server.URL)
			if err != nil {
				t.Fatal(err)
			}
			_ = resolver.SetTrustedOrigins("pms-1", []string{server.URL})
			ctx := ContextWithPlexAccess(context.Background(), &PlexAccess{baseOrigin: server.URL, secretToken: "token", accountToken: "token", callerUUID: "caller", machineIdentifier: "pms-1"})
			got, err := (&Application{}).callerSectionHasSource(ctx, resolver, "7", "show", sharedSubtitleCandidate{RatingKey: "23852", MediaID: 10, PartID: 20})
			if got != tt.visible || (err != nil) != tt.wantErr {
				t.Fatalf("visible=%v err=%v", got, err)
			}
		})
	}
}

func TestSharedVisibilityBoundedDeniedSources(t *testing.T) {
	calls := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `{"MediaContainer":{"totalSize":0}}`)
	}))
	defer server.Close()
	resolver, err := NewPlexResourceResolver(server.URL)
	if err != nil {
		t.Fatal(err)
	}
	_ = resolver.SetTrustedOrigins("pms-1", []string{server.URL})
	ctx := ContextWithPlexAccess(context.Background(), &PlexAccess{baseOrigin: server.URL, secretToken: "token", accountToken: "token", callerUUID: "caller", machineIdentifier: "pms-1"})
	candidates := make([]sharedSubtitleCandidate, maxSharedSubtitleSourceChecks+10)
	for i := range candidates {
		candidates[i] = sharedSubtitleCandidate{MachineIdentifier: "pms-1", SectionUUID: "s", SectionKey: "1", SectionType: "movie", ScanID: "scan", RatingKey: fmt.Sprint(i + 1)}
	}
	got, err := (&Application{machineIdentifier: "pms-1"}).authorizeSharedSubtitleCandidatesBySection(ctx, resolver, candidates, map[string]string{"s": "movie"}, map[string]string{"s": "1"})
	if err != nil || len(got) != 0 || calls != maxSharedSubtitleSourceChecks {
		t.Fatalf("got=%v calls=%d err=%v", got, calls, err)
	}
}
