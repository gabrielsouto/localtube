// LocalTube: a private YouTube for your home network.
//
//	localtube                          start the website (default http://localhost:8090)
//	localtube serve [options]          the same, with options (localtube serve -h)
//	localtube import [-move] <path>    import videos from a folder or files
//	localtube config                   print every setting with its default
//	localtube version
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"sort"
	"strings"
	"syscall"
	"time"
	_ "time/tzdata" // time zones inside the binary (Docker, Windows)

	"github.com/gabrielsouto/localtube/internal/config"
	"github.com/gabrielsouto/localtube/internal/media"
	"github.com/gabrielsouto/localtube/internal/server"
	"github.com/gabrielsouto/localtube/internal/store"
	"github.com/gabrielsouto/localtube/internal/worker"
	"github.com/gabrielsouto/localtube/web"
)

var version = "dev"

func main() {
	args := os.Args[1:]
	cmd := "serve"
	if len(args) > 0 && !strings.HasPrefix(args[0], "-") {
		cmd, args = args[0], args[1:]
	}
	var err error
	switch cmd {
	case "serve":
		err = serve(args)
	case "import":
		err = importCmd(args)
	case "config":
		config.Example(os.Stdout)
	case "version":
		fmt.Println("LocalTube", version)
	case "help", "-h", "--help":
		usage()
	default:
		fmt.Fprintf(os.Stderr, "unknown command: %s\n\n", cmd)
		usage()
		os.Exit(2)
	}
	if err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return
		}
		fmt.Fprintln(os.Stderr, "Error:", err)
		os.Exit(1)
	}
}

func usage() {
	fmt.Println(`LocalTube - a private YouTube for your home network.

Usage:
  localtube [serve] [options]          start the website
  localtube import [options] <path>    import videos from a folder or files (copies; -move moves;
                                       -channel @handle picks the channel)
  localtube config                     print every setting, with its default, as a config file
  localtube version

Common options (every setting can also be a LOCALTUBE_* environment variable or a
line in localtube.conf; see "localtube config"):
  -addr :8090        listen address
  -data ./data       database, logs and, by default, videos
  -media <folder>    videos folder (default <data>/media)
  -config <file>     config file
  -lang auto         interface language: auto, en or pt-BR
  -encoder auto      auto (Intel Quick Sync when available) or libx264`)
}

type app struct {
	cfg     *config.Config
	store   *store.Store
	storage *media.Storage
	lib     *media.Library
	log     *slog.Logger
	logFile io.Closer
}

func open(name string, args []string) (*app, error) {
	cfg, err := config.Parse(name, args)
	if err != nil {
		return nil, err
	}
	if err := os.MkdirAll(cfg.LogDir(), 0o755); err != nil {
		return nil, err
	}
	logFile, err := os.OpenFile(filepath.Join(cfg.LogDir(), "localtube.log"), os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o644)
	if err != nil {
		return nil, err
	}
	log := slog.New(slog.NewTextHandler(io.MultiWriter(os.Stdout, logFile), nil))
	st, err := store.Open(cfg.DBPath(), cfg.Timezone)
	if err != nil {
		logFile.Close()
		return nil, err
	}
	storage := &media.Storage{Base: cfg.MediaDir}
	if err := storage.EnsureDirs(); err != nil {
		st.Close()
		logFile.Close()
		return nil, err
	}
	lib := &media.Library{Store: st, Storage: storage}
	return &app{cfg: cfg, store: st, storage: storage, lib: lib, log: log, logFile: logFile}, nil
}

func (a *app) close() {
	a.store.Close()
	a.logFile.Close()
}

func serve(args []string) error {
	a, err := open("serve", args)
	if err != nil {
		return err
	}
	defer a.close()
	cfg := a.cfg
	if cfg.ConfigFile != "" {
		a.log.Info("config file", "path", cfg.ConfigFile)
	}

	tr := &media.Transcoder{
		FFmpeg: cfg.FFmpeg, FFprobe: cfg.FFprobe, Encoder: cfg.Encoder,
		MaxShortSide: cfg.MaxShortSide, MaxFPS: cfg.MaxFPS, CRF: cfg.CRF, QSVQuality: cfg.QSVQuality,
		X264Preset: cfg.X264Preset, AudioBitrate: cfg.AudioBitrate,
		CacheDir: cfg.CacheDir(), Logf: func(msg string) { a.log.Info(msg) },
	}
	if err := tr.CheckBinaries(); err != nil {
		a.log.Warn("FFmpeg not available: videos will wait in the queue until it is installed", "err", err)
	}
	w := worker.New(a.store, a.storage, tr, cfg.LogDir(), a.log)
	a.lib.Notify = w.Wake
	go tr.DetectGPU() // find out what the GPU can do now, so the first conversion doesn't wait

	var webFS fs.FS = web.FS
	if cfg.Dev {
		webFS = os.DirFS("web")
	}
	srv, err := server.New(cfg, a.store, a.storage, a.lib, w, tr, webFS, a.log)
	if err != nil {
		return err
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	ln, err := net.Listen("tcp", cfg.Addr)
	if err != nil {
		return err
	}
	httpSrv := &http.Server{
		Handler:           srv.Handler(),
		ReadHeaderTimeout: 15 * time.Second,
		IdleTimeout:       2 * time.Minute,
		// No ReadTimeout/WriteTimeout: uploads and long videos can take many minutes.
	}

	workerDone := make(chan struct{})
	go func() {
		w.Run(ctx)
		close(workerDone)
	}()
	srv.StartMaintenance(ctx.Done())

	a.log.Info("LocalTube is running", "url", "http://localhost"+portOf(cfg.Addr)+cfg.BasePath, "data", cfg.DataDir, "media", cfg.MediaDir)
	errCh := make(chan error, 1)
	go func() { errCh <- httpSrv.Serve(ln) }()

	select {
	case err := <-errCh:
		return err
	case <-ctx.Done():
	}
	a.log.Info("shutting down...")
	shutCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	httpSrv.Shutdown(shutCtx)
	<-workerDone
	return nil
}

func portOf(addr string) string {
	if _, p, err := net.SplitHostPort(addr); err == nil && p != "80" {
		return ":" + p
	}
	return ""
}

func importCmd(args []string) error {
	a, err := open("import", args)
	if err != nil {
		return err
	}
	defer a.close()
	if len(a.cfg.Args) != 1 {
		return errors.New("give a file or a folder: localtube import [-move] <path>")
	}
	root := a.cfg.Args[0]
	var files []string
	st, err := os.Stat(root)
	if err != nil {
		return fmt.Errorf("not found: %s", root)
	}
	if st.IsDir() {
		filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
			if err == nil && !d.IsDir() && media.IsVideoName(d.Name(), config.VideoExtensions) {
				files = append(files, p)
			}
			return nil
		})
		sort.Strings(files)
	} else {
		files = []string{root}
	}
	if len(files) == 0 {
		fmt.Println("No videos found.")
		return nil
	}
	var owner *store.User
	if a.cfg.Channel != "" {
		if owner, err = a.store.UserByHandle(a.cfg.Channel); err != nil {
			return fmt.Errorf("channel %s not found", a.cfg.Channel)
		}
	} else if owner, err = a.store.FirstAdmin(); err != nil {
		return err
	}
	var ownerID int64
	if owner != nil {
		ownerID = owner.ID
		fmt.Printf("Channel: %s (@%s)\n", owner.Name, owner.Handle)
	}
	count := 0
	for _, f := range files {
		it, err := a.lib.AddFile(f, filepath.Base(f), a.cfg.Move, ownerID)
		if err != nil {
			fmt.Fprintf(os.Stderr, "x %s: %v\n", filepath.Base(f), err)
			continue
		}
		fmt.Printf("+ %s  %s\n", it.Slug, filepath.Base(f))
		count++
	}
	fmt.Printf("%d video(s) queued. LocalTube converts them while it is running.\n", count)
	return nil
}
