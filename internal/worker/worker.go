// Package worker is the conversion queue: one video at a time, inside the server.
package worker

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"sync"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/gabrielsouto/localtube/internal/media"
	"github.com/gabrielsouto/localtube/internal/store"
)

// Worker converts queued videos to H.264 (the browser copy) and makes thumbnails.
type Worker struct {
	Store      *store.Store
	Storage    *media.Storage
	Transcoder *media.Transcoder
	LogDir     string
	Log        *slog.Logger

	wake chan struct{}

	mu        sync.Mutex
	currentID int64
	cancelJob context.CancelFunc
	jobDone   chan struct{}
}

// New creates the worker.
func New(st *store.Store, storage *media.Storage, t *media.Transcoder, logDir string, log *slog.Logger) *Worker {
	return &Worker{Store: st, Storage: storage, Transcoder: t, LogDir: logDir, Log: log, wake: make(chan struct{}, 1)}
}

// Wake signals a new item in the queue.
func (w *Worker) Wake() {
	select {
	case w.wake <- struct{}{}:
	default:
	}
}

// Busy tells whether a conversion is running now.
func (w *Worker) Busy() bool {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.currentID != 0
}

// Cancel stops the item's conversion, if it is the one converting, and waits for FFmpeg to exit.
func (w *Worker) Cancel(id int64) {
	w.mu.Lock()
	if w.currentID != id || w.cancelJob == nil {
		w.mu.Unlock()
		return
	}
	cancel, done := w.cancelJob, w.jobDone
	w.mu.Unlock()
	cancel()
	select {
	case <-done:
	case <-time.After(15 * time.Second):
	}
}

// Run processes the queue until ctx ends. It also polls every few seconds to pick up
// videos queued by another process (the "import" command).
func (w *Worker) Run(ctx context.Context) {
	if err := w.Store.ResetProcessing(); err != nil {
		w.Log.Error("worker: could not reset the queue", "err", err)
	}
	w.Log.Info("worker started")
	ticker := time.NewTicker(5 * time.Second)
	defer ticker.Stop()
	for {
		for ctx.Err() == nil {
			it, err := w.Store.NextQueued()
			if err != nil {
				w.Log.Error("worker: could not read the queue", "err", err)
				break
			}
			if it == nil {
				break
			}
			w.process(ctx, it)
		}
		select {
		case <-ctx.Done():
			w.Log.Info("worker stopped")
			return
		case <-w.wake:
		case <-ticker.C:
		}
	}
}

func (w *Worker) process(parent context.Context, it *store.Item) {
	ctx, cancel := context.WithCancel(parent)
	done := make(chan struct{})
	w.mu.Lock()
	w.currentID, w.cancelJob, w.jobDone = it.ID, cancel, done
	w.mu.Unlock()
	defer func() {
		cancel()
		close(done)
		w.mu.Lock()
		w.currentID, w.cancelJob, w.jobDone = 0, nil, nil
		w.mu.Unlock()
	}()

	started := time.Now()
	err := w.convert(ctx, it)
	switch {
	case err == nil:
		w.Log.Info("ready", "slug", it.Slug, "seconds", fmt.Sprintf("%.1f", time.Since(started).Seconds()))
	case parent.Err() != nil:
		// shutting down: back to the queue, it continues next time
		_ = w.Store.Update(it.ID, store.Fields{"status": store.StatusQueued, "progress": 0})
	case ctx.Err() != nil:
		w.Log.Info("conversion canceled", "slug", it.Slug)
	default:
		w.Log.Error("conversion failed", "slug", it.Slug, "err", err)
		_ = w.Store.Update(it.ID, store.Fields{"status": store.StatusFailed, "error": capitalize(err.Error())})
	}
}

func (w *Worker) convert(ctx context.Context, it *store.Item) error {
	if err := w.Storage.EnsureDirs(); err != nil {
		return err
	}
	if err := w.Store.Update(it.ID, store.Fields{"status": store.StatusProcessing, "progress": 0, "error": ""}); err != nil {
		return err
	}
	original, err := w.Storage.Path(it.OriginalFile)
	if err != nil {
		return err
	}
	webRel := media.Web + "/" + it.Slug + ".mp4"
	thumbRel := media.Thumbs + "/" + it.Slug + ".jpg"
	web := w.Storage.MustPath(webRel)
	partial := web + ".part"
	if err := os.MkdirAll(w.LogDir, 0o755); err != nil {
		return err
	}
	ffLog := filepath.Join(w.LogDir, "ffmpeg-"+it.Slug+".log")
	defer os.Remove(partial)

	if err := w.Transcoder.CheckBinaries(); err != nil {
		return err
	}
	info, err := w.Transcoder.Probe(ctx, original, w.Store.Location())
	if err != nil {
		return err
	}
	hdr := "SDR"
	if info.IsHDR {
		hdr = "HDR " + info.Transfer
		if info.DolbyVision {
			hdr += " Dolby Vision"
		}
	}
	w.Log.Info("converting", "slug", it.Slug, "codec", info.Codec, "size", fmt.Sprintf("%dx%d", info.Width, info.Height),
		"fps", info.FPS, "color", hdr, "duration", fmt.Sprintf("%.1fs", info.Duration))

	fields := store.Fields{
		"original_codec": info.Codec,
		"is_hdr":         info.IsHDR,
		"width":          info.Width,
		"height":         info.Height,
		"fps":            info.FPS,
		"duration":       info.Duration,
	}
	if info.CapturedAt != nil {
		fields["captured_at"] = *info.CapturedAt
	}
	if err := w.Store.Update(it.ID, fields); err != nil {
		return err
	}

	plan := w.Transcoder.PlanFor(info, original, partial, "")
	w.Log.Info("plan", "slug", it.Slug, "mode", plan.Mode, "encoder", plan.Encoder, "output", fmt.Sprintf("%dx%d", plan.Width, plan.Height))
	onProgress := func(pct float64) {
		_ = w.Store.Update(it.ID, store.Fields{"progress": pct})
	}
	err = w.Transcoder.Execute(ctx, plan, info.Duration, ffLog, onProgress)
	if err != nil && plan.Encoder == "h264_qsv" && ctx.Err() == nil {
		// Quick Sync failed with this video: try again on the CPU
		w.Log.Warn("Quick Sync failed, retrying with libx264", "slug", it.Slug)
		plan = w.Transcoder.PlanFor(info, original, partial, "libx264")
		err = w.Transcoder.Execute(ctx, plan, info.Duration, ffLog, onProgress)
	}
	if err != nil {
		return err
	}

	if err := w.Storage.Remove(webRel); err != nil {
		return err
	}
	if err := os.Rename(partial, web); err != nil {
		return errors.New("could not move the converted copy")
	}
	if err := w.Transcoder.Thumbnail(ctx, web, w.Storage.MustPath(thumbRel), info.Duration); err != nil {
		return err
	}
	os.Remove(ffLog)
	return w.Store.Update(it.ID, store.Fields{
		"status":     store.StatusReady,
		"progress":   100,
		"web_file":   webRel,
		"web_size":   w.Storage.Size(webRel),
		"thumb_file": thumbRel,
		"encoder":    plan.Encoder,
	})
}

func capitalize(s string) string {
	r, n := utf8.DecodeRuneInString(s)
	if n == 0 {
		return s
	}
	return string(unicode.ToUpper(r)) + s[n:]
}
