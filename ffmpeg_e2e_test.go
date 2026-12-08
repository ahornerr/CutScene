package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
)

// TestMain makes a missing FFmpeg a hard failure in CI while still allowing a
// bare `go test` on a developer machine without FFmpeg to pass.
//
// Without this, the guard below skips silently: CI reported the suite green and
// "ok" while this test never executed, because the GitHub runner image does not
// ship FFmpeg. Skipping must be visible.
func TestMain(m *testing.M) {
	if os.Getenv("CI") != "" {
		if _, err := exec.LookPath("ffmpeg"); err != nil {
			fmt.Fprintln(os.Stderr, "CI is set but ffmpeg is not installed; the end-to-end preview/render tests would be skipped.")
			fmt.Fprintln(os.Stderr, "Install ffmpeg (apt-get install -y ffmpeg) so CI exercises them.")
			os.Exit(1)
		}
	}

	// Initialise the session store for the whole package. main() does this
	// after loading the configuration because the location depends on
	// storage.root; tests construct API values directly and bypass main, so
	// they must initialise it here.
	sessionDir, err := os.MkdirTemp("", "cutscene-test-session-*")
	if err != nil {
		fmt.Fprintln(os.Stderr, "could not create test session directory:", err)
		os.Exit(1)
	}
	if err := configureSessionStore(sessionDir, false); err != nil {
		fmt.Fprintln(os.Stderr, "could not initialise test session store:", err)
		os.RemoveAll(sessionDir)
		os.Exit(1)
	}

	code := m.Run()
	os.RemoveAll(sessionDir)
	os.Exit(code)
}

// TestPreviewAndRenderProduceEquivalentVideo exercises both pipelines for real
// against the same source and compares decoded pixels. Argument assertions
// cannot prove the refactor kept a preview faithful to the render it precedes.
//
// Render is given the preview height because previews are fixed at
// defaultPreviewHeight while renders are user-selectable; comparing a native
// resolution render against a 720p preview would compare different requests.
func TestPreviewAndRenderProduceEquivalentVideo(t *testing.T) {
	if _, lookErr := exec.LookPath("ffmpeg"); lookErr != nil {
		t.Skip("ffmpeg is not installed; skipping end-to-end encode comparison (set CI=true to make this fatal)")
	}
	dir := t.TempDir()
	source := filepath.Join(dir, "source.mp4")
	if out, err := exec.Command("ffmpeg", "-hide_banner", "-loglevel", "error",
		"-f", "lavfi", "-i", "testsrc2=d=2:s=320x240", "-t", "2",
		"-c:v", "libx264", "-crf", "23", "-pix_fmt", "yuv420p", "-y", source).CombinedOutput(); err != nil {
		t.Fatalf("creating the source clip failed: %v\n%s", err, out)
	}

	rendered := filepath.Join(dir, "render.mp4")
	if _, err := DoFfmpeg(FfmpegParams{
		URL:        source,
		From:       "00:00:00",
		To:         "00:00:02",
		Filename:   "render.mp4",
		OutputPath: rendered,
		Codec:      CodecLibx264,
		Height:     defaultPreviewHeight,
		AudioMode:  AudioModeStandard,
		// -1 so no subtitle handling is involved; subtitle paths are covered
		// by the argument-level tests.
		SubtitleIndex: -1,
		Context:       context.Background(),
	}); err != nil {
		t.Fatalf("render failed: %v", err)
	}

	var streamed bytes.Buffer
	if err := DoFfmpegPreviewContextWithSubtitleOffset(
		context.Background(), source, "00:00:00", "00:00:02", "", -1,
		CodecLibx264, &streamed, AudioModeStandard, 0,
	); err != nil {
		t.Fatalf("preview failed: %v", err)
	}
	if streamed.Len() == 0 {
		t.Fatal("preview produced no output")
	}
	previewFile := filepath.Join(dir, "preview.mp4")
	if err := os.WriteFile(previewFile, streamed.Bytes(), 0o600); err != nil {
		t.Fatal(err)
	}

	renderPixels := decodeGrayFrames(t, rendered)
	previewPixels := decodeGrayFrames(t, previewFile)
	if len(renderPixels) == 0 {
		t.Fatal("render produced no decodable frames")
	}
	if len(renderPixels) != len(previewPixels) {
		t.Fatalf("decoded sample counts differ: render=%d preview=%d",
			len(renderPixels), len(previewPixels))
	}
	worst := 0
	total := 0
	for i := range renderPixels {
		diff := int(renderPixels[i]) - int(previewPixels[i])
		if diff < 0 {
			diff = -diff
		}
		if diff > worst {
			worst = diff
		}
		total += diff
	}
	// A tiny threshold absorbs encoder nondeterminism while still failing if
	// the two pipelines genuinely diverge (different filters, scaling, or
	// subtitle handling produce large differences).
	if worst > 2 {
		t.Errorf("preview and render decoded pixels differ (max delta %d, mean %.4f); the preview no longer represents the render",
			worst, float64(total)/float64(len(renderPixels)))
	}
}

func TestRenderedExportBurnsWatermarkAndKeepsAudioTiming(t *testing.T) {
	if _, lookErr := exec.LookPath("ffmpeg"); lookErr != nil {
		t.Skip("ffmpeg is not installed; skipping end-to-end watermark render")
	}
	if _, lookErr := exec.LookPath("ffprobe"); lookErr != nil {
		t.Skip("ffprobe is not installed; skipping watermark/audio verification")
	}

	dir := t.TempDir()
	source := filepath.Join(dir, "source.mp4")
	if out, err := exec.Command("ffmpeg", "-hide_banner", "-loglevel", "error",
		"-f", "lavfi", "-i", "color=c=0x203040:s=320x240:r=25:d=4",
		"-f", "lavfi", "-i", "sine=frequency=440:sample_rate=48000:duration=4",
		"-map", "0:v:0", "-map", "1:a:0", "-c:v", "libx264", "-pix_fmt", "yuv420p",
		"-c:a", "aac", "-shortest", "-y", source).CombinedOutput(); err != nil {
		t.Fatalf("creating the source clip failed: %v\n%s", err, out)
	}

	rendered := filepath.Join(dir, "render.mp4")
	if _, err := DoFfmpeg(FfmpegParams{
		URL: source, From: "00:00:01", To: "00:00:03", Filename: "render.mp4",
		OutputPath: rendered, Codec: CodecLibx264, Height: 240, AudioMode: AudioModeStandard,
		SubtitleIndex: -1, Watermark: true, WatermarkAnimMs: watermarkAnimationDurationMs(2000),
		Context: context.Background(),
	}); err != nil {
		t.Fatalf("watermarked render failed: %v", err)
	}
	// The dark test card makes the orange CUTSCENE mark measurable. This
	// non-zero source seek also proves the entrance starts at clip time zero.
	const markCrop = "crop=120:60:200:175"
	const motionThreshold uint8 = 96
	start, startFound := brightPixelBounds(decodeGrayCropAt(t, rendered, markCrop, 0), 120, 60, motionThreshold)
	entry, entryFound := brightPixelBounds(decodeGrayCropAt(t, rendered, markCrop, 4), 120, 60, motionThreshold)
	entryNext, entryNextFound := brightPixelBounds(decodeGrayCropAt(t, rendered, markCrop, 5), 120, 60, motionThreshold)
	overshoot, overshootFound := brightPixelBounds(decodeGrayCropAt(t, rendered, markCrop, 7), 120, 60, motionThreshold)
	snapBack, snapBackFound := brightPixelBounds(decodeGrayCropAt(t, rendered, markCrop, 10), 120, 60, motionThreshold)
	snapNext, snapNextFound := brightPixelBounds(decodeGrayCropAt(t, rendered, markCrop, 12), 120, 60, motionThreshold)
	settled, settledFound := brightPixelBounds(decodeGrayCropAt(t, rendered, markCrop, 15), 120, 60, motionThreshold)
	hold, holdFound := brightPixelBounds(decodeGrayCropAt(t, rendered, markCrop, 30), 120, 60, motionThreshold)
	if !entryFound || !overshootFound || !snapBackFound || !settledFound || !holdFound {
		t.Fatalf("watermark was not visible through the entrance and hold frames: start=%+v/%t entry=%+v/%t overshoot=%+v/%t snap=%+v/%t settled=%+v/%t hold=%+v/%t",
			start, startFound, entry, entryFound, overshoot, overshootFound, snapBack, snapBackFound, settled, settledFound, hold, holdFound)
	}
	if startFound || !entryNextFound || !snapNextFound {
		t.Fatalf("expected an offscreen start and adjacent motion frames: start=%+v/%t entry-next=%+v/%t snap-next=%+v/%t",
			start, startFound, entryNext, entryNextFound, snapNext, snapNextFound)
	}
	if entry == entryNext || entryNext == overshoot || overshoot == snapBack || snapBack == snapNext || snapBack == settled {
		t.Errorf("watermark did not visibly slam, overshoot, and snap back: entry=%+v next=%+v overshoot=%+v snap=%+v next=%+v settled=%+v",
			entry, entryNext, overshoot, snapBack, snapNext, settled)
	}
	if settled != hold {
		t.Errorf("watermark did not hold its final placement: settled=%+v hold=%+v", settled, hold)
	}
	// This pixel is inside the black backing but outside the glyphs; compare
	// the source-start frame with the settled badge.
	initialBacking := meanGray(decodeGrayCropAt(t, rendered, "crop=2:2:228:214", 0))
	settledBacking := meanGray(decodeGrayCropAt(t, rendered, "crop=2:2:228:214", 15))
	if initialBacking <= settledBacking+5 {
		t.Errorf("badge backing did not arrive with the text: initial=%.1f settled=%.1f", initialBacking, settledBacking)
	}
	opposite := decodeGrayCropAt(t, rendered, "crop=120:60:0:0", 15)
	for _, pixel := range opposite {
		if pixel > 160 {
			t.Fatal("unexpected bright mark found in the upper-left corner")
		}
	}
	// At 240p the measured gray background is around 45. A dark reading at
	// either extreme edge means the translucent box has touched the frame.
	if meanGray(decodeGrayCropAt(t, rendered, "crop=2:2:318:238", 15)) < 38 {
		t.Fatal("watermark backing reaches the right frame edge")
	}
	if meanGray(decodeGrayCropAt(t, rendered, "crop=2:2:250:238", 15)) < 38 {
		t.Fatal("watermark backing reaches the bottom frame edge")
	}

	probeOutput, err := exec.Command("ffprobe", "-v", "error", "-show_entries",
		"stream=codec_type,duration", "-of", "json", rendered).Output()
	if err != nil {
		t.Fatalf("probing rendered streams failed: %v", err)
	}
	var probe struct {
		Streams []struct {
			CodecType string  `json:"codec_type"`
			Duration  float64 `json:"duration,string"`
		} `json:"streams"`
	}
	if err := json.Unmarshal(probeOutput, &probe); err != nil {
		t.Fatalf("parsing rendered stream metadata failed: %v", err)
	}
	audioFound := false
	videoDuration := 0.0
	audioDuration := 0.0
	for _, stream := range probe.Streams {
		if stream.CodecType == "audio" {
			audioFound = true
			audioDuration = stream.Duration
		}
		if stream.CodecType == "video" {
			videoDuration = stream.Duration
		}
	}
	if !audioFound {
		t.Fatal("rendered clip has no audio stream")
	}
	if math.Abs(videoDuration-2) > 0.12 {
		t.Errorf("rendered video duration = %.3fs, want approximately 2s", videoDuration)
	}
	if math.Abs(audioDuration-2) > 0.12 {
		t.Errorf("rendered audio duration = %.3fs, want approximately 2s", audioDuration)
	}
}

func decodeGrayCropAt(t *testing.T, path, crop string, frame int) []byte {
	t.Helper()
	out, err := exec.Command("ffmpeg", "-hide_banner", "-loglevel", "error", "-i", path,
		"-vf", fmt.Sprintf("select='eq(n,%d)',%s,format=gray", frame, crop),
		"-frames:v", "1", "-f", "rawvideo", "-").Output()
	if err != nil {
		t.Fatalf("decoding %s failed: %v", filepath.Base(path), err)
	}
	return out
}

type pixelBounds struct {
	minX int
	minY int
	maxX int
	maxY int
}

func brightPixelBounds(pixels []byte, width, height int, threshold uint8) (pixelBounds, bool) {
	bounds := pixelBounds{minX: width, minY: height, maxX: -1, maxY: -1}
	if len(pixels) < width*height {
		return bounds, false
	}
	for y := 0; y < height; y++ {
		for x := 0; x < width; x++ {
			if pixels[y*width+x] <= threshold {
				continue
			}
			if x < bounds.minX {
				bounds.minX = x
			}
			if y < bounds.minY {
				bounds.minY = y
			}
			if x > bounds.maxX {
				bounds.maxX = x
			}
			if y > bounds.maxY {
				bounds.maxY = y
			}
		}
	}
	return bounds, bounds.maxX >= 0
}

func meanGray(pixels []byte) float64 {
	if len(pixels) == 0 {
		return 0
	}
	total := 0
	for _, pixel := range pixels {
		total += int(pixel)
	}
	return float64(total) / float64(len(pixels))
}

// decodeGrayFrames decodes path to small grayscale raw frames for comparison.
func decodeGrayFrames(t *testing.T, path string) []byte {
	t.Helper()
	out, err := exec.Command("ffmpeg", "-hide_banner", "-loglevel", "error",
		"-i", path, "-vf", "scale=32:24,format=gray", "-f", "rawvideo", "-").Output()
	if err != nil {
		t.Fatalf("decoding %s failed: %v", filepath.Base(path), err)
	}
	return out
}
