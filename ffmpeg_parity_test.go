package main

import (
	"fmt"
	"sort"
	"strings"
	"testing"

	ffmpeg "github.com/u2takey/ffmpeg-go"
)

// keys intentionally allowed to differ between preview and render.
var intentionalPreviewRenderDifferences = map[string]bool{
	// Output container/muxing strategy and source-metadata handling are the
	// structural reasons the two pipelines cannot be fully identical.
	"movflags":     true,
	"map_chapters": true,
	"map_metadata": true,
	"metadata":     true,
	// Height is caller-chosen for renders; previews are fixed at 720p.
	"vf":             true,
	"filter_complex": true,
}

// TestPreviewAndRenderProduceIdenticalArgs is the regression guard for
// preview/render drift. The two pipelines historically carried near-duplicate
// copies of the codec switch, and two NVENC settings (constqp and
// extra_hw_frames) were applied to renders but not previews, so a preview did
// not faithfully represent the file it preceded.
func TestPreviewAndRenderProduceIdenticalArgs(t *testing.T) {
	codecs := []Codec{CodecLibx264, CodecH264VAAPI, CodecH264NVENC}
	subs := []struct {
		name  string
		file  string
		index int
	}{
		{name: "none", index: -1},
		{name: "embedded", index: 2},
		{name: "text", file: "/tmp/sub.srt", index: -1},
	}

	for _, codec := range codecs {
		for _, sub := range subs {
			// QP is compared at the same value on both sides: preview has no
			// user-selectable QP, so comparing a non-zero render QP against the
			// preview default would compare different intents, not drift.
			for _, qp := range []int{0, 20} {
				name := fmt.Sprintf("%s/%s/qp%d", codec, sub.name, qp)
				t.Run(name, func(t *testing.T) {
					renderIn, renderOut, err := buildArgsForTest(transcodeSpec{
						Codec:              codec,
						Height:             720,
						QP:                 qp,
						AudioMode:          AudioModeStandard,
						SubtitleFile:       sub.file,
						SubtitleIndex:      sub.index,
						SubtitleOffsetMs:   0,
						MetadataTags:       []string{"title=Example"},
						StripInputChapters: true,
						StripInputMetadata: true,
					})
					if err != nil {
						t.Fatalf("render args: %v", err)
					}
					previewIn, previewOut, err := buildArgsForTest(transcodeSpec{
						Codec:            codec,
						Height:           defaultPreviewHeight,
						QP:               qp,
						AudioMode:        AudioModeStandard,
						SubtitleFile:     sub.file,
						SubtitleIndex:    sub.index,
						SubtitleOffsetMs: 0,
						FragmentedOutput: true,
					})
					if err != nil {
						t.Fatalf("preview args: %v", err)
					}
					assertNoDrift(t, "input", renderIn, previewIn)
					assertNoDrift(t, "output", renderOut, previewOut)
				})
			}
		}
	}
}

// Watermarks are a deliverable-export detail, not part of the preview. Exercise
// the shared argument builder with the render flag both on and off so the
// preview's software and hardware filter graphs stay unchanged.
func TestTranscodeWatermarkIsRenderOnlyAcrossCodecs(t *testing.T) {
	for _, codec := range []Codec{CodecLibx264, CodecH264VAAPI, CodecH264NVENC} {
		for _, sub := range []struct {
			name  string
			file  string
			index int
		}{
			{name: "none", index: -1},
			{name: "text", file: "/tmp/sub.srt", index: -1},
			{name: "pgs", index: 2},
		} {
			t.Run(string(codec)+"/"+sub.name, func(t *testing.T) {
				_, rendered, err := buildArgsForTest(transcodeSpec{
					Codec: codec, Height: 720, SubtitleFile: sub.file, SubtitleIndex: sub.index,
					Watermark: true, WatermarkAnimMs: watermarkMaxAnimationMs,
				})
				if err != nil {
					t.Fatal(err)
				}
				filterGraph := fmt.Sprint(rendered["vf"], rendered["filter_complex"])
				if !strings.Contains(filterGraph, "drawtext=") || !strings.Contains(filterGraph, "CUTSCENE") ||
					!strings.Contains(filterGraph, "alpha=") || !strings.Contains(filterGraph, "pow(") || !strings.Contains(filterGraph, "sin(") {
					t.Errorf("render graph does not include animated Cutscene badge: %s", filterGraph)
				}

				_, preview, err := buildArgsForTest(transcodeSpec{
					Codec: codec, Height: defaultPreviewHeight, SubtitleFile: sub.file, SubtitleIndex: sub.index,
				})
				if err != nil {
					t.Fatal(err)
				}
				previewGraph := fmt.Sprint(preview["vf"], preview["filter_complex"])
				if strings.Contains(previewGraph, "drawtext=") || strings.Contains(previewGraph, "CUTSCENE") {
					t.Errorf("preview graph unexpectedly includes watermark: %s", previewGraph)
				}
			})
		}
	}
}

func TestWatermarkAnimationDurationAdaptsToClipLength(t *testing.T) {
	tests := []struct {
		clipMs int64
		wantMs int64
	}{
		{clipMs: 1, wantMs: 0},
		{clipMs: watermarkStaticClipMs, wantMs: 0},
		{clipMs: 300, wantMs: 100},
		{clipMs: 2000, wantMs: 666},
		{clipMs: 30000, wantMs: watermarkMaxAnimationMs},
	}
	for _, tt := range tests {
		if got := watermarkAnimationDurationMs(tt.clipMs); got != tt.wantMs {
			t.Errorf("watermark animation for %dms clip = %dms, want %dms", tt.clipMs, got, tt.wantMs)
		}
	}
}

func buildArgsForTest(spec transcodeSpec) (ffmpeg.KwArgs, ffmpeg.KwArgs, error) {
	input := ffmpeg.KwArgs{"ss": "00:00:00", "to": "00:01:00"}
	output := ffmpeg.KwArgs{}
	if err := buildTranscodeArgs(spec, input, output); err != nil {
		return nil, nil, err
	}
	return input, output, nil
}

func assertNoDrift(t *testing.T, which string, render, preview ffmpeg.KwArgs) {
	t.Helper()
	var keys []string
	for k := range render {
		keys = append(keys, k)
	}
	for k := range preview {
		if _, ok := render[k]; !ok {
			keys = append(keys, k)
		}
	}
	sort.Strings(keys)
	for _, k := range keys {
		if intentionalPreviewRenderDifferences[k] {
			continue
		}
		rv, rok := render[k]
		pv, pok := preview[k]
		if rok != pok {
			t.Errorf("%s arg %q: render=%v (present=%v) preview=%v (present=%v); drift is not intentional",
				which, k, rv, rok, pv, pok)
			continue
		}
		if fmt.Sprint(rv) != fmt.Sprint(pv) {
			t.Errorf("%s arg %q: render=%v preview=%v; drift is not intentional", which, k, rv, pv)
		}
	}
}

// TestTranscodeArgsNVENCDefaults pins the NVENC software-decode/GPU-upload
// pipeline and encoder defaults.
func TestTranscodeArgsNVENCDefaults(t *testing.T) {
	input, output, err := buildArgsForTest(transcodeSpec{
		Codec:            CodecH264NVENC,
		Height:           defaultPreviewHeight,
		SubtitleIndex:    -1,
		FragmentedOutput: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	for _, key := range []string{"hwaccel", "hwaccel_output_format", "extra_hw_frames"} {
		if _, ok := input[key]; ok {
			t.Errorf("input unexpectedly retains %s: %v", key, input[key])
		}
	}
	if got := output["vf"]; got != "format=yuv420p,hwupload_cuda,scale_cuda=-2:720" {
		t.Errorf("output vf = %v, want software normalization, GPU upload, then GPU scaling", got)
	}
	if got := output["rc"]; got != "constqp" {
		t.Errorf("output rc = %v, want constqp when no QP is requested", got)
	}
	if got := output["qp"]; got != defaultNVENCQP {
		t.Errorf("output qp = %v, want %d", got, defaultNVENCQP)
	}
	if got := output["b:v"]; got != "0K" {
		t.Errorf("output b:v = %v, want 0K under constqp", got)
	}
}

func TestTranscodeArgsNVENCSubtitlePipelines(t *testing.T) {
	tests := []struct {
		name, file          string
		index, height       int
		offset              int64
		wantVF, wantComplex string
		wantMap             bool
	}{
		{name: "none_height0", index: -1, wantVF: "format=yuv420p,hwupload_cuda"},
		{name: "none_height720", index: -1, height: 720, wantVF: "format=yuv420p,hwupload_cuda,scale_cuda=-2:720"},
		{name: "text_height0", file: "/tmp/sub.srt", index: -1, wantVF: "subtitles=filename='/tmp/sub.srt',format=yuv420p,hwupload_cuda"},
		{name: "text_height720", file: "/tmp/sub.srt", index: -1, height: 720, wantVF: "subtitles=filename='/tmp/sub.srt',format=yuv420p,hwupload_cuda,scale_cuda=-2:720"},
		{name: "pgs_positive", index: 2, height: 720, offset: 250, wantComplex: "[0:s:2]setpts=PTS+250/1000/TB[sub];[0:v][sub]overlay,format=yuv420p,hwupload_cuda,scale_cuda=-2:720[out]", wantMap: true},
		{name: "pgs_negative_height0", index: 2, offset: -125, wantComplex: "[0:s:2]setpts=PTS-125/1000/TB[sub];[0:v][sub]overlay,format=yuv420p,hwupload_cuda[out]", wantMap: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			input := ffmpeg.KwArgs{"hwaccel": "cuda", "hwaccel_output_format": "cuda", "extra_hw_frames": 8}
			output := ffmpeg.KwArgs{}
			err := buildTranscodeArgs(transcodeSpec{Codec: CodecH264NVENC, Height: tt.height, SubtitleFile: tt.file, SubtitleIndex: tt.index, SubtitleOffsetMs: tt.offset}, input, output)
			if err != nil {
				t.Fatal(err)
			}
			if output["vcodec"] != CodecH264NVENC {
				t.Errorf("vcodec = %v", output["vcodec"])
			}
			for _, key := range []string{"hwaccel", "hwaccel_output_format", "extra_hw_frames"} {
				if _, ok := input[key]; ok {
					t.Errorf("input retains %s=%v", key, input[key])
				}
			}
			if tt.wantVF != "" && output["vf"] != tt.wantVF {
				t.Errorf("vf = %q, want %q", output["vf"], tt.wantVF)
			}
			if tt.wantComplex != "" && output["filter_complex"] != tt.wantComplex {
				t.Errorf("filter_complex = %q, want %q", output["filter_complex"], tt.wantComplex)
			}
			if tt.wantMap {
				if fmt.Sprint(output["map"]) != "[[out] 0:a:0?]" {
					t.Errorf("map = %v", output["map"])
				}
			} else if _, ok := output["map"]; ok {
				t.Errorf("unexpected map: %v", output["map"])
			}
		})
	}
}

// TestTranscodeArgsNVENCExplicitQPSkipsConstqp ensures an explicit QP is
// honoured rather than being overwritten by the default.
func TestTranscodeArgsNVENCExplicitQPSkipsConstqp(t *testing.T) {
	_, output, err := buildArgsForTest(transcodeSpec{
		Codec: CodecH264NVENC,
		QP:    20,
	})
	if err != nil {
		t.Fatal(err)
	}
	if got := output["qp"]; got != 20 {
		t.Errorf("output qp = %v, want the requested 20", got)
	}
	if _, ok := output["rc"]; ok {
		t.Errorf("output rc = %v, want unset when an explicit QP is requested", output["rc"])
	}
}

// TestTranscodeArgsDoesNotEmitQPForLibx264 guards against emitting a qp that
// silently conflicts with (and is ignored by) crf.
func TestTranscodeArgsDoesNotEmitQPForLibx264(t *testing.T) {
	_, output, err := buildArgsForTest(transcodeSpec{Codec: CodecLibx264, QP: 20})
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := output["qp"]; ok {
		t.Errorf("output qp = %v, want no qp for libx264 (crf is authoritative)", output["qp"])
	}
	if got := output["crf"]; got != 23 {
		t.Errorf("output crf = %v, want 23", got)
	}
}

// TestTranscodeArgsHonoursQPForHardwareCodecs pins QP as part of the public
// render request contract: the VAAPI and NVENC encoders act on it, so an
// explicitly requested QP must reach them for either codec.
func TestTranscodeArgsHonoursQPForHardwareCodecs(t *testing.T) {
	for _, codec := range []Codec{CodecH264VAAPI, CodecH264NVENC} {
		_, output, err := buildArgsForTest(transcodeSpec{Codec: codec, QP: 20})
		if err != nil {
			t.Fatal(err)
		}
		if got := output["qp"]; got != 20 {
			t.Errorf("%s: output qp = %v, want the requested 20", codec, got)
		}
	}
}

// TestTranscodeArgsPreviewStreamsRenderSeeks pins the container difference that
// justifies keeping the two entry points separate.
func TestTranscodeArgsPreviewStreamsRenderSeeks(t *testing.T) {
	_, previewOut, err := buildArgsForTest(transcodeSpec{Codec: CodecLibx264, FragmentedOutput: true})
	if err != nil {
		t.Fatal(err)
	}
	if got := previewOut["movflags"]; got != "frag_keyframe+empty_moov" {
		t.Errorf("preview movflags = %v, want fragmented streaming flags", got)
	}
	_, renderOut, err := buildArgsForTest(transcodeSpec{Codec: CodecLibx264, StripInputChapters: true, StripInputMetadata: true})
	if err != nil {
		t.Fatal(err)
	}
	if got := renderOut["movflags"]; got != "+use_metadata_tags+faststart" {
		t.Errorf("render movflags = %v, want seekable faststart flags", got)
	}
	if got := renderOut["map_chapters"]; got != -1 {
		t.Errorf("render map_chapters = %v, want -1", got)
	}
	if got := renderOut["map_metadata"]; got != -1 {
		t.Errorf("render map_metadata = %v, want -1", got)
	}
}

// TestTranscodeSpecZeroAudioModeIsStandard pins the zero-value AudioMode to
// standard playback. The preview entry points used to take a variadic
// audioModes argument whose zero-argument form defaulted to standard; they now
// take a single AudioMode, so the zero value must keep that meaning.
func TestTranscodeSpecZeroAudioModeIsStandard(t *testing.T) {
	_, output, err := buildArgsForTest(transcodeSpec{Codec: CodecLibx264})
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := output["af"]; ok {
		t.Errorf("output af = %v, want no audio filter for the zero-value audio mode", output["af"])
	}
	if _, ok := output["ar"]; ok {
		t.Errorf("output ar = %v, want no output rate for the zero-value audio mode", output["ar"])
	}
}
