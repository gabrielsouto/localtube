package media

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

// Live broadcasts: what the phone records is encoded again into HLS (short H.264 pieces that
// every browser plays), and afterwards put together into a normal video for the library.

const (
	liveFPS = 30
	// LivePlaylist is the HLS playlist inside a broadcast's folder.
	LivePlaylist = "index.m3u8"
)

// LiveEncoder is the encoder to try first in a broadcast.
func (t *Transcoder) LiveEncoder() string {
	if t.detectGPU().encode {
		return "h264_qsv"
	}
	return "libx264"
}

// LiveCommand is the FFmpeg that reads a recording from its standard input, as it arrives, and
// writes HLS into dir. Running it again on the same dir continues the playlist (after the phone
// reconnects or changes camera). Pieces last 1 s, so viewers are only a few seconds behind.
func (t *Transcoder) LiveCommand(ctx context.Context, dir, encoder string) *exec.Cmd {
	short, format := min(t.MaxShortSide, 1080), "yuv420p"
	gop := strconv.Itoa(liveFPS)
	video := []string{"-c:v", "libx264", "-preset", "veryfast", "-tune", "zerolatency", "-crf", "23",
		"-maxrate", "5M", "-bufsize", "5M", "-profile:v", "high", "-sc_threshold", "0", "-keyint_min", gop}
	if encoder == "h264_qsv" {
		format = "nv12"
		video = []string{"-c:v", "h264_qsv", "-preset", "medium", "-b:v", "4M", "-maxrate", "6M", "-bufsize", "6M",
			"-look_ahead", "0", "-bf", "0", "-async_depth", "1", "-idr_interval", "0", "-profile:v", "high"}
	} else {
		short = min(short, 720) // without a GPU, 720p leaves the computer responsive
	}
	filter := fmt.Sprintf("fps=%d,scale='if(gt(iw,ih),-2,trunc(min(%d,iw)/2)*2)':'if(gt(iw,ih),trunc(min(%d,ih)/2)*2,-2)',format=%s",
		liveFPS, short, short, format)
	args := concat(
		[]string{"-hide_banner", "-nostats", "-loglevel", "warning", "-y",
			"-analyzeduration", "1000000", "-probesize", "1000000", "-i", "pipe:0"},
		[]string{"-map", "0:v:0", "-map", "0:a:0?", "-dn", "-sn", "-vf", filter},
		video, []string{"-g", gop},
		[]string{"-c:a", "aac", "-b:a", "128k", "-ac", "2", "-ar", "48000", "-af", "aresample=async=1:first_pts=0"},
		[]string{"-f", "hls", "-hls_time", "1", "-hls_list_size", "60", "-hls_delete_threshold", "15",
			"-hls_flags", "delete_segments+append_list+omit_endlist+independent_segments",
			"-hls_segment_type", "mpegts", "-hls_segment_filename", "s%06d.ts", LivePlaylist},
	)
	cmd := exec.CommandContext(ctx, t.FFmpeg, args...)
	cmd.Dir = dir
	hideWindow(cmd)
	return cmd
}

// JoinRecordings turns the recordings of a broadcast (one for each time the phone started
// recording) into a single video file, output plus the extension it returns. A single recording
// keeps its quality (it is only repackaged); several are encoded together, because each may have
// its own size (another camera, or the phone turned).
func (t *Transcoder) JoinRecordings(ctx context.Context, recordings []string, output string, started time.Time, logFile string) (string, error) {
	date := []string{"-metadata", "creation_time=" + started.UTC().Format("2006-01-02T15:04:05Z")}
	base := []string{t.FFmpeg, "-hide_banner", "-nostdin", "-y"}

	// Recordings made as they were sent have no duration; repackaging them adds it.
	var files []string
	var infos []*Info
	var errs []error
	defer func() {
		for _, f := range files {
			os.Remove(f)
		}
	}()
	for _, rec := range recordings {
		info, err := t.Probe(ctx, rec, time.UTC)
		if err != nil {
			errs = append(errs, err)
			continue
		}
		ext := ".mkv"
		if info.Codec == "h264" || info.Codec == "hevc" {
			ext = ".mp4"
		}
		out := rec + ".joined" + ext
		args := concat(base, []string{"-i", rec, "-map", "0:v:0", "-map", "0:a:0?", "-c", "copy"}, date, []string{out})
		if err := t.Execute(ctx, Plan{Args: args}, 0, logFile, nil); err != nil {
			os.Remove(out)
			errs = append(errs, err)
			continue
		}
		files = append(files, out)
		if info, err = t.Probe(ctx, out, time.UTC); err != nil {
			return "", err
		}
		infos = append(infos, info)
	}
	switch len(files) {
	case 0:
		return "", errors.Join(append(errs, errors.New("nothing was recorded"))...)
	case 1:
		ext := filepath.Ext(files[0])
		return ext, os.Rename(files[0], output+ext)
	}

	err := t.Execute(ctx, Plan{Args: t.joinArgs(base, files, infos, date, output+".mp4", t.LiveEncoder())}, 0, logFile, nil)
	if err != nil && ctx.Err() == nil {
		err = t.Execute(ctx, Plan{Args: t.joinArgs(base, files, infos, date, output+".mp4", "libx264")}, 0, logFile, nil)
	}
	if err != nil {
		os.Remove(output + ".mp4")
		return "", err
	}
	return ".mp4", nil
}

// joinArgs plays the files one after the other, all fitted into the size of the first.
func (t *Transcoder) joinArgs(base, files []string, infos []*Info, date []string, output, encoder string) []string {
	w, h := TargetSize(infos[0].Width, infos[0].Height, t.MaxShortSide)
	hasAudio := false
	for _, in := range infos {
		hasAudio = hasAudio || in.HasAudio
	}
	format, video := "yuv420p", []string{"-c:v", "libx264", "-preset", or(t.X264Preset, "veryfast"), "-crf", strconv.Itoa(t.CRF)}
	if encoder == "h264_qsv" {
		q := t.QSVQuality
		if q <= 0 {
			q = t.CRF + 3
		}
		format, video = "nv12", []string{"-c:v", "h264_qsv", "-preset", "medium", "-global_quality", strconv.Itoa(q), "-look_ahead", "0"}
	}
	args := concat(base)
	var filter, joined strings.Builder
	for _, f := range files {
		args = append(args, "-i", f)
	}
	for i, in := range infos {
		fmt.Fprintf(&filter, "[%d:v:0]fps=%d,scale=%d:%d:force_original_aspect_ratio=decrease,pad=%d:%d:(ow-iw)/2:(oh-ih)/2,setsar=1,format=%s[v%d];",
			i, liveFPS, w, h, w, h, format, i)
		fmt.Fprintf(&joined, "[v%d]", i)
		if !hasAudio {
			continue
		}
		if in.HasAudio {
			fmt.Fprintf(&filter, "[%d:a:0]aresample=48000:async=1:first_pts=0,aformat=sample_fmts=fltp:channel_layouts=stereo[a%d];", i, i)
		} else {
			fmt.Fprintf(&filter, "anullsrc=r=48000:cl=stereo,atrim=duration=%.3f,aformat=sample_fmts=fltp[a%d];", max(in.Duration, 0.1), i)
		}
		fmt.Fprintf(&joined, "[a%d]", i)
	}
	outs := []string{"-map", "[v]"}
	if hasAudio {
		fmt.Fprintf(&filter, "%sconcat=n=%d:v=1:a=1[v][a]", joined.String(), len(files))
		outs = append(outs, "-map", "[a]", "-c:a", "aac", "-b:a", or(t.AudioBitrate, "160k"))
	} else {
		fmt.Fprintf(&filter, "%sconcat=n=%d:v=1:a=0[v]", joined.String(), len(files))
	}
	return concat(args, []string{"-filter_complex", filter.String()}, outs, video,
		[]string{"-profile:v", "high", "-movflags", "+faststart"}, date, []string{output})
}
