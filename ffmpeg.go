package main

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	ffmpeg "github.com/u2takey/ffmpeg-go"
	"io"
	"math"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
)

type Codec string

const (
	CodecH264VAAPI Codec = "h264_vaapi"
	CodecH264NVENC Codec = "h264_nvenc"
	CodecLibx264   Codec = "libx264"
)

type AudioMode string

const (
	AudioModeStandard           AudioMode = "standard"
	AudioModeDialogue           AudioMode = "dialogue"
	AudioModeDialogueNormalized AudioMode = "dialogue_normalized"
)

const dialogueAudioFilter = "pan=stereo|FL<FL+0.85*FC+0.50*BL+0.50*SL|FR<FR+0.85*FC+0.50*BR+0.50*SR,alimiter=limit=0.95:attack=5:release=50:latency=1:level=0"

var ErrNoUsableSubtitleCues = errors.New("no usable subtitle cues")

type subtitleSRTWriteError struct {
	operation string
	err       error
}

func (e *subtitleSRTWriteError) Error() string {
	return fmt.Sprintf("subtitle SRT %s failed: %v", e.operation, e.err)
}

func (e *subtitleSRTWriteError) Unwrap() error { return e.err }

func subtitleSRTIOError(operation string, err error) error {
	if err == nil {
		return nil
	}
	return &subtitleSRTWriteError{operation: operation, err: err}
}

func escapeFFmpegFilterFilename(path string) string {
	var escaped strings.Builder
	escaped.WriteByte('\'')
	for _, r := range path {
		switch r {
		case '\\', '\'', ':', ',', ';', '[', ']', '=':
			escaped.WriteByte('\\')
		}
		escaped.WriteRune(r)
	}
	escaped.WriteByte('\'')
	return escaped.String()
}

func subtitlesFilter(filename string) string {
	return "subtitles=filename=" + escapeFFmpegFilterFilename(filename)
}

// ffmpegDefaultOutputDir is where a clip is written when the caller does not
// supply an explicit output path.
const ffmpegDefaultOutputDir = "/tmp"

// safeFfmpegOutputPath resolves a caller-supplied output name inside dir,
// reducing it to a single filename element first. Names can originate from
// Plex metadata, which is not trusted input: a title carrying path separators
// or ".." must never be able to steer FFmpeg output outside dir. filepath.Join
// alone is not sufficient because it cleans ".." segments, which turns
// "../../etc/x.mp4" into an absolute path outside the intended directory.
func safeFfmpegOutputPath(dir, name string) (string, error) {
	base := filepath.Base(strings.TrimSpace(name))
	if base == "" || base == "." || base == ".." || base == string(filepath.Separator) {
		return "", fmt.Errorf("refusing unsafe output filename %q", name)
	}
	return filepath.Join(dir, base), nil
}

// Subtitle offsets are deliberately bounded to keep timestamp arithmetic
// predictable and to match the maximum supported clip duration.
const maxSubtitleOffsetMs int64 = 15 * 60 * 1000

func validateSubtitleOffsetMs(offset int64) error {
	if offset < -maxSubtitleOffsetMs || offset > maxSubtitleOffsetMs {
		return fmt.Errorf("subtitleOffsetMs must be between -%d and %d", maxSubtitleOffsetMs, maxSubtitleOffsetMs)
	}
	return nil
}

func parseSubtitleOffsetMs(value string) (int64, error) {
	if value == "" {
		return 0, nil
	}
	offset, err := strconv.ParseInt(value, 10, 64)
	if err != nil {
		return 0, fmt.Errorf("invalid subtitleOffsetMs: %w", err)
	}
	if err := validateSubtitleOffsetMs(offset); err != nil {
		return 0, err
	}
	return offset, nil
}

func saturatingAddInt64(a, b int64) int64 {
	if b > 0 && a > math.MaxInt64-b {
		return math.MaxInt64
	}
	if b < 0 && a < math.MinInt64-b {
		return math.MinInt64
	}
	return a + b
}

func parseAudioMode(value string) (AudioMode, error) {
	if value == "" {
		return AudioModeStandard, nil
	}
	mode := AudioMode(value)
	switch mode {
	case AudioModeStandard, AudioModeDialogue, AudioModeDialogueNormalized:
		return mode, nil
	default:
		return "", fmt.Errorf("unsupported audio mode %q", value)
	}
}

func configureAudioOutput(outputArgs ffmpeg.KwArgs, mode AudioMode) error {
	parsedMode, err := parseAudioMode(string(mode))
	if err != nil {
		return err
	}
	if parsedMode == AudioModeStandard {
		return nil
	}

	filter := dialogueAudioFilter
	if parsedMode == AudioModeDialogueNormalized {
		filter += ",loudnorm=I=-16:LRA=11:TP=-1.5:linear=false:print_format=none,aresample=48000"
		outputArgs["ar"] = 48000
	}
	outputArgs["af"] = filter
	return nil
}

type boundedBuffer struct {
	buf       bytes.Buffer
	max       int
	truncated bool
}

func (b *boundedBuffer) Write(p []byte) (int, error) {
	if b.max <= 0 || b.buf.Len() >= b.max {
		b.truncated = true
		return len(p), nil
	}
	remaining := b.max - b.buf.Len()
	if len(p) > remaining {
		_, _ = b.buf.Write(p[:remaining])
		b.truncated = true
		return len(p), nil
	}
	return b.buf.Write(p)
}

func (b *boundedBuffer) String() string {
	value := b.buf.String()
	if b.truncated {
		value += "…[truncated]"
	}
	return value
}

func init() {
	// Compiled commands include authenticated source URLs; never log them.
	ffmpeg.LogCompiledCommand = false
}

type FfmpegParams struct {
	URL              string
	From             string
	To               string
	Filename         string
	Height           int
	QP               int
	Codec            Codec
	AudioMode        AudioMode
	SubtitleFile     string
	SubtitleIndex    int // >= 0 for PGS overlay via overlay filter
	SubtitleOffsetMs int64
	Watermark        bool
	WatermarkAnimMs  int64
	OutputPath       string
	Context          context.Context
	Metadata         FfmpegParamsMetadata
}

// Keep the mark text-only so exports do not need a separately deployed image.
// Relative sizing and an inset keep it legible across render dimensions.
const cutsceneWatermarkDrawtext = "drawtext=font='DejaVu Sans':text='CUTSCENE':fontsize=max(14\\,h*0.03):fontcolor=#ffab1e@0.98:box=1:boxcolor=black@0.78:boxborderw=6"
const cutsceneWatermarkFilter = cutsceneWatermarkDrawtext + ":x=w-text_w-max(6\\,h*0.02)-6:y=h-text_h-max(6\\,h*0.02)-6"

func appendVideoFilter(filters, filter string) string {
	if filter == "" {
		return filters
	}
	if filters == "" {
		return filter
	}
	return filters + "," + filter
}

const (
	watermarkMaxAnimationMs int64 = 900
	watermarkStaticClipMs   int64 = 200
)

// Give ordinary clips a full, quick entrance; very short clips skip movement
// so the badge does not disappear in an export with only a frame or two.
func watermarkAnimationDurationMs(clipDurationMs int64) int64 {
	if clipDurationMs <= watermarkStaticClipMs {
		return 0
	}
	duration := clipDurationMs / 3
	if duration > watermarkMaxAnimationMs {
		duration = watermarkMaxAnimationMs
	}
	return duration
}

func watermarkFilter(enabled bool, animationMs int64) string {
	if !enabled {
		return ""
	}
	if animationMs <= 0 {
		return cutsceneWatermarkFilter
	}
	total := float64(animationMs) / 1000
	entry := total * 0.55
	reboundEnd := total * 0.75
	pulseStart := total * 0.75
	pulseEnd := total * 0.90
	baseX := "w-text_w-max(6\\,h*0.02)-6"
	x := fmt.Sprintf(
		"%s+if(lt(t\\,%.3f)\\,w*0.46*pow(1-t/%.3f\\,2)-w*0.12*sin(PI*t/%.3f)\\,if(lt(t\\,%.3f)\\,-w*0.035*sin(PI*(t-%.3f)/%.3f)\\,0))",
		baseX, entry, entry, entry, reboundEnd, entry, reboundEnd-entry,
	)
	alpha := fmt.Sprintf(
		"if(lt(t\\,%.3f)\\,0.45+0.55*t/%.3f\\,if(lt(t\\,%.3f)\\,1\\,if(lt(t\\,%.3f)\\,0.72+0.28*(t-%.3f)/%.3f\\,1)))",
		entry, entry, pulseStart, pulseEnd, pulseStart, pulseEnd-pulseStart,
	)
	return fmt.Sprintf("%s:x=%s:y=h-text_h-max(6\\,h*0.02)-6:alpha=%s", cutsceneWatermarkDrawtext, x, alpha)
}

func subtitleOverlayFilter(index int, offsetMs int64, suffix string) string {
	if offsetMs == 0 {
		return fmt.Sprintf("[0:v][0:s:%d]overlay%s", index, suffix)
	}
	return fmt.Sprintf("[0:s:%d]setpts=PTS%+d/1000/TB[sub];[0:v][sub]overlay%s", index, offsetMs, suffix)
}

func configureFFmpegHTTPRecovery(inputArgs ffmpeg.KwArgs, rawURL string) {
	parsed, err := url.Parse(strings.TrimSpace(rawURL))
	if err != nil || parsed.Host == "" || (parsed.Scheme != "http" && parsed.Scheme != "https") {
		return
	}
	inputArgs["reconnect"] = "1"
	inputArgs["reconnect_streamed"] = "1"
	inputArgs["reconnect_on_network_error"] = "1"
	inputArgs["reconnect_on_http_error"] = "502,503,504"
	inputArgs["reconnect_delay_max"] = "5"
	inputArgs["rw_timeout"] = "60000000"
}

type FfmpegParamsMetadata struct {
	Title        string
	Show         string
	SeasonNumber int
	EpisodeID    int
	Year         int
}

func configureNVENCTextSubtitle(inputArgs, outputArgs ffmpeg.KwArgs, subtitleFile string, height int, watermark bool, watermarkAnimMs int64) {
	// Text subtitles are rendered in software. Do not ask FFmpeg to decode the
	// source into CUDA frames before the subtitles filter runs; this also keeps
	// Main10 sources available to the software filter as 8-bit frames.
	delete(inputArgs, "hwaccel")
	delete(inputArgs, "hwaccel_output_format")
	delete(inputArgs, "extra_hw_frames")

	vf := subtitlesFilter(subtitleFile)
	vf = appendVideoFilter(vf, "format=yuv420p")
	if watermark {
		vf = appendVideoFilter(vf, watermarkFilter(true, watermarkAnimMs))
	}
	vf = appendVideoFilter(vf, "hwupload_cuda")
	if height > 0 {
		vf = appendVideoFilter(vf, fmt.Sprintf("scale_cuda=-2:%d", height))
	}
	outputArgs["vf"] = vf
}

func scaleSoftwareFilter(height int) string {
	if height <= 0 {
		return ""
	}
	return fmt.Sprintf("scale=-2:%d", height)
}

func scaleCUDAFilter(height int) string {
	if height <= 0 {
		return ""
	}
	return fmt.Sprintf("scale_cuda=-2:%d", height)
}

func scaleVAAPIFilter(height int) string {
	if height <= 0 {
		return "scale_vaapi=format=nv12"
	}
	return fmt.Sprintf("scale_vaapi=format=nv12,scale_vaapi=-2:%d", height)
}

func configureMP4Output(outputArgs ffmpeg.KwArgs) {
	outputArgs["f"] = "mp4"
}

// defaultPreviewHeight is the fixed height used for browser previews. Previews
// are not user-selectable, so they do not carry a height like renders do.
const defaultPreviewHeight = 720

// defaultNVENCQP is the constant quantization parameter applied to NVENC
// encodes when the caller does not request one.
const defaultNVENCQP = 24

// transcodeSpec describes a single transcode. The preview and render pipelines
// both build their FFmpeg arguments from this one description so that codec
// selection, hardware acceleration, scaling and subtitle handling cannot drift
// apart between the two.
//
// Only genuinely structural concerns stay outside this type: where the output
// is written (a file vs a pipe), container metadata tags, and the caller's
// chosen height.
type transcodeSpec struct {
	Codec              Codec
	Height             int
	QP                 int
	AudioMode          AudioMode
	SubtitleFile       string
	SubtitleIndex      int // >= 0 for PGS overlay via the overlay filter
	SubtitleOffsetMs   int64
	Watermark          bool // rendered exports only; previews deliberately leave this off
	WatermarkAnimMs    int64
	FragmentedOutput   bool // stream with fragmented MP4 instead of a seekable file
	MetadataTags       []string
	StripInputChapters bool
	StripInputMetadata bool
}

// buildTranscodeArgs populates inputArgs and outputArgs for a transcode. It is
// the single source of truth for codec, hardware acceleration, scaling and
// subtitle arguments, shared by preview and render.
func buildTranscodeArgs(spec transcodeSpec, inputArgs, outputArgs ffmpeg.KwArgs) error {
	if err := configureAudioOutput(outputArgs, spec.AudioMode); err != nil {
		return err
	}
	if spec.StripInputChapters {
		outputArgs["map_chapters"] = -1
	}
	if spec.StripInputMetadata {
		outputArgs["map_metadata"] = -1
	}
	if len(spec.MetadataTags) > 0 {
		outputArgs["metadata"] = spec.MetadataTags
	}
	if spec.FragmentedOutput {
		outputArgs["movflags"] = "frag_keyframe+empty_moov"
	} else {
		outputArgs["movflags"] = "+use_metadata_tags+faststart"
	}
	configureMP4Output(outputArgs)

	outputArgs["vcodec"] = spec.Codec
	// qp is only emitted for codecs that act on it. For libx264 the encoder
	// prefers crf and ignores qp, so passing it would be misleading; the VAAPI
	// and NVENC encoders do honour it, and QP is part of the public render
	// request contract for those codecs.
	if spec.Codec == CodecH264NVENC || spec.Codec == CodecH264VAAPI {
		if spec.QP > 0 {
			outputArgs["qp"] = spec.QP
		}
	}

	switch spec.Codec {
	case CodecH264VAAPI:
		inputArgs["hwaccel"] = "vaapi"
		inputArgs["hwaccel_device"] = "/dev/dri/renderD128"
		inputArgs["hwaccel_output_format"] = "vaapi"
	case CodecLibx264:
		fallthrough
	default:
	}

	switch spec.Codec {
	case CodecH264VAAPI:
		if spec.SubtitleIndex >= 0 {
			suffix := ""
			if spec.Watermark {
				delete(inputArgs, "hwaccel")
				delete(inputArgs, "hwaccel_device")
				delete(inputArgs, "hwaccel_output_format")
				suffix = appendVideoFilter(suffix, "format=yuv420p")
				suffix = appendVideoFilter(suffix, watermarkFilter(true, spec.WatermarkAnimMs))
			}
			suffix = appendVideoFilter(suffix, "format=nv12")
			suffix = appendVideoFilter(suffix, "hwupload")
			suffix = appendVideoFilter(suffix, scaleVAAPIFilter(spec.Height))
			outputArgs["filter_complex"] = subtitleOverlayFilter(spec.SubtitleIndex, spec.SubtitleOffsetMs, ","+suffix+"[out]")
			outputArgs["map"] = []string{"[out]", "0:a:0?"}
			if !spec.Watermark {
				delete(inputArgs, "hwaccel_output_format")
			}
		} else if spec.SubtitleFile != "" {
			delete(inputArgs, "hwaccel_output_format")
			if spec.Watermark {
				delete(inputArgs, "hwaccel")
				delete(inputArgs, "hwaccel_device")
			}
			vf := subtitlesFilter(spec.SubtitleFile)
			if spec.Watermark {
				vf = appendVideoFilter(vf, "format=yuv420p")
			}
			vf = appendVideoFilter(vf, watermarkFilter(spec.Watermark, spec.WatermarkAnimMs))
			vf = appendVideoFilter(vf, "format=nv12")
			vf = appendVideoFilter(vf, "hwupload")
			vf = appendVideoFilter(vf, scaleVAAPIFilter(spec.Height))
			outputArgs["vf"] = vf
		} else {
			if !spec.Watermark {
				// Keep the preview path byte-for-byte unchanged.
				outputArgs["vf"] = "hwupload," + scaleVAAPIFilter(spec.Height)
			} else {
				// Draw the mark on normalized software frames, then upload
				// them for VAAPI scaling/encoding. This avoids hardware-frame
				// pixel-format restrictions on 10-bit and unusual sources.
				delete(inputArgs, "hwaccel")
				delete(inputArgs, "hwaccel_device")
				delete(inputArgs, "hwaccel_output_format")
				vf := "format=yuv420p"
				vf = appendVideoFilter(vf, watermarkFilter(true, spec.WatermarkAnimMs))
				vf = appendVideoFilter(vf, "format=nv12")
				vf = appendVideoFilter(vf, "hwupload")
				vf = appendVideoFilter(vf, scaleVAAPIFilter(spec.Height))
				outputArgs["vf"] = vf
			}
		}
		outputArgs["compression_level"] = "0"
	case CodecH264NVENC:
		// NVENC consumes CUDA frames, but CUDA/NVDEC decoding is not reliable
		// for every source. Decode and perform subtitle work in software, then
		// normalize to 8-bit before uploading for GPU scaling and encoding.
		delete(inputArgs, "hwaccel")
		delete(inputArgs, "hwaccel_output_format")
		delete(inputArgs, "extra_hw_frames")
		if spec.SubtitleIndex >= 0 {
			suffix := "format=yuv420p"
			suffix = appendVideoFilter(suffix, watermarkFilter(spec.Watermark, spec.WatermarkAnimMs))
			suffix = appendVideoFilter(suffix, "hwupload_cuda")
			if filter := scaleCUDAFilter(spec.Height); filter != "" {
				suffix = appendVideoFilter(suffix, filter)
			}
			outputArgs["filter_complex"] = subtitleOverlayFilter(spec.SubtitleIndex, spec.SubtitleOffsetMs, ","+suffix+"[out]")
			outputArgs["map"] = []string{"[out]", "0:a:0?"}
		} else if spec.SubtitleFile != "" {
			configureNVENCTextSubtitle(inputArgs, outputArgs, spec.SubtitleFile, spec.Height, spec.Watermark, spec.WatermarkAnimMs)
		} else {
			vf := "format=yuv420p"
			vf = appendVideoFilter(vf, watermarkFilter(spec.Watermark, spec.WatermarkAnimMs))
			vf = appendVideoFilter(vf, "hwupload_cuda")
			if filter := scaleCUDAFilter(spec.Height); filter != "" {
				vf = appendVideoFilter(vf, filter)
			}
			outputArgs["vf"] = vf
		}
		if spec.QP == 0 {
			// Without an explicit QP, pin NVENC to constant quantization so a
			// preview and its render agree instead of falling back to NVENC's
			// variable-bitrate defaults.
			outputArgs["rc"] = "constqp"
			outputArgs["qp"] = defaultNVENCQP
			outputArgs["b:v"] = "0K"
		}
	case CodecLibx264:
		fallthrough
	default:
		if spec.SubtitleIndex >= 0 {
			suffix := "[out]"
			filter := scaleSoftwareFilter(spec.Height)
			if spec.Watermark {
				filter = appendVideoFilter(filter, "format=yuv420p")
			}
			filter = appendVideoFilter(filter, watermarkFilter(spec.Watermark, spec.WatermarkAnimMs))
			if filter != "" {
				suffix = "," + filter + suffix
			}
			outputArgs["filter_complex"] = subtitleOverlayFilter(spec.SubtitleIndex, spec.SubtitleOffsetMs, suffix)
			outputArgs["map"] = []string{"[out]", "0:a:0?"}
		} else {
			vf := scaleSoftwareFilter(spec.Height)
			if spec.SubtitleFile != "" {
				if vf != "" {
					vf += ","
				}
				vf += subtitlesFilter(spec.SubtitleFile)
			}
			if spec.Watermark {
				vf = appendVideoFilter(vf, "format=yuv420p")
			}
			vf = appendVideoFilter(vf, watermarkFilter(spec.Watermark, spec.WatermarkAnimMs))
			if vf != "" {
				outputArgs["vf"] = vf
			}
		}
		outputArgs["pix_fmt"] = "yuv420p"
		outputArgs["crf"] = 23
		outputArgs["video_bitrate"] = 0
		outputArgs["tune"] = "film"
	}

	return nil
}

func DoFfmpeg(params FfmpegParams) (string, error) {
	if err := validateSubtitleOffsetMs(params.SubtitleOffsetMs); err != nil {
		return params.OutputPath, err
	}
	if params.SubtitleFile != "" {
		if err := validateSubtitleFileForBurn(params.SubtitleFile); err != nil {
			if errors.Is(err, ErrNoUsableSubtitleCues) {
				params.SubtitleFile = ""
			} else {
				return params.OutputPath, errors.New("subtitle file preflight failed")
			}
		}
	}
	outputMetadata := map[string]string{
		"title":   params.Metadata.Title,
		"comment": params.From,
	}

	if params.Metadata.Show != "" {
		outputMetadata["show"] = params.Metadata.Show
	}
	if params.Metadata.SeasonNumber != 0 {
		outputMetadata["season_number"] = strconv.Itoa(params.Metadata.SeasonNumber)
	}
	if params.Metadata.EpisodeID != 0 {
		outputMetadata["episode_id"] = strconv.Itoa(params.Metadata.EpisodeID)
	}
	if params.Metadata.Year != 0 {
		outputMetadata["year"] = strconv.Itoa(params.Metadata.Year)
	}

	var metadataArr []string
	for k, v := range outputMetadata {
		metadataArr = append(metadataArr, fmt.Sprintf("%s=%s", k, v))
	}

	tmpFile := params.OutputPath
	if tmpFile == "" {
		resolved, err := safeFfmpegOutputPath(ffmpegDefaultOutputDir, params.Filename)
		if err != nil {
			return params.OutputPath, err
		}
		tmpFile = resolved
	}

	inputArgs := ffmpeg.KwArgs{
		"ss":      params.From,
		"to":      params.To,
		"hwaccel": "auto",
		// TODO: Make these two configurable, we don't want them when trying to troubleshoot
		"hide_banner": "",
		"loglevel":    "error",
	}
	// TODO: Might be a good idea to make these configurable or add support for presets
	outputArgs := ffmpeg.KwArgs{
		"acodec": "aac",
		"ac":     2,
		"b:a":    "192k",
	}
	spec := transcodeSpec{
		Codec:              params.Codec,
		Height:             params.Height,
		QP:                 params.QP,
		AudioMode:          params.AudioMode,
		SubtitleFile:       params.SubtitleFile,
		SubtitleIndex:      params.SubtitleIndex,
		SubtitleOffsetMs:   params.SubtitleOffsetMs,
		Watermark:          params.Watermark,
		WatermarkAnimMs:    params.WatermarkAnimMs,
		MetadataTags:       metadataArr,
		StripInputChapters: true,
		StripInputMetadata: true,
	}
	if err := buildTranscodeArgs(spec, inputArgs, outputArgs); err != nil {
		return tmpFile, err
	}

	configureFFmpegHTTPRecovery(inputArgs, params.URL)
	errBuff := &boundedBuffer{max: 64 << 10}
	input := ffmpeg.Input(params.URL, inputArgs)
	var output *ffmpeg.Stream
	if params.Context != nil {
		output = ffmpeg.OutputContext(params.Context, []*ffmpeg.Stream{input}, tmpFile, outputArgs)
	} else {
		output = input.Output(tmpFile, outputArgs)
	}
	err := output.
		OverWriteOutput().
		WithErrorOutput(errBuff).
		WithOutput(os.Stdout).
		Run()
	if params.Context != nil && params.Context.Err() != nil {
		err = params.Context.Err()
	}

	// Capture the ffmpeg process stderr if it exits unsuccessfully
	var exitErr *exec.ExitError
	if errors.As(err, &exitErr) {
		err = fmt.Errorf("ffmpeg exited with error:\n%s", errBuff.String())
	}

	if diagnostic := redactedDiagnostic(errors.New(errBuff.String())); diagnostic != "" {
		fmt.Fprintln(os.Stderr, diagnostic)
	}

	return tmpFile, err
}

// previewClientDisconnectWriter turns a response write failure into
// cancellation of the FFmpeg context. Without this, FFmpeg can keep running
// after fasthttp has closed the response pipe and hold the encoder limiter.
type previewClientDisconnectWriter struct {
	writer       *bufio.Writer
	cancel       context.CancelFunc
	onOutput     func()
	disconnected atomic.Bool
}

func (w *previewClientDisconnectWriter) Write(p []byte) (int, error) {
	if len(p) > 0 && w.onOutput != nil {
		w.onOutput()
	}
	n, err := w.writer.Write(p)
	if err != nil {
		w.disconnected.Store(true)
		w.cancel()
	}
	return n, err
}

func (w *previewClientDisconnectWriter) Flush() error {
	err := w.writer.Flush()
	if err != nil {
		w.disconnected.Store(true)
		w.cancel()
	}
	return err
}

func (w *previewClientDisconnectWriter) clientDisconnected() bool {
	return w.disconnected.Load()
}

func previewWriterDisconnected(writer io.Writer) bool {
	disconnectAware, ok := writer.(interface{ clientDisconnected() bool })
	return ok && disconnectAware.clientDisconnected()
}

func isPreviewClientDisconnectError(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, io.ErrClosedPipe) {
		return true
	}
	message := strings.ToLower(err.Error())
	return strings.Contains(message, "broken pipe") ||
		strings.Contains(message, "connection reset by peer") ||
		strings.Contains(message, "use of closed network connection")
}

func isExpectedPreviewTermination(err error, writer io.Writer) bool {
	return errors.Is(err, context.Canceled) ||
		previewWriterDisconnected(writer) ||
		isPreviewClientDisconnectError(err)
}

// DoFfmpegPreviewContextWithSubtitleOffset streams a preview with the given
// audio mode and a signed subtitle offset.
func DoFfmpegPreviewContextWithSubtitleOffset(ctx context.Context, fileURL, from, to string, subtitleFile string, subtitleIndex int, codec Codec, writer io.Writer, audioMode AudioMode, subtitleOffsetMs int64) error {
	return doFfmpegPreviewContext(ctx, fileURL, from, to, subtitleFile, subtitleIndex, codec, writer, subtitleOffsetMs, audioMode)
}

func doFfmpegPreviewContext(ctx context.Context, fileURL, from, to string, subtitleFile string, subtitleIndex int, codec Codec, writer io.Writer, subtitleOffsetMs int64, audioMode AudioMode) error {
	if err := validateSubtitleOffsetMs(subtitleOffsetMs); err != nil {
		return err
	}
	if subtitleFile != "" {
		if err := validateSubtitleFileForBurn(subtitleFile); err != nil {
			if errors.Is(err, ErrNoUsableSubtitleCues) {
				subtitleFile = ""
			} else {
				return errors.New("subtitle file preflight failed")
			}
		}
	}
	inputArgs := ffmpeg.KwArgs{
		"ss":          from,
		"to":          to,
		"hwaccel":     "auto",
		"hide_banner": "",
		"loglevel":    "error",
	}
	outputArgs := ffmpeg.KwArgs{
		"acodec": "aac",
		"ac":     2,
		"b:a":    "192k",
	}
	// A preview has no container metadata and streams instead of writing a
	// seekable file; everything else must match the render path exactly so the
	// browser shows what the render will produce.
	spec := transcodeSpec{
		Codec:            codec,
		Height:           defaultPreviewHeight,
		AudioMode:        audioMode,
		SubtitleFile:     subtitleFile,
		SubtitleIndex:    subtitleIndex,
		SubtitleOffsetMs: subtitleOffsetMs,
		FragmentedOutput: true,
	}
	if err := buildTranscodeArgs(spec, inputArgs, outputArgs); err != nil {
		return err
	}

	configureFFmpegHTTPRecovery(inputArgs, fileURL)
	errBuff := &boundedBuffer{max: 64 << 10}
	input := ffmpeg.Input(fileURL, inputArgs)
	output := ffmpeg.OutputContext(ctx, []*ffmpeg.Stream{input}, "pipe:", outputArgs)
	err := output.
		WithOutput(writer, errBuff).
		Run()
	if ctx.Err() != nil {
		err = ctx.Err()
	}

	// Capture the ffmpeg process stderr if it exits unsuccessfully
	var exitErr *exec.ExitError
	if errors.As(err, &exitErr) {
		err = fmt.Errorf("ffmpeg exited with error:\n%s", errBuff.String())
	}

	if diagnostic := redactedDiagnostic(errors.New(errBuff.String())); diagnostic != "" && !isExpectedPreviewTermination(err, writer) {
		fmt.Fprintln(os.Stderr, diagnostic)
	}

	return err
}

// ExtractSubtitleFull extracts the entire subtitle track at subtitleIndex into a
// temp SRT file with absolute timestamps (relative to the start of the video).
// Use this when you need all subtitle entries for browsing/searching.
func ExtractSubtitleFull(url string, subtitleIndex int) (string, error) {
	return ExtractSubtitleFullContext(context.Background(), url, subtitleIndex)
}

func ExtractSubtitleFullContext(ctx context.Context, url string, subtitleIndex int) (string, error) {
	tmpHandle, err := os.CreateTemp("", "cutscene_subfull_*.srt")
	if err != nil {
		return "", err
	}
	tmpFile := tmpHandle.Name()
	if err := tmpHandle.Close(); err != nil {
		_ = os.Remove(tmpFile)
		return "", err
	}

	inputArgs := ffmpeg.KwArgs{
		"hide_banner":     "",
		"loglevel":        "error",
		"probesize":       "1M",
		"analyzeduration": "1M",
		"discard:v":       "all",
		"discard:a":       "all",
	}

	outputArgs := ffmpeg.KwArgs{
		"map": fmt.Sprintf("0:s:%d", subtitleIndex),
		"c:s": "srt",
	}

	configureFFmpegHTTPRecovery(inputArgs, url)
	errBuff := &boundedBuffer{max: 64 << 10}
	input := ffmpeg.Input(url, inputArgs)
	output := ffmpeg.OutputContext(ctx, []*ffmpeg.Stream{input}, tmpFile, outputArgs)
	err = output.
		OverWriteOutput().
		WithErrorOutput(errBuff).
		Run()
	if ctx.Err() != nil {
		err = ctx.Err()
	}

	var exitErr *exec.ExitError
	if errors.As(err, &exitErr) {
		_ = os.Remove(tmpFile)
		return "", fmt.Errorf("subtitle extraction failed:\n%s", errBuff.String())
	}
	if err != nil {
		_ = os.Remove(tmpFile)
		return "", err
	}
	if err := validateSubtitleFileForFullExtraction(tmpFile); err != nil {
		_ = os.Remove(tmpFile)
		return "", err
	}
	if diagnostic := redactedDiagnostic(errors.New(errBuff.String())); diagnostic != "" {
		fmt.Fprintln(os.Stderr, diagnostic)
	}

	return tmpFile, err
}

// ParseSRT parses a SubRip (.srt) file and returns the subtitle entries with
// millisecond timestamps. Multi-line text blocks are joined with newlines.
func ParseSRT(filename string) ([]SubtitleEntry, error) {
	f, err := os.Open(filename)
	if err != nil {
		return nil, subtitleSRTIOError("open", err)
	}
	defer f.Close()

	var entries []SubtitleEntry
	var start, end int64
	var textLines []string

	// state: 0 = awaiting sequence number, 1 = awaiting timestamp, 2 = collecting text, 3 = skipping zero-duration cue
	state := 0

	scanner := bufio.NewScanner(f)
	scanner.Buffer(make([]byte, 0, 64*1024), 1024*1024)
	for scanner.Scan() {
		line := strings.TrimRight(scanner.Text(), "\r")

		switch state {
		case 0: // awaiting sequence number
			if strings.TrimSpace(line) != "" {
				state = 1
			}
		case 1: // awaiting timestamp line
			parts := strings.SplitN(line, " --> ", 2)
			if len(parts) == 2 {
				var startErr, endErr error
				start, startErr = parseSRTTimestamp(strings.TrimSpace(parts[0]))
				end, endErr = parseSRTTimestamp(strings.TrimSpace(parts[1]))
				if startErr != nil || endErr != nil || end < start {
					return entries, errors.New("invalid SRT cue timestamp")
				}
				if end == start {
					textLines = textLines[:0]
					state = 3
					continue
				}
				textLines = textLines[:0]
				state = 2
			}
		case 2: // collecting text lines
			if strings.TrimSpace(line) == "" {
				if len(textLines) > 0 {
					entries = append(entries, SubtitleEntry{
						Start: start,
						End:   end,
						Text:  strings.Join(textLines, "\n"),
					})
				}
				state = 0
			} else if stripped := legacyFontTagPattern.ReplaceAllString(line, ""); strings.TrimSpace(stripped) != "" {
				// Legacy HTML-like <font ...> wrappers carry face/size styling
				// that cannot survive SRT round-trips; strip the wrappers but
				// keep the enclosed text and non-font markup (i/b/u). Lines
				// that contain only font wrappers are dropped without ending
				// the cue.
				textLines = append(textLines, stripped)
			}
		case 3: // skipping text lines of a zero-duration cue
			if strings.TrimSpace(line) == "" {
				state = 0
			}
		}
	}

	// flush any pending entry at EOF (files without trailing blank line)
	if state == 2 && len(textLines) > 0 {
		entries = append(entries, SubtitleEntry{
			Start: start,
			End:   end,
			Text:  strings.Join(textLines, "\n"),
		})
	}

	if err := scanner.Err(); err != nil {
		return entries, subtitleSRTIOError("read", err)
	}
	return entries, nil
}

func validateSubtitleFileForBurn(filename string) error {
	return validateSubtitleFile(filename, false)
}

// Full extraction feeds the durable subtitle index, so a parse failure must
// never be interpreted as a successfully extracted empty track.
func validateSubtitleFileForFullExtraction(filename string) error {
	return validateSubtitleFile(filename, true)
}

func validateSubtitleFile(filename string, strict bool) error {
	info, err := os.Stat(filename)
	if err != nil {
		return errors.New("subtitle file is unavailable")
	}
	if !info.Mode().IsRegular() || info.Size() == 0 {
		return ErrNoUsableSubtitleCues
	}
	entries, err := ParseSRT(filename)
	if err != nil {
		var ioErr *subtitleSRTWriteError
		if errors.As(err, &ioErr) {
			return errors.New("subtitle file is unavailable")
		}
		if strict {
			return fmt.Errorf("parse extracted subtitles: %w", err)
		}
		return ErrNoUsableSubtitleCues
	}
	for _, entry := range entries {
		if entry.End > entry.Start && strings.TrimSpace(entry.Text) != "" {
			return nil
		}
	}
	return ErrNoUsableSubtitleCues
}

// parseSRTTimestamp converts an SRT timestamp string "HH:MM:SS,mmm" to milliseconds.
func parseSRTTimestamp(s string) (int64, error) {
	// Strip anything after space (e.g. position tags: "00:01:23,456 X1:0 Y1:0")
	if i := strings.Index(s, " "); i >= 0 {
		s = s[:i]
	}
	comma := strings.SplitN(s, ",", 2)
	if len(comma) != 2 {
		return 0, fmt.Errorf("invalid SRT timestamp: %s", s)
	}
	hms := strings.SplitN(comma[0], ":", 3)
	if len(hms) != 3 {
		return 0, fmt.Errorf("invalid SRT timestamp: %s", s)
	}
	h, err1 := strconv.ParseInt(hms[0], 10, 64)
	m, err2 := strconv.ParseInt(hms[1], 10, 64)
	sec, err3 := strconv.ParseInt(hms[2], 10, 64)
	ms, err4 := strconv.ParseInt(comma[1], 10, 64)
	for _, e := range []error{err1, err2, err3, err4} {
		if e != nil {
			return 0, fmt.Errorf("invalid SRT timestamp %q: %w", s, e)
		}
	}
	return h*3600000 + m*60000 + sec*1000 + ms, nil
}

// ExtractSubtitle extracts the subtitle stream at subtitleIndex (0-based among
// subtitle streams) for the given time range and writes it to a temp SRT file.
// The timestamps in the output file are relative to from, so they align with
// the clip produced by DoFfmpeg for the same range.
func ExtractSubtitle(url, from, to string, subtitleIndex int, subtitleOffsets ...int64) (string, error) {
	return ExtractSubtitleContext(context.Background(), url, from, to, subtitleIndex, subtitleOffsets...)
}

func ExtractSubtitleContext(ctx context.Context, url, from, to string, subtitleIndex int, subtitleOffsets ...int64) (string, error) {
	offset, err := subtitleOffsetArgument(subtitleOffsets)
	if err != nil {
		return "", err
	}
	fromMs, err := ParseTimestampToMs(from)
	if err != nil {
		return "", fmt.Errorf("invalid subtitle extraction start: %w", err)
	}
	toMs, err := ParseTimestampToMs(to)
	if err != nil || toMs <= fromMs {
		return "", fmt.Errorf("invalid subtitle extraction range")
	}

	if offset == 0 {
		// Normalized zero-offset extraction. Raw extraction timestamps are
		// relative to from; rebasing by fromMs makes them source-relative so
		// the same ParseSRT/WriteClipSRT normalization path as offset
		// extraction applies (legacy font wrappers and other raw artifacts
		// cannot reach libass regardless of offset).
		rawFile, err := extractSubtitleContextRawFn(ctx, url, from, to, subtitleIndex)
		if err != nil {
			return "", err
		}
		return writeNormalizedExtractedSRT(rawFile, fromMs, toMs, fromMs, 0)
	}

	// A shifted subtitle in the requested clip comes from this source range.
	// Avoid passing negative seek times to FFmpeg; entries before source zero
	// cannot exist and are consequently absent from the result.
	extractFrom := saturatingAddInt64(fromMs, -offset)
	extractTo := saturatingAddInt64(toMs, -offset)
	if extractFrom < 0 {
		extractFrom = 0
	}
	if extractTo <= extractFrom {
		return WriteClipSRT(nil, fromMs, toMs, offset)
	}

	rawFile, err := extractSubtitleContextRawFn(ctx, url, formatRenderTimestamp(extractFrom), formatRenderTimestamp(extractTo), subtitleIndex)
	if err != nil {
		return "", err
	}
	return writeNormalizedExtractedSRT(rawFile, fromMs, toMs, extractFrom, offset)
}

// writeNormalizedExtractedSRT reparses a raw FFmpeg SRT extraction whose cue
// timestamps are relative to rebaseMs, converts them back to source time, and
// writes the normalized clip file so all embedded subtitle paths share the
// same SRT normalization semantics.
func writeNormalizedExtractedSRT(rawFile string, fromMs, toMs, rebaseMs, offset int64) (string, error) {
	defer os.Remove(rawFile)
	entries, err := ParseSRT(rawFile)
	if err != nil {
		return "", fmt.Errorf("could not parse extracted subtitle: %w", err)
	}
	// Raw extraction timestamps are relative to rebaseMs. Convert them back
	// to source time, then apply the same clipping path used by external and
	// cached subtitles.
	for i := range entries {
		entries[i].Start = saturatingAddInt64(entries[i].Start, rebaseMs)
		entries[i].End = saturatingAddInt64(entries[i].End, rebaseMs)
	}
	return WriteClipSRT(entries, fromMs, toMs, offset)
}

func ExtractSubtitleTracksBatchContext(ctx context.Context, mediaURL string, embeddedIndices []int) (map[int][]SubtitleEntry, error) {
	result := make(map[int][]SubtitleEntry, len(embeddedIndices))
	if len(embeddedIndices) == 0 {
		return result, nil
	}
	outputDir, err := os.MkdirTemp("", "cutscene_subtitle_batch_")
	if err != nil {
		return nil, err
	}
	defer os.RemoveAll(outputDir)
	args := []string{"-hide_banner", "-loglevel", "error"}
	inputArgs := ffmpeg.KwArgs{}
	configureFFmpegHTTPRecovery(inputArgs, mediaURL)
	for _, key := range []string{"reconnect", "reconnect_streamed", "reconnect_on_network_error", "reconnect_on_http_error", "reconnect_delay_max", "rw_timeout"} {
		if value, ok := inputArgs[key]; ok {
			args = append(args, "-"+key, fmt.Sprint(value))
		}
	}
	args = append(args, "-probesize", "1M", "-analyzeduration", "1M", "-discard:v", "all", "-discard:a", "all")
	args = append(args, "-i", mediaURL)
	paths := make(map[int]string, len(embeddedIndices))
	for index, embeddedIndex := range embeddedIndices {
		path := filepath.Join(outputDir, fmt.Sprintf("track_%03d.srt", index))
		paths[embeddedIndex] = path
		args = append(args, "-map", fmt.Sprintf("0:s:%d", embeddedIndex), "-c:s", "srt", path)
	}
	errOutput := &boundedBuffer{max: 64 << 10}
	command := subtitleBatchFFmpegCommand(ctx, args...)
	command.Stderr = errOutput
	command.Stdout = io.Discard
	err = command.Run()
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	if err != nil {
		return nil, fmt.Errorf("batch subtitle extraction failed: %s", errOutput.String())
	}
	const maxBatchSubtitleBytes int64 = 16 << 20
	const maxBatchSubtitleCues = 100000
	for embeddedIndex, path := range paths {
		info, statErr := os.Stat(path)
		if statErr != nil || !info.Mode().IsRegular() || info.Size() > maxBatchSubtitleBytes {
			return nil, errors.New("batch subtitle output is invalid")
		}
		if info.Size() == 0 {
			result[embeddedIndex] = nil
			continue
		}
		entries, parseErr := ParseSRT(path)
		if parseErr != nil || len(entries) > maxBatchSubtitleCues {
			return nil, errors.New("batch subtitle output is invalid")
		}
		result[embeddedIndex] = entries
	}
	return result, nil
}

var subtitleBatchFFmpegCommand = func(ctx context.Context, args ...string) *exec.Cmd {
	return exec.CommandContext(ctx, "ffmpeg", args...)
}

var extractSubtitleFullContextFn = ExtractSubtitleFullContext
var extractSubtitleContextFn = ExtractSubtitleContext
var extractSubtitleContextRawFn = extractSubtitleContextRaw
var doFfmpegFn = DoFfmpeg

func subtitleOffsetArgument(offsets []int64) (int64, error) {
	if len(offsets) > 1 {
		return 0, errors.New("multiple subtitle offsets specified")
	}
	if len(offsets) == 0 {
		return 0, nil
	}
	if err := validateSubtitleOffsetMs(offsets[0]); err != nil {
		return 0, err
	}
	return offsets[0], nil
}

const (
	// subtitleSeekLookbackMs seeks slightly before the clip start so cues that
	// begin before `from` and overlap into the clip are still captured without
	// scanning from the start of the media file.
	subtitleSeekLookbackMs int64 = 15 * 1000
	// subtitleSeekTailMs adds a brief margin past `to` before stopping the
	// demuxer so boundary cues are not truncated before WriteClipSRT clips them.
	subtitleSeekTailMs int64 = 2 * 1000
)

func extractSubtitleContextRaw(ctx context.Context, url, from, to string, subtitleIndex int) (string, error) {
	fromMs, err := ParseTimestampToMs(from)
	if err != nil {
		return "", fmt.Errorf("invalid subtitle extraction start: %w", err)
	}
	toMs, err := ParseTimestampToMs(to)
	if err != nil || toMs <= fromMs {
		return "", fmt.Errorf("invalid subtitle extraction range")
	}

	seekFromMs := fromMs - subtitleSeekLookbackMs
	if seekFromMs < 0 {
		seekFromMs = 0
	}
	stopAtMs := saturatingAddInt64(toMs, subtitleSeekTailMs)

	rawFile, err := os.CreateTemp("", "cutscene_sub_raw_*.srt")
	if err != nil {
		return "", err
	}
	tmpFile := rawFile.Name()
	_ = rawFile.Close()
	defer os.Remove(tmpFile)

	// Fast input-side seek with -copyts preserves exact source-relative cue
	// timestamps across FFmpeg versions while skipping the preceding media
	// instead of demuxing from 00:00:00. Discarding video and audio avoids
	// unnecessary decoding and probing overhead.
	inputArgs := ffmpeg.KwArgs{
		"hide_banner":     "",
		"loglevel":        "error",
		"copyts":          "",
		"probesize":       "1M",
		"analyzeduration": "1M",
		"discard:v":       "all",
		"discard:a":       "all",
	}
	if seekFromMs > 0 {
		inputArgs["ss"] = formatRenderTimestamp(seekFromMs)
	}

	outputArgs := ffmpeg.KwArgs{
		"to":  formatRenderTimestamp(stopAtMs),
		"map": fmt.Sprintf("0:s:%d", subtitleIndex),
		"c:s": "srt",
	}

	configureFFmpegHTTPRecovery(inputArgs, url)
	errBuff := &boundedBuffer{max: 64 << 10}
	input := ffmpeg.Input(url, inputArgs)
	output := ffmpeg.OutputContext(ctx, []*ffmpeg.Stream{input}, tmpFile, outputArgs)
	err = output.
		OverWriteOutput().
		WithErrorOutput(errBuff).
		Run()
	if ctx.Err() != nil {
		err = ctx.Err()
	}

	var exitErr *exec.ExitError
	if errors.As(err, &exitErr) {
		return "", fmt.Errorf("subtitle extraction failed:\n%s", errBuff.String())
	}
	if err != nil {
		return "", err
	}
	if diagnostic := redactedDiagnostic(errors.New(errBuff.String())); diagnostic != "" {
		fmt.Fprintln(os.Stderr, diagnostic)
	}

	entries, err := ParseSRT(tmpFile)
	if err != nil {
		return "", fmt.Errorf("could not parse extracted subtitle: %w", err)
	}
	return WriteClipSRT(entries, fromMs, toMs, 0)
}

func ParseTimestampToMs(ts string) (int64, error) {
	if !strings.Contains(ts, ":") {
		s, err := strconv.ParseFloat(ts, 64)
		if err != nil || math.IsNaN(s) || math.IsInf(s, 0) || s < 0 || s > float64(math.MaxInt64)/1000 {
			return 0, fmt.Errorf("invalid timestamp format: %s", ts)
		}
		return int64(s * 1000), nil
	}
	parts := strings.Split(ts, ":")
	if len(parts) != 3 {
		return 0, fmt.Errorf("invalid timestamp format: %s", ts)
	}
	h, err := strconv.ParseInt(parts[0], 10, 64)
	if err != nil {
		return 0, fmt.Errorf("invalid hours in timestamp: %w", err)
	}
	if h < 0 {
		return 0, fmt.Errorf("invalid hours in timestamp: %s", ts)
	}
	// Bound the hours before scaling: h*3600000 otherwise wraps around and
	// yields a negative duration for an out-of-range input, which callers
	// cannot distinguish from a valid result. The plain-numeric form above is
	// bounded for the same reason.
	if h > math.MaxInt64/3600000 {
		return 0, fmt.Errorf("invalid hours in timestamp: %s", ts)
	}
	m, err := strconv.ParseInt(parts[1], 10, 64)
	if err != nil {
		return 0, fmt.Errorf("invalid minutes in timestamp: %w", err)
	}
	if m < 0 || m >= 60 {
		return 0, fmt.Errorf("invalid minutes in timestamp: %s", ts)
	}
	secParts := strings.Split(parts[2], ",")
	if len(secParts) == 1 {
		secParts = strings.Split(parts[2], ".")
	}
	s, err := strconv.ParseInt(secParts[0], 10, 64)
	if err != nil {
		return 0, fmt.Errorf("invalid seconds in timestamp: %w", err)
	}
	if s < 0 || s >= 60 {
		return 0, fmt.Errorf("invalid seconds in timestamp: %s", ts)
	}
	ms := int64(0)
	if len(secParts) > 1 {
		msStr := secParts[1]
		if len(secParts) != 2 || msStr == "" || len(msStr) > 3 {
			return 0, fmt.Errorf("invalid milliseconds in timestamp: %s", ts)
		}
		for len(msStr) < 3 {
			msStr += "0"
		}
		ms, err = strconv.ParseInt(msStr, 10, 64)
		if err != nil {
			return 0, fmt.Errorf("invalid milliseconds in timestamp: %w", err)
		}
	}
	return h*3600000 + m*60000 + s*1000 + ms, nil
}

func formatSRTTimestamp(ms int64) string {
	h := ms / 3600000
	ms %= 3600000
	m := ms / 60000
	ms %= 60000
	s := ms / 1000
	ms %= 1000
	return fmt.Sprintf("%02d:%02d:%02d,%03d", h, m, s, ms)
}

func WriteClipSRT(entries []SubtitleEntry, fromMs, toMs int64, subtitleOffsets ...int64) (string, error) {
	offset, err := subtitleOffsetArgument(subtitleOffsets)
	if err != nil {
		return "", err
	}
	if fromMs < 0 || toMs <= fromMs {
		return "", errors.New("invalid subtitle clip range")
	}
	type clippedCue struct {
		start int64
		end   int64
		text  string
	}
	cues := make([]clippedCue, 0, len(entries))
	for _, entry := range entries {
		startMs := saturatingAddInt64(entry.Start, offset)
		endMs := saturatingAddInt64(entry.End, offset)
		if endMs <= fromMs || startMs >= toMs || endMs <= startMs || strings.TrimSpace(entry.Text) == "" {
			continue
		}
		start := startMs - fromMs
		if start < 0 {
			start = 0
		}
		end := endMs - fromMs
		if end > toMs-fromMs {
			end = toMs - fromMs
		}
		if end <= start {
			continue
		}
		cues = append(cues, clippedCue{start: start, end: end, text: entry.Text})
	}
	if len(cues) == 0 {
		return "", ErrNoUsableSubtitleCues
	}
	tmpFile, err := os.CreateTemp("", "cutscene_clip_*.srt")
	if err != nil {
		return "", err
	}
	tmpFilePath := tmpFile.Name()
	cleanup := true
	defer func() {
		if cleanup {
			_ = tmpFile.Close()
			_ = os.Remove(tmpFilePath)
		}
	}()
	for seq, cue := range cues {
		if _, err := fmt.Fprintf(tmpFile, "%d\n%s --> %s\n%s\n\n", seq+1, formatSRTTimestamp(cue.start), formatSRTTimestamp(cue.end), cue.text); err != nil {
			return "", subtitleSRTIOError("write", err)
		}
	}
	if err := tmpFile.Sync(); err != nil {
		return "", subtitleSRTIOError("sync", err)
	}
	if err := tmpFile.Close(); err != nil {
		return "", subtitleSRTIOError("close", err)
	}
	cleanup = false
	if err := validateSubtitleFileForBurn(tmpFilePath); err != nil {
		_ = os.Remove(tmpFilePath)
		return "", err
	}
	return tmpFilePath, nil
}
