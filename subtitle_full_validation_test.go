package main

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
)

func TestExtractSubtitleFullValidation(t *testing.T) {
	dir := t.TempDir()
	ffmpeg := filepath.Join(dir, "ffmpeg")
	script := "#!/bin/sh\nfor arg do case \"$arg\" in /tmp/cutscene_subfull_*.srt) output=$arg;; esac; done\ncp \"$SUBTITLE_FIXTURE\" \"$output\"\n"
	if err := os.WriteFile(ffmpeg, []byte(script), 0700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	fixture := filepath.Join(dir, "fixture.srt")
	t.Setenv("SUBTITLE_FIXTURE", fixture)

	tests := []struct {
		name      string
		content   string
		wantEmpty bool
		wantError bool
	}{
		{"malformed after valid cue", "1\n00:00:01,000 --> 00:00:02,000\nvalid\n\n2\n00:00:03,000 --> invalid\nbad\n", false, true},
		{"empty", "", true, true},
		{"blank cue", "1\n00:00:01,000 --> 00:00:02,000\n   \n\n", true, true},
		{"valid", "1\n00:00:01,000 --> 00:00:02,000\nvalid\n\n", false, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if err := os.WriteFile(fixture, []byte(tt.content), 0600); err != nil {
				t.Fatal(err)
			}
			path, err := ExtractSubtitleFull("input", 0)
			if path != "" {
				t.Cleanup(func() { _ = os.Remove(path) })
			}
			if (err != nil) != tt.wantError || errors.Is(err, ErrNoUsableSubtitleCues) != tt.wantEmpty {
				t.Fatalf("path=%q error=%v; want error=%v empty=%v", path, err, tt.wantError, tt.wantEmpty)
			}
			if tt.wantError && path != "" {
				t.Fatalf("failed extraction returned path %q", path)
			}
		})
	}
}
