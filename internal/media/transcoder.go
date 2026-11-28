package media

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"sync"
	"time"
)

// Transcoder does everything that involves FFmpeg: reading the video's properties, deciding
// how to convert it, converting with progress and making the thumbnail.
//
// The browser copy is always MP4 H.264 8-bit + AAC with "faststart", which plays in Safari,
// Chrome, Firefox, TVs etc. HDR video (iPhone HLG/Dolby Vision, or PQ) is converted to SDR
// BT.709 with tone mapping, so colors don't look washed out.
type Transcoder struct {
	FFmpeg       string
	FFprobe      string
	Encoder      string // auto (Quick Sync when available) | qsv | libx264
	MaxShortSide int
	MaxFPS       int
	CRF          int
	QSVQuality   int          // Quick Sync global_quality (0 = CRF + 3)
	X264Preset   string       // libx264 preset (default veryfast)
	AudioBitrate string       // AAC bitrate (default 160k)
	CacheDir     string       // where the color LUTs for HDR conversion on the GPU are kept
	Logf         func(string) // messages about the GPU (optional)

	gpuOnce sync.Once
	gpu     *gpuCaps
	lutMu   sync.Mutex
}

// Info is what matters from ffprobe.
type Info struct {
	Duration    float64
	Width       int // already considering rotation
	Height      int
	Rotation    int
	Codec       string
	PixFmt      string
	Transfer    string
	Primaries   string
	Matrix      string
	Range       string
	IsHDR       bool
	DolbyVision bool
	FPS         float64
	HasAudio    bool
	AudioCodec  string
	CapturedAt  *time.Time
}

// Plan is how a video will be converted.
type Plan struct {
	Mode    string // copy | transcode
	Encoder string
	Width   int
	Height  int
	Args    []string
	Dir     string // FFmpeg working directory (where the color LUT is)
}

// CheckBinaries checks that FFmpeg and FFprobe can be run.
func (t *Transcoder) CheckBinaries() error {
	for name, bin := range map[string]string{"FFmpeg": t.FFmpeg, "FFprobe": t.FFprobe} {
		if _, err := exec.LookPath(bin); err != nil {
			return fmt.Errorf("%s not found (%s). Install FFmpeg or set LOCALTUBE_FFMPEG/LOCALTUBE_FFPROBE", name, bin)
		}
	}
	return nil
}

type probeStream struct {
	CodecType     string            `json:"codec_type"`
	CodecName     string            `json:"codec_name"`
	Width         int               `json:"width"`
	Height        int               `json:"height"`
	PixFmt        string            `json:"pix_fmt"`
	ColorTransfer string            `json:"color_transfer"`
	ColorPrim     string            `json:"color_primaries"`
	ColorSpace    string            `json:"color_space"`
	ColorRange    string            `json:"color_range"`
	AvgFrameRate  string            `json:"avg_frame_rate"`
	RFrameRate    string            `json:"r_frame_rate"`
	Duration      string            `json:"duration"`
	Tags          map[string]string `json:"tags"`
	Disposition   map[string]int    `json:"disposition"`
	SideData      []map[string]any  `json:"side_data_list"`
}

type probeOutput struct {
	Streams []probeStream `json:"streams"`
	Format  struct {
		Duration string            `json:"duration"`
		Tags     map[string]string `json:"tags"`
	} `json:"format"`
}

// Probe reads duration, resolution, rotation, colors (HDR), audio and recording date.
func (t *Transcoder) Probe(ctx context.Context, file string, loc *time.Location) (*Info, error) {
	out, errOut, err := t.run(ctx, t.FFprobe, "-v", "error", "-print_format", "json", "-show_format", "-show_streams", file)
	var data probeOutput
	if err != nil || json.Unmarshal(out, &data) != nil {
		msg := strings.TrimSpace(string(errOut))
		if msg == "" && err != nil {
			msg = err.Error()
		}
		return nil, fmt.Errorf("could not read the video file: %s", msg)
	}

	var video, audio *probeStream
	for i := range data.Streams {
		st := &data.Streams[i]
		switch {
		case st.CodecType == "video" && st.Disposition["attached_pic"] == 0 && video == nil:
			video = st
		case st.CodecType == "audio" && audio == nil:
			audio = st
		}
	}
	if video == nil {
		return nil, errors.New("the file has no video track")
	}

	info := &Info{
		Codec:     video.CodecName,
		PixFmt:    video.PixFmt,
		Transfer:  video.ColorTransfer,
		Primaries: video.ColorPrim,
		Matrix:    video.ColorSpace,
		Range:     video.ColorRange,
		HasAudio:  audio != nil,
	}
	if audio != nil {
		info.AudioCodec = audio.CodecName
	}
	for _, side := range video.SideData {
		if r, ok := side["rotation"]; ok {
			if f, ok := r.(float64); ok {
				info.Rotation = int(f)
			}
		}
		if typ, _ := side["side_data_type"].(string); strings.Contains(strings.ToLower(typ), "dovi") {
			info.DolbyVision = true
		}
	}
	if info.Rotation == 0 {
		if r, err := strconv.Atoi(video.Tags["rotate"]); err == nil {
			info.Rotation = -r
		}
	}
	info.Width, info.Height = video.Width, video.Height
	if abs(info.Rotation)%180 == 90 {
		info.Width, info.Height = info.Height, info.Width
	}
	info.IsHDR = info.Transfer == "arib-std-b67" || info.Transfer == "smpte2084"

	if d, err := strconv.ParseFloat(data.Format.Duration, 64); err == nil && d > 0 {
		info.Duration = d
	} else if d, err := strconv.ParseFloat(video.Duration, 64); err == nil && d > 0 {
		info.Duration = d
	}
	info.FPS = parseRate(video.AvgFrameRate)
	if info.FPS == 0 {
		info.FPS = parseRate(video.RFrameRate)
	}
	info.CapturedAt = captureDate(loc, data.Format.Tags, video.Tags)
	return info, nil
}

// PlanFor decides between remuxing (already compatible) and converting, and builds FFmpeg's arguments.
// An empty encoder uses the configured one (Intel GPU when available); "libx264" forces the CPU.
func (t *Transcoder) PlanFor(info *Info, input, output, encoder string) Plan {
	w, h := TargetSize(info.Width, info.Height, t.MaxShortSide)
	base := []string{t.FFmpeg, "-hide_banner", "-nostdin", "-y"}
	tail := []string{"-movflags", "+faststart", "-progress", "pipe:1", "-nostats", "-f", "mp4", output}
	maps := []string{"-map", "0:v:0", "-map", "0:a:0?", "-map_metadata", "0", "-dn", "-sn"}

	short := min(info.Width, info.Height)
	canCopy := info.Codec == "h264" &&
		(info.PixFmt == "yuv420p" || info.PixFmt == "yuvj420p") &&
		!info.IsHDR &&
		short <= t.MaxShortSide &&
		(info.FPS == 0 || info.FPS <= float64(t.MaxFPS)+1) &&
		(!info.HasAudio || info.AudioCodec == "aac" || info.AudioCodec == "mp3")

	if canCopy {
		args := concat(base, []string{"-i", input}, maps, []string{"-c", "copy"}, tail)
		return Plan{Mode: "copy", Encoder: "copy", Width: info.Width, Height: info.Height, Args: args}
	}

	if encoder != "libx264" {
		if p, ok := t.gpuPlan(info, input, output, w, h, base, maps, tail); ok {
			return p
		}
	}
	var filter string
	if info.IsHDR {
		filter = hdrToSDRFilter(info, w, h, "yuv420p")
	} else {
		filter = sdrFilter(info, w, h, "yuv420p")
	}
	args := concat(base,
		[]string{"-i", input},
		maps,
		[]string{"-vf", filter, "-fpsmax", strconv.Itoa(t.MaxFPS)},
		[]string{"-c:v", "libx264", "-preset", or(t.X264Preset, "veryfast"), "-crf", strconv.Itoa(t.CRF), "-profile:v", "high"},
		[]string{"-color_primaries", "bt709", "-color_trc", "bt709", "-colorspace", "bt709", "-color_range", "tv"},
		[]string{"-c:a", "aac", "-b:a", or(t.AudioBitrate, "160k"), "-ac", "2"},
		tail,
	)
	return Plan{Mode: "transcode", Encoder: "libx264", Width: w, Height: h, Args: args}
}

// Execute runs the plan, calling onProgress(0..99) while converting. FFmpeg's stderr goes
// to logFile; on failure its last lines are part of the error.
func (t *Transcoder) Execute(ctx context.Context, p Plan, duration float64, logFile string, onProgress func(float64)) error {
	logf, err := os.Create(logFile)
	if err != nil {
		return err
	}
	defer logf.Close()

	cmd := exec.CommandContext(ctx, p.Args[0], p.Args[1:]...)
	cmd.Dir = p.Dir
	cmd.Stderr = logf
	lowPriority(cmd)
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return err
	}
	if err := cmd.Start(); err != nil {
		return fmt.Errorf("could not start FFmpeg: %w", err)
	}
	afterStart(cmd)

	last := -1.0
	sc := bufio.NewScanner(stdout)
	for sc.Scan() {
		line := sc.Text()
		if duration <= 0 || !strings.HasPrefix(line, "out_time_us=") {
			continue
		}
		us, err := strconv.ParseInt(strings.TrimPrefix(line, "out_time_us="), 10, 64)
		if err != nil {
			continue
		}
		pct := math.Min(99, math.Round(float64(us)/1e6/duration*1000)/10)
		if pct-last >= 1 {
			last = pct
			onProgress(pct)
		}
	}
	io.Copy(io.Discard, stdout)

	if err := cmd.Wait(); err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		logf.Sync()
		return fmt.Errorf("FFmpeg failed (%v).\n%s", err, tailLines(logFile, 6))
	}
	return nil
}

// Thumbnail takes a JPEG thumbnail from the converted copy (correct colors even for HDR).
func (t *Transcoder) Thumbnail(ctx context.Context, video, output string, duration float64) error {
	at := 0.0
	if duration >= 1 {
		at = math.Min(math.Max(duration*0.2, 0), 10)
	}
	args := func(at float64) []string {
		return []string{"-hide_banner", "-nostdin", "-y", "-ss", fmt.Sprintf("%.2f", at), "-i", video,
			"-frames:v", "1", "-vf", "scale='if(gt(iw,ih),min(960,iw),-2)':'if(gt(iw,ih),-2,min(960,ih))'",
			"-q:v", "3", "-f", "image2", output}
	}
	_, errOut, err := t.run(ctx, t.FFmpeg, args(at)...)
	if (err != nil || !fileExists(output)) && at > 0 {
		_, errOut, err = t.run(ctx, t.FFmpeg, args(0)...)
	}
	if err != nil || !fileExists(output) {
		return fmt.Errorf("could not make the thumbnail: %s", strings.TrimSpace(string(errOut)))
	}
	return nil
}

// Picture turns an uploaded image (JPEG, PNG, WebP, HEIC...) into a JPEG of exactly w×h,
// filling the frame and cutting what is left over (channel avatars and banners).
func (t *Transcoder) Picture(ctx context.Context, input, output string, w, h int) error {
	_, errOut, err := t.run(ctx, t.FFmpeg, "-hide_banner", "-nostdin", "-y", "-i", input, "-frames:v", "1",
		"-vf", fmt.Sprintf("scale=%d:%d:force_original_aspect_ratio=increase,crop=%d:%d,setsar=1", w, h, w, h),
		"-q:v", "3", "-f", "image2", "-c:v", "mjpeg", output)
	if err != nil || !fileExists(output) {
		return fmt.Errorf("could not read the picture: %s", strings.TrimSpace(tailText(string(errOut), 300)))
	}
	return nil
}

func tailText(s string, n int) string {
	if len(s) > n {
		return s[len(s)-n:]
	}
	return s
}

// TargetSize is the final size: shorter side limited to maxShort, even dimensions.
func TargetSize(width, height, maxShort int) (int, int) {
	if width <= 0 || height <= 0 {
		return 0, 0
	}
	short := min(width, height)
	scale := 1.0
	if short > maxShort {
		scale = float64(maxShort) / float64(short)
	}
	even := func(v float64) int { return max(2, int(math.Round(v/2))*2) }
	return even(float64(width) * scale), even(float64(height) * scale)
}

func sdrFilter(info *Info, w, h int, format string) string {
	var parts []string
	if w > 0 && (w != info.Width || h != info.Height) {
		parts = append(parts, fmt.Sprintf("scale=%d:%d:flags=bicubic", w, h))
	}
	parts = append(parts, "format="+format)
	return strings.Join(parts, ",")
}

// hdrToSDRFilter converts HDR (HLG or PQ, BT.2020) to SDR BT.709. It first scales to the final
// size (faster), then converts to linear light, tone maps and goes back to BT.709.
//
// Mobius keeps mid tones (skin, sky) and only compresses highlights. In tests it looked much
// closer to the original than "hable" (which makes iPhone video dark and dull).
func hdrToSDRFilter(info *Info, w, h int, format string) string {
	tin := "arib-std-b67"
	if info.Transfer == "smpte2084" {
		tin = "smpte2084"
	}
	pin := or(info.Primaries, "bt2020")
	mtx := or(info.Matrix, "bt2020nc")
	rin := "tv"
	if info.Range == "pc" {
		rin = "pc"
	}
	size := ""
	if w > 0 {
		size = fmt.Sprintf("w=%d:h=%d:", w, h)
	}
	return fmt.Sprintf("zscale=%sfilter=bicubic:tin=%s:pin=%s:min=%s:rin=%s:t=linear:npl=100,", size, tin, pin, mtx, rin) +
		"format=gbrpf32le,zscale=p=bt709,tonemap=tonemap=mobius:param=0.5:desat=0," +
		"zscale=t=bt709:m=bt709:r=tv,format=" + format
}

// captureDate reads the recording date. iPhones store local time with offset: 2026-11-20T18:30:12-0300.
func captureDate(loc *time.Location, formatTags, streamTags map[string]string) *time.Time {
	layouts := []string{
		"2006-01-02T15:04:05-0700",
		time.RFC3339Nano,
		"2006-01-02T15:04:05.000000Z",
		"2006-01-02T15:04:05Z",
		"2006-01-02 15:04:05",
	}
	for _, v := range []string{formatTags["com.apple.quicktime.creationdate"], formatTags["creation_time"], streamTags["creation_time"]} {
		if v == "" {
			continue
		}
		for _, l := range layouts {
			t, err := time.Parse(l, v)
			if err != nil {
				continue
			}
			if t.Year() < 1995 { // "zero" dates from cameras without a clock
				break
			}
			t = t.In(loc)
			return &t
		}
	}
	return nil
}

func (t *Transcoder) run(ctx context.Context, bin string, args ...string) (stdout, stderr []byte, err error) {
	var out, errOut bytes.Buffer
	cmd := exec.CommandContext(ctx, bin, args...)
	cmd.Stdout, cmd.Stderr = &out, &errOut
	hideWindow(cmd)
	err = cmd.Run()
	return out.Bytes(), errOut.Bytes(), err
}

func parseRate(rate string) float64 {
	num, den, ok := strings.Cut(rate, "/")
	if !ok {
		return 0
	}
	n, err1 := strconv.ParseFloat(num, 64)
	d, err2 := strconv.ParseFloat(den, 64)
	if err1 != nil || err2 != nil || n <= 0 || d <= 0 {
		return 0
	}
	return math.Round(n/d*1000) / 1000
}

func tailLines(file string, n int) string {
	b, err := os.ReadFile(file)
	if err != nil {
		return ""
	}
	lines := strings.Split(strings.TrimSpace(strings.ReplaceAll(string(b), "\r\n", "\n")), "\n")
	if len(lines) > n {
		lines = lines[len(lines)-n:]
	}
	return strings.Join(lines, "\n")
}

func fileExists(p string) bool {
	st, err := os.Stat(p)
	return err == nil && st.Size() > 0
}

func concat(parts ...[]string) []string {
	var out []string
	for _, p := range parts {
		out = append(out, p...)
	}
	return out
}

func or(v, def string) string {
	if v == "" {
		return def
	}
	return v
}

func abs(v int) int {
	if v < 0 {
		return -v
	}
	return v
}
