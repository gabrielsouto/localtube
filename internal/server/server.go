// Package server is LocalTube's website and API.
package server

import (
	"crypto/rand"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"net"
	"net/http"
	"os"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	tusd "github.com/tus/tusd/v2/pkg/handler"

	"github.com/gabrielsouto/localtube/internal/config"
	"github.com/gabrielsouto/localtube/internal/i18n"
	"github.com/gabrielsouto/localtube/internal/media"
	"github.com/gabrielsouto/localtube/internal/store"
	"github.com/gabrielsouto/localtube/internal/worker"
)

// Server ties together everything the website needs.
type Server struct {
	cfg     *config.Config
	store   *store.Store
	storage *media.Storage
	lib     *media.Library
	worker  *worker.Worker
	log     *slog.Logger

	web    fs.FS // web/ (templates, static, icons)
	render *renderer
	icons  *iconCache
	tus    *tusd.Handler

	fixedLang   *i18n.Lang // nil = from the browser
	shortcutKey string

	lanMu    sync.Mutex
	lanCache []string
	lanAt    time.Time
}

// New builds the server.
func New(cfg *config.Config, st *store.Store, storage *media.Storage, lib *media.Library, w *worker.Worker, web fs.FS, log *slog.Logger) (*Server, error) {
	s := &Server{cfg: cfg, store: st, storage: storage, lib: lib, worker: w, web: web, log: log}
	if cfg.Language != "" && cfg.Language != "auto" {
		l, ok := i18n.Get(cfg.Language)
		if !ok {
			return nil, fmt.Errorf("unknown language %q (available: en, pt-BR)", cfg.Language)
		}
		s.fixedLang = l
	}
	s.icons = &iconCache{fsys: web, m: map[string]string{}}
	var err error
	if s.render, err = newRenderer(web, cfg.Dev, s.templateFuncs); err != nil {
		return nil, fmt.Errorf("templates: %w", err)
	}
	if s.shortcutKey, err = s.loadShortcutKey(); err != nil {
		return nil, err
	}
	if err := storage.EnsureDirs(); err != nil {
		return nil, err
	}
	if s.tus, err = s.newTusHandler(); err != nil {
		return nil, fmt.Errorf("tus: %w", err)
	}
	return s, nil
}

// loadShortcutKey uses the configured key or generates one on first run (stored in the database).
func (s *Server) loadShortcutKey() (string, error) {
	if s.cfg.ShortcutKey != "" {
		return s.cfg.ShortcutKey, nil
	}
	key, err := s.store.Setting("shortcut_key")
	if err != nil || key != "" {
		return key, err
	}
	b := make([]byte, 12)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	key = hex.EncodeToString(b)
	return key, s.store.SetSetting("shortcut_key", key)
}

// Handler is the http.Handler with every route and protection.
func (s *Server) Handler() http.Handler {
	mux := http.NewServeMux()

	// Pages
	mux.HandleFunc("GET /{$}", s.handleHome)
	mux.HandleFunc("GET /search", s.handleSearch)
	mux.HandleFunc("GET /trash", s.handleTrash)
	mux.HandleFunc("GET /upload", s.handleUploadPage)
	mux.HandleFunc("GET /v/{slug}", s.handleWatch)
	mux.HandleFunc("POST /v/{slug}/edit", s.handleEdit)
	mux.HandleFunc("POST /v/{slug}/delete", s.handleDelete)
	mux.HandleFunc("POST /v/{slug}/restore", s.handleRestore)
	mux.HandleFunc("POST /v/{slug}/destroy", s.handleDestroy)
	mux.HandleFunc("POST /v/{slug}/reprocess", s.handleReprocess)
	mux.HandleFunc("GET /part/{kind}/{slug}", s.handleFragment)
	mux.HandleFunc("GET /manifest.webmanifest", s.handleManifest)
	if s.cfg.ShortcutEnabled {
		mux.HandleFunc("GET /shortcut", s.handleShortcutHelp)
		mux.HandleFunc("/api/shortcut", s.handleShortcut)
	}

	// Files
	mux.HandleFunc("GET /media/{dir}/{file}", s.handleMedia)
	mux.Handle("GET /static/", s.staticHandler())
	mux.HandleFunc("GET /favicon.ico", func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, s.url("/static/img/favicon-32.png"), http.StatusMovedPermanently)
	})

	// API
	mux.HandleFunc("POST /api/uploads/check", s.handleUploadCheck)
	mux.HandleFunc("GET /api/uploads/{id}", s.handleUploadStatus)
	mux.Handle("/api/tus/", http.StripPrefix("/api/tus/", s.tus))
	mux.HandleFunc("GET /api/status", s.handleStatus)
	mux.HandleFunc("POST /api/v/{slug}/viewed", s.handleViewed)

	var h http.Handler = s.langSwitch(mux)
	if base := strings.TrimSuffix(s.cfg.BasePath, "/"); base != "" {
		inner := http.StripPrefix(base, h)
		h = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == base {
				http.Redirect(w, r, base+"/", http.StatusMovedPermanently)
				return
			}
			inner.ServeHTTP(w, r)
		})
	}

	h = s.basicAuth(h)
	// Forms and API only accept requests from the site itself (Go's CSRF protection).
	// The iOS Shortcut sends no Origin/Sec-Fetch-Site, so it passes.
	cop := http.NewCrossOriginProtection()
	cop.SetDenyHandler(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "Cross-origin request refused.", http.StatusForbidden)
	}))
	h = cop.Handler(h)
	h = s.hostCheck(h)
	return s.recoverer(h)
}

func (s *Server) recoverer(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		defer func() {
			if v := recover(); v != nil {
				if v == http.ErrAbortHandler {
					panic(v)
				}
				s.log.Error("panic", "path", r.URL.Path, "err", v)
				http.Error(w, "Internal error.", http.StatusInternalServerError)
			}
		}()
		next.ServeHTTP(w, r)
	})
}

// hostCheck accepts only local network names in the Host header (localhost, the Wi-Fi IP, a
// .local name) instead of requiring a single address. It protects against DNS rebinding.
func (s *Server) hostCheck(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if s.cfg.LANOnly && !s.cfg.Dev && !s.isLocalHost(r.Host) {
			http.Error(w, "Host not allowed. Set LOCALTUBE_ALLOWED_HOSTS or LOCALTUBE_LAN_ONLY=false.", http.StatusBadRequest)
			return
		}
		next.ServeHTTP(w, r)
	})
}

func (s *Server) isLocalHost(hostport string) bool {
	host := strings.ToLower(hostport)
	if h, _, err := net.SplitHostPort(host); err == nil {
		host = h
	}
	host = strings.Trim(host, "[]")
	if host == "" || host == "localhost" {
		return true
	}
	for _, h := range s.cfg.AllowedHosts {
		if h == host {
			return true
		}
	}
	if name, err := os.Hostname(); err == nil && host == strings.ToLower(name) {
		return true
	}
	for _, suffix := range []string{".local", ".lan", ".home", ".internal", ".localhost", ".home.arpa"} {
		if strings.HasSuffix(host, suffix) {
			return true
		}
	}
	if i := strings.IndexByte(host, '%'); i >= 0 { // fe80::1%eth0
		host = host[:i]
	}
	if ip := net.ParseIP(host); ip != nil {
		return ip.IsLoopback() || ip.IsPrivate() || ip.IsLinkLocalUnicast()
	}
	return false
}

// basicAuth asks for a user and password when LOCALTUBE_PASSWORD is set. The iOS Shortcut has
// its own key, and the manifest, icons and CSS stay public (browsers fetch some without credentials).
func (s *Server) basicAuth(next http.Handler) http.Handler {
	if s.cfg.Password == "" {
		return next
	}
	user, pass := []byte(s.cfg.Username), []byte(s.cfg.Password)
	base := strings.TrimSuffix(s.cfg.BasePath, "/")
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		p := strings.TrimPrefix(r.URL.Path, base)
		if p == "/api/shortcut" || p == "/manifest.webmanifest" || p == "/favicon.ico" || strings.HasPrefix(p, "/static/") {
			next.ServeHTTP(w, r)
			return
		}
		u, pw, ok := r.BasicAuth()
		if !ok || subtle.ConstantTimeCompare([]byte(u), user) != 1 || subtle.ConstantTimeCompare([]byte(pw), pass) != 1 {
			w.Header().Set("WWW-Authenticate", `Basic realm="`+strings.ReplaceAll(s.cfg.Name, `"`, "")+`", charset="UTF-8"`)
			http.Error(w, "Login required.", http.StatusUnauthorized)
			return
		}
		next.ServeHTTP(w, r)
	})
}

const langCookie = "lt_lang"

// lang is the language for this request: the configured one, the visitor's choice, or the browser's.
func (s *Server) lang(r *http.Request) *i18n.Lang {
	if s.fixedLang != nil {
		return s.fixedLang
	}
	if c, err := r.Cookie(langCookie); err == nil {
		if l, ok := i18n.Get(c.Value); ok {
			return l
		}
	}
	return i18n.FromAcceptLanguage(r.Header.Get("Accept-Language"), i18n.English)
}

// langSwitch handles ?lang=xx links: remembers the choice in a cookie and reloads the page.
func (s *Server) langSwitch(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		code := r.URL.Query().Get("lang")
		if code == "" || r.Method != http.MethodGet || s.fixedLang != nil {
			next.ServeHTTP(w, r)
			return
		}
		if l, ok := i18n.Get(code); ok {
			http.SetCookie(w, &http.Cookie{Name: langCookie, Value: l.Code, Path: s.cfg.BasePath,
				MaxAge: 365 * 24 * 3600, SameSite: http.SameSiteLaxMode})
		}
		q := r.URL.Query()
		q.Del("lang")
		target := s.url(r.URL.Path)
		if enc := q.Encode(); enc != "" {
			target += "?" + enc
		}
		http.Redirect(w, r, target, http.StatusSeeOther)
	})
}

// url builds a path inside the site (with the base path).
func (s *Server) url(p string) string {
	return s.cfg.BasePath + strings.TrimPrefix(p, "/")
}

func (s *Server) mediaURL(rel string) string {
	if rel == "" {
		return ""
	}
	return s.url("/media/" + rel)
}

func (s *Server) thumbURL(it *store.Item) string {
	if it.ThumbFile == "" {
		return ""
	}
	// ?v= makes the browser fetch it again if the video is converted again
	return s.mediaURL(it.ThumbFile) + "?v=" + strconv.FormatInt(it.Modified.Unix(), 10)
}

// title is the title shown for an item: the one given by the user or, if never renamed, its
// recording date in the visitor's language (or the file name, before the date is known).
func title(l *i18n.Lang, it *store.Item) string {
	switch {
	case it.Title != "":
		return it.Title
	case it.CapturedAt != nil:
		return l.AutoTitle(*it.CapturedAt)
	default:
		name := it.OriginalName
		if i := strings.LastIndexByte(name, '.'); i > 0 {
			name = name[:i]
		}
		if name == "" {
			return l.T("Video")
		}
		return name
	}
}

// lanURLs are the addresses to open LocalTube on a phone (this computer's local network IPs).
// Reading the network adapters is slow on Windows (~15 ms), so the list is cached for a minute.
func (s *Server) lanURLs() []string {
	s.lanMu.Lock()
	defer s.lanMu.Unlock()
	if s.lanCache == nil || time.Since(s.lanAt) > time.Minute {
		s.lanCache, s.lanAt = s.detectLanURLs(), time.Now()
	}
	return s.lanCache
}

func (s *Server) detectLanURLs() []string {
	if s.cfg.PublicURL != "" {
		return []string{s.cfg.PublicURL + "/"}
	}
	if inContainer {
		// inside Docker only the container's own IPs are visible; use LOCALTUBE_PUBLIC_URL
		return []string{}
	}
	port := ""
	if _, p, err := net.SplitHostPort(s.cfg.Addr); err == nil && p != "" && p != "80" {
		port = ":" + p
	}
	type cand struct {
		ip   string
		rank int
	}
	var list []cand
	ifaces, _ := net.Interfaces()
	for _, ifc := range ifaces {
		if ifc.Flags&net.FlagUp == 0 || ifc.Flags&net.FlagLoopback != 0 || isVirtual(ifc.Name) {
			continue
		}
		addrs, _ := ifc.Addrs()
		for _, a := range addrs {
			ipn, ok := a.(*net.IPNet)
			if !ok || ipn.IP.To4() == nil || !ipn.IP.IsPrivate() {
				continue
			}
			ip := ipn.IP.To4()
			rank := 2
			switch {
			case ip[0] == 192 && ip[1] == 168:
				rank = 0
			case ip[0] == 10:
				rank = 1
			}
			list = append(list, cand{ip.String(), rank})
		}
	}
	sort.SliceStable(list, func(i, j int) bool { return list[i].rank < list[j].rank })
	urls := make([]string, 0, len(list))
	for _, c := range list {
		urls = append(urls, "http://"+c.ip+port+s.cfg.BasePath)
	}
	return urls
}

// inContainer tells whether the program runs in Docker/Podman.
var inContainer = func() bool {
	if _, err := os.Stat("/.dockerenv"); err == nil {
		return true
	}
	_, err := os.Stat("/run/.containerenv")
	return err == nil || os.Getenv("container") != ""
}()

// isVirtual skips adapters of virtual machines, WSL and Docker, which phones can't reach.
func isVirtual(name string) bool {
	n := strings.ToLower(name)
	for _, k := range []string{"vethernet", "wsl", "hyper-v", "docker", "virtualbox", "vmware", "vmnet", "veth", "br-", "virbr", "tailscale", "zerotier", "loopback"} {
		if strings.Contains(n, k) {
			return true
		}
	}
	return false
}

// baseURL is the site address as the browser sees it (for links used elsewhere, e.g. the Shortcut).
func (s *Server) baseURL(r *http.Request) string {
	scheme := "http"
	if r.TLS != nil {
		scheme = "https"
	}
	return scheme + "://" + r.Host + s.cfg.BasePath
}

func (s *Server) item(w http.ResponseWriter, r *http.Request) (*store.Item, bool) {
	it, err := s.store.BySlug(r.PathValue("slug"))
	if errors.Is(err, store.ErrNotFound) {
		s.notFound(w, r, s.lang(r).T("Video not found."))
		return nil, false
	}
	if err != nil {
		s.serverError(w, r, err)
		return nil, false
	}
	return it, true
}

func (s *Server) notFound(w http.ResponseWriter, r *http.Request, msg string) {
	if strings.HasPrefix(r.URL.Path, "/api/") || r.Header.Get("HX-Request") != "" {
		writeJSON(w, http.StatusNotFound, map[string]any{"error": msg})
		return
	}
	l := s.lang(r)
	s.renderPage(w, r, http.StatusNotFound, "error", layoutData{Title: l.T("Not found"), Page: map[string]any{
		"Heading": msg, "Text": l.T("The link may be wrong, or the video was permanently deleted."),
	}})
}

func (s *Server) serverError(w http.ResponseWriter, r *http.Request, err error) {
	s.log.Error("error", "path", r.URL.Path, "err", err)
	http.Error(w, "Internal error: "+err.Error(), http.StatusInternalServerError)
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	enc := json.NewEncoder(w)
	enc.SetEscapeHTML(false)
	enc.Encode(v)
}

func writeText(w http.ResponseWriter, status int, msg string) {
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	fmt.Fprint(w, msg)
}

// redirectBack returns to the previous page if it is on this site; otherwise to fallback.
func (s *Server) redirectBack(w http.ResponseWriter, r *http.Request, fallback string) {
	if ref := r.Referer(); ref != "" {
		if i := strings.Index(ref, "://"); i >= 0 {
			host, p, _ := strings.Cut(ref[i+3:], "/")
			if host == r.Host && strings.HasPrefix("/"+p, s.cfg.BasePath) {
				http.Redirect(w, r, "/"+p, http.StatusSeeOther)
				return
			}
		}
	}
	http.Redirect(w, r, fallback, http.StatusSeeOther)
}

// StartMaintenance removes abandoned uploads every few hours.
func (s *Server) StartMaintenance(stop <-chan struct{}) {
	go func() {
		s.cleanupUploads()
		t := time.NewTicker(6 * time.Hour)
		defer t.Stop()
		for {
			select {
			case <-stop:
				return
			case <-t.C:
				s.cleanupUploads()
			}
		}
	}()
}
