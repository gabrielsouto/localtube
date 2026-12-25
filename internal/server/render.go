package server

import (
	"bytes"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"html/template"
	"io/fs"
	"net/http"
	"path"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/gabrielsouto/localtube/internal/i18n"
	"github.com/gabrielsouto/localtube/internal/store"
)

// renderer builds pages from web/templates (layout + partials + one page), one set per language.
type renderer struct {
	fsys  fs.FS // web/ root
	dev   bool
	funcs func(*i18n.Lang) template.FuncMap

	mu    sync.Mutex
	sets  map[string]*templateSet // by language code
	built bool

	assetMu  sync.Mutex
	versions map[string]string
}

type templateSet struct {
	pages map[string]*template.Template
	parts *template.Template
}

func newRenderer(fsys fs.FS, dev bool, funcs func(*i18n.Lang) template.FuncMap) (*renderer, error) {
	r := &renderer{fsys: fsys, dev: dev, funcs: funcs, versions: map[string]string{}}
	return r, r.load()
}

func (r *renderer) load() error {
	sets := map[string]*templateSet{}
	files, err := fs.Glob(r.fsys, "templates/pages/*.html")
	if err != nil {
		return err
	}
	for _, l := range i18n.All() {
		base := template.New("").Funcs(r.funcs(l))
		if _, err := base.ParseFS(r.fsys, "templates/layout.html", "templates/partials/*.html"); err != nil {
			return err
		}
		set := &templateSet{pages: map[string]*template.Template{}, parts: base}
		for _, f := range files {
			t, err := base.Clone()
			if err != nil {
				return err
			}
			if _, err := t.ParseFS(r.fsys, f); err != nil {
				return err
			}
			set.pages[strings.TrimSuffix(path.Base(f), ".html")] = t
		}
		sets[l.Code] = set
	}
	r.mu.Lock()
	r.sets = sets
	r.versions = map[string]string{}
	r.mu.Unlock()
	return nil
}

// get returns a page template ("" = only the partials) for a language.
func (r *renderer) get(l *i18n.Lang, page string) (*template.Template, error) {
	if r.dev {
		if err := r.load(); err != nil {
			return nil, err
		}
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	set := r.sets[l.Code]
	if page == "" {
		return set.parts, nil
	}
	t, ok := set.pages[page]
	if !ok {
		return nil, fmt.Errorf("page %q does not exist", page)
	}
	return t, nil
}

// assetVersion is a short hash of a static file (for ?v= and long caching).
func (r *renderer) assetVersion(name string) string {
	r.assetMu.Lock()
	defer r.assetMu.Unlock()
	if v, ok := r.versions[name]; ok && !r.dev {
		return v
	}
	b, err := fs.ReadFile(r.fsys, "static/"+name)
	if err != nil {
		return "0"
	}
	sum := sha256.Sum256(b)
	v := hex.EncodeToString(sum[:4])
	r.versions[name] = v
	return v
}

// iconCache keeps the Lucide icons (only their paths; the <svg> is built here).
type iconCache struct {
	fsys fs.FS
	mu   sync.Mutex
	m    map[string]string
}

func (c *iconCache) get(name, class string) template.HTML {
	c.mu.Lock()
	inner, ok := c.m[name]
	if !ok {
		b, _ := fs.ReadFile(c.fsys, "icons/"+path.Base(name)+".svg")
		inner = strings.TrimSpace(string(b))
		c.m[name] = inner
	}
	c.mu.Unlock()
	return template.HTML(fmt.Sprintf(`<svg xmlns="http://www.w3.org/2000/svg" viewBox="0 0 24 24" fill="none" stroke="currentColor" `+
		`stroke-width="2" stroke-linecap="round" stroke-linejoin="round" class="%s" aria-hidden="true">%s</svg>`,
		template.HTMLEscapeString(class), inner))
}

var logoSeq atomic.Int64

// logoSVG is LocalTube's mark: a little house with a play button (home videos, on the home network).
func logoSVG(class string) template.HTML {
	id := fmt.Sprintf("lt-g-%d", logoSeq.Add(1))
	return template.HTML(fmt.Sprintf(`<svg viewBox="0 0 32 32" class="%s" aria-hidden="true">
    <defs>
        <linearGradient id="%s" x1="0" y1="0" x2="1" y2="1">
            <stop offset="0" stop-color="#ff3d5a"/>
            <stop offset="1" stop-color="#ff8a3d"/>
        </linearGradient>
    </defs>
    <path d="M14.2 3.6a3 3 0 0 1 3.6 0l9.6 7.3A4 4 0 0 1 29 14.1V25a4 4 0 0 1-4 4H7a4 4 0 0 1-4-4V14.1a4 4 0 0 1 1.6-3.2z" fill="url(#%s)"/>
    <path d="M13 14.6v7.8a1 1 0 0 0 1.5.86l6.4-3.9a1 1 0 0 0 0-1.72l-6.4-3.9a1 1 0 0 0-1.5.86z" fill="#fff"/>
</svg>`, template.HTMLEscapeString(class), id, id))
}

type navItem struct{ Key, Label, Short, Icon, URL string }

// navItems are the side menu entries for the signed-in account (nil = visitor).
func (s *Server) navItems(u *store.User) []navItem {
	all := []navItem{
		{"home", "Home", "Home", "house", "/"},
		{"channels", "Channels", "Channels", "users", "/channels"},
		{"mychannel", "Your channel", "You", "square-play", "/c/"},
		{"upload", "Upload videos", "Upload", "upload", "/upload"},
		{"live", "Go live", "Live", "radio", "/live"},
		{"shortcut", "iPhone Shortcut", "Shortcut", "smartphone", "/shortcut"},
		{"trash", "Trash", "Trash", "trash-2", "/trash"},
		{"accounts", "Accounts", "Accounts", "shield-user", "/accounts"},
	}
	var items []navItem
	for _, it := range all {
		switch {
		case u == nil && it.Key != "home" && it.Key != "channels":
			continue
		case it.Key == "shortcut" && !s.cfg.ShortcutEnabled:
			continue
		case it.Key == "accounts" && !u.IsAdmin:
			continue
		case it.Key == "mychannel":
			it.URL += u.Handle
		}
		items = append(items, it)
	}
	return items
}

// pictureURL is the address of a channel picture (avatar or banner).
func (s *Server) pictureURL(u *store.User, rel string) string {
	if u == nil || rel == "" {
		return ""
	}
	return s.mediaURL(rel) + "?v=" + strconv.FormatInt(u.Updated.Unix(), 10)
}

func statusText(l *i18n.Lang, it *store.Item) string {
	switch it.Status {
	case store.StatusQueued:
		return l.T("Waiting to convert")
	case store.StatusProcessing:
		return l.T("Converting… %d%%", int(it.Progress))
	case store.StatusEnding:
		return l.T("Saving the live…")
	case store.StatusFailed:
		return l.T("Conversion failed")
	}
	return ""
}

func codecLabel(codec string) string {
	if codec == "hevc" {
		return "HEVC (H.265)"
	}
	return strings.ToUpper(codec)
}

// templateFuncs are the functions available in the templates of one language.
func (s *Server) templateFuncs(l *i18n.Lang) template.FuncMap {
	return template.FuncMap{
		"t": func(msg string, args ...any) string { return l.T(msg, args...) },
		// th is for translations that contain HTML (only from the catalog, never user input)
		"th": func(msg string, args ...any) template.HTML { return template.HTML(l.T(msg, args...)) },
		"url": func(parts ...any) string {
			var b strings.Builder
			for _, p := range parts {
				fmt.Fprint(&b, p)
			}
			return s.url(b.String())
		},
		"asset": func(name string) string {
			return s.url("/static/"+name) + "?v=" + s.render.assetVersion(name)
		},
		"icon":     func(name, class string) template.HTML { return s.icons.get(name, class) },
		"logo":     logoSVG,
		"thumbURL": s.thumbURL,
		"webURL":   func(it *store.Item) string { return s.mediaURL(it.WebFile) },
		"origURL":  func(it *store.Item) string { return s.mediaURL(it.OriginalFile) },
		"title":    func(it *store.Item) string { return title(l, it) },
		"bytes":    l.Bytes,
		"ago":      func(t time.Time) string { return l.Ago(t, s.store.Now()) },
		"date":     func(t time.Time) string { return l.Date(t, false) },
		"dateTime": func(t time.Time) string { return l.Date(t, true) },
		"views":    l.Views,
		"duration": i18n.Duration,
		"status":   func(it *store.Item) string { return statusText(l, it) },
		"codec":    codecLabel,
		"json": func(v any) (string, error) {
			b, err := json.Marshal(v)
			return string(b), err
		},
		"dict": func(kv ...any) (map[string]any, error) {
			if len(kv)%2 != 0 {
				return nil, fmt.Errorf("dict: odd number of arguments")
			}
			m := make(map[string]any, len(kv)/2)
			for i := 0; i < len(kv); i += 2 {
				k, ok := kv[i].(string)
				if !ok {
					return nil, fmt.Errorf("dict: key is not a string")
				}
				m[k] = kv[i+1]
			}
			return m, nil
		},
		"cond": func(c, a, b any) any {
			if ok, _ := template.IsTrue(c); ok {
				return a
			}
			return b
		},
		"navItems": s.navItems,
		// channel is the channel of a video (nil when it has none)
		"channel": func(it *store.Item) *store.User {
			if it == nil || it.UserID == 0 {
				return nil
			}
			u, _ := s.store.UserByID(it.UserID)
			return u
		},
		"avatarURL": func(u *store.User) string {
			if u == nil {
				return ""
			}
			return s.pictureURL(u, u.AvatarFile)
		},
		"bannerURL": func(u *store.User) string {
			if u == nil {
				return ""
			}
			return s.pictureURL(u, u.BannerFile)
		},
		"videoCount": func(n int) string {
			return l.Plural(n, "%d video", "%d videos")
		},
		"round": func(f float64) int { return int(f + 0.5) },
	}
}

// layoutData is shared by every page.
type layoutData struct {
	App       string
	Lang      *i18n.Lang
	Langs     []*i18n.Lang // for the language switch (empty when the language is fixed)
	Title     string
	Section   string
	FullWidth bool
	Q         string
	Flash     *flash
	Disk      diskInfo
	LanURLs   []string
	Shortcut  bool        // iOS Shortcut enabled
	Player    bool        // load Plyr
	Live      bool        // load the HLS player
	User      *store.User // signed-in account (nil = visitor)
	CanSignUp bool        // visitors may create a channel
	Page      any
}

type diskInfo struct {
	OK      bool
	Free    int64
	Total   int64
	UsedPct int
}

func (s *Server) diskInfo() diskInfo {
	free, total, err := s.storage.DiskSpace()
	if err != nil || total <= 0 {
		return diskInfo{}
	}
	return diskInfo{OK: true, Free: free, Total: total, UsedPct: int(100 - float64(free)/float64(total)*100 + 0.5)}
}

// renderPage renders a full page inside the layout.
func (s *Server) renderPage(w http.ResponseWriter, r *http.Request, status int, page string, d layoutData) {
	l := s.lang(r)
	t, err := s.render.get(l, page)
	if err != nil {
		s.serverError(w, r, err)
		return
	}
	d.App = s.cfg.Name
	d.Lang = l
	if s.fixedLang == nil {
		d.Langs = i18n.All()
	}
	d.Q = strings.TrimSpace(r.URL.Query().Get("q"))
	d.Flash = s.takeFlash(w, r)
	d.Disk = s.diskInfo()
	d.LanURLs = s.lanURLs()
	d.Shortcut = s.cfg.ShortcutEnabled
	d.User = currentUser(r)
	d.CanSignUp = d.User == nil && s.canSignUp()
	var buf bytes.Buffer
	if err := t.ExecuteTemplate(&buf, "layout", d); err != nil {
		s.serverError(w, r, err)
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Content-Language", l.Code)
	w.WriteHeader(status)
	buf.WriteTo(w)
}

// renderPartial renders only a fragment (HTMX responses).
func (s *Server) renderPartial(w http.ResponseWriter, r *http.Request, name string, data any) {
	t, err := s.render.get(s.lang(r), "")
	if err != nil {
		s.serverError(w, r, err)
		return
	}
	var buf bytes.Buffer
	if err := t.ExecuteTemplate(&buf, name, data); err != nil {
		s.serverError(w, r, err)
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	buf.WriteTo(w)
}

// Notices (toasts) between a POST and its redirect, kept in a short-lived cookie.

type flash struct {
	Type    string `json:"t"`
	Message string `json:"m"`
	Undo    string `json:"u,omitempty"` // slug for the "Undo" button
}

const flashCookie = "lt_flash"

func (s *Server) setFlash(w http.ResponseWriter, typ, msg, undo string) {
	b, _ := json.Marshal(flash{Type: typ, Message: msg, Undo: undo})
	http.SetCookie(w, &http.Cookie{
		Name: flashCookie, Value: base64.RawURLEncoding.EncodeToString(b), Path: s.cfg.BasePath,
		HttpOnly: true, SameSite: http.SameSiteLaxMode, MaxAge: 60,
	})
}

func (s *Server) takeFlash(w http.ResponseWriter, r *http.Request) *flash {
	c, err := r.Cookie(flashCookie)
	if err != nil {
		return nil
	}
	http.SetCookie(w, &http.Cookie{Name: flashCookie, Path: s.cfg.BasePath, MaxAge: -1})
	b, err := base64.RawURLEncoding.DecodeString(c.Value)
	if err != nil {
		return nil
	}
	var f flash
	if json.Unmarshal(b, &f) != nil || f.Message == "" {
		return nil
	}
	return &f
}
