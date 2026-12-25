package server

import (
	"net/http"
	"net/url"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/gabrielsouto/localtube/internal/config"
	"github.com/gabrielsouto/localtube/internal/live"
	"github.com/gabrielsouto/localtube/internal/store"
)

var yearRe = regexp.MustCompile(`^\d{4}$`)

type chip struct {
	Label  string
	URL    string
	Active bool
}

type homePage struct {
	Solo      bool // a single channel's videos: the cards don't show the channel
	Items     []*store.Item
	Chips     []chip
	HasFilter bool
	IsEmpty   bool
	NextURL   string // "More videos"
	FirstLAN  string
}

// handleHome is the home page: filters and the video grid.
func (s *Server) handleHome(w http.ResponseWriter, r *http.Request) {
	l := s.lang(r)
	q := r.URL.Query()
	year, filter := q.Get("year"), q.Get("filter")
	if !yearRe.MatchString(year) {
		year = ""
	}
	if filter != "processing" && filter != "hdr" {
		filter = ""
	}
	pageNum, _ := strconv.Atoi(q.Get("page"))
	pageNum = max(pageNum, 1)
	per := s.cfg.PageSize

	items, err := s.store.List(store.ListFilter{Year: year, Filter: filter, Limit: per + 1, Offset: (pageNum - 1) * per})
	if err != nil {
		s.serverError(w, r, err)
		return
	}
	p := homePage{HasFilter: year != "" || filter != ""}
	if len(items) > per {
		items = items[:per]
		next := url.Values{"page": {strconv.Itoa(pageNum + 1)}}
		if year != "" {
			next.Set("year", year)
		}
		if filter != "" {
			next.Set("filter", filter)
		}
		p.NextURL = s.url("/") + "?" + next.Encode()
	}
	p.Items = items

	// "More videos" through HTMX: only the next cards
	if r.Header.Get("HX-Request") != "" && pageNum > 1 {
		s.renderPartial(w, r, "home_more", p)
		return
	}

	pending, err := s.store.CountPending()
	if err != nil {
		s.serverError(w, r, err)
		return
	}
	hasHDR, _ := s.store.HasHDR()
	years, _ := s.store.Years()
	if pending > 0 {
		s.worker.Wake()
	}

	link := func(k, v string) string {
		if k == "" {
			return s.url("/")
		}
		return s.url("/") + "?" + url.Values{k: {v}}.Encode()
	}
	p.Chips = append(p.Chips, chip{l.T("All"), link("", ""), year == "" && filter == ""})
	if pending > 0 || filter == "processing" {
		p.Chips = append(p.Chips, chip{l.T("Converting (%d)", pending), link("filter", "processing"), filter == "processing"})
	}
	if hasHDR {
		p.Chips = append(p.Chips, chip{"HDR", link("filter", "hdr"), filter == "hdr"})
	}
	for _, y := range years {
		p.Chips = append(p.Chips, chip{y, link("year", y), year == y})
	}
	p.IsEmpty = len(items) == 0 && pageNum == 1
	if lan := s.lanURLs(); len(lan) > 0 {
		p.FirstLAN = lan[0]
	}
	s.renderPage(w, r, http.StatusOK, "home", layoutData{Section: "home", Page: p})
}

// handleSearch shows search results.
func (s *Server) handleSearch(w http.ResponseWriter, r *http.Request) {
	l := s.lang(r)
	q := strings.TrimSpace(r.URL.Query().Get("q"))
	var items []*store.Item
	var channels []*store.User
	if q != "" {
		var err error
		if items, err = s.store.Search(q, 100); err != nil {
			s.serverError(w, r, err)
			return
		}
		if channels, err = s.store.Users(); err != nil {
			s.serverError(w, r, err)
			return
		}
		channels = matchChannels(channels, q)
	}
	t := l.T("Search")
	if q != "" {
		t = l.T("Search: %s", q)
	}
	s.renderPage(w, r, http.StatusOK, "search", layoutData{Title: t, Page: map[string]any{"Query": q, "Items": items, "Channels": channels}})
}

// matchChannels keeps the channels whose name or @handle contains every word of q.
func matchChannels(list []*store.User, q string) []*store.User {
	var out []*store.User
	words := strings.Fields(strings.ToLower(strings.TrimPrefix(q, "@")))
	for _, u := range list {
		text := strings.ToLower(u.Name + " " + u.Handle)
		ok := len(words) > 0
		for _, w := range words {
			if !strings.Contains(text, w) {
				ok = false
				break
			}
		}
		if ok {
			out = append(out, u)
		}
	}
	return out
}

// handleTrash is the trash: deleted videos can be restored or permanently deleted.
func (s *Server) handleTrash(w http.ResponseWriter, r *http.Request) {
	u, ok := s.requireUser(w, r)
	if !ok {
		return
	}
	items, err := s.store.Trash(ownerScope(u))
	if err != nil {
		s.serverError(w, r, err)
		return
	}
	var total int64
	for _, it := range items {
		total += it.OriginalSize + it.WebSize
	}
	s.renderPage(w, r, http.StatusOK, "trash", layoutData{Section: "trash", Title: s.lang(r).T("Trash"), Page: map[string]any{
		"Items": items, "Total": total,
	}})
}

type watchPage struct {
	Item           *store.Item
	Channel        *store.User // nil = video without a channel
	ChannelVideos  int
	CanEdit        bool
	Like           likeState
	Comments       commentsSection
	Title          string
	Next           []*store.Item
	HasAltOriginal bool
	UseOriginal    bool
	Src            string
	W, H           int
	Quality        string
	Live           *live.Status // nil = not a live broadcast
}

// ownerScope is the channel whose trash and queue an account sees (0 = every channel, for administrators).
func ownerScope(u *store.User) int64 {
	if u.IsAdmin {
		return 0
	}
	return u.ID
}

// handleWatch is the video page: player, title, actions, description and "Up next".
func (s *Server) handleWatch(w http.ResponseWriter, r *http.Request) {
	it, ok := s.item(w, r)
	if !ok {
		return
	}
	if it.Deleted != nil && !canEdit(currentUser(r), it) {
		// a video in the trash is visible only to whoever can restore it
		s.notFound(w, r, s.lang(r).T("Video not found."))
		return
	}
	next, err := s.store.Next(it.ID, 24)
	if err != nil {
		s.serverError(w, r, err)
		return
	}
	ext := strings.ToLower(strings.TrimPrefix(filepath.Ext(it.OriginalFile), "."))
	playable := ext == "mov" || ext == "mp4" || ext == "m4v"
	p := watchPage{Item: it, Title: title(s.lang(r), it), Next: next, Quality: it.QualityLabel(), W: it.Width, H: it.Height,
		CanEdit: canEdit(currentUser(r), it)}
	if p.Like, err = s.likeState(r, it); err != nil {
		s.serverError(w, r, err)
		return
	}
	if p.Comments, err = s.commentsSection(r, it); err != nil {
		s.serverError(w, r, err)
		return
	}
	if it.UserID != 0 {
		if ch, err := s.store.UserByID(it.UserID); err == nil {
			p.Channel = ch
			p.ChannelVideos, _ = s.store.CountVideos(ch.ID)
		}
	}
	// devices that play HEVC (iPhone, Mac...) get a button to watch the original in full quality
	p.HasAltOriginal = it.IsReady() && playable && (it.OriginalCodec != "h264" || it.IsHDR)
	p.UseOriginal = p.HasAltOriginal && r.URL.Query().Get("original") == "1"
	p.Src = s.mediaURL(it.WebFile)
	if p.UseOriginal {
		p.Src = s.mediaURL(it.OriginalFile)
	}
	if p.W <= 0 || p.H <= 0 {
		p.W, p.H = 16, 9
	}
	if it.IsLive() {
		p.Live = &live.Status{Started: it.DisplayDate()}
		if sess := s.lives.Get(it.ID); sess != nil {
			*p.Live = sess.Status()
		}
	}
	if it.IsPending() {
		s.worker.Wake()
	}
	s.renderPage(w, r, http.StatusOK, "watch", layoutData{Title: p.Title, FullWidth: true, Player: it.IsReady() || it.IsLive(), Live: it.IsLive(), Page: p})
}

// handleFragment returns an updated piece of an item being converted (HTMX polls every 3 s).
func (s *Server) handleFragment(w http.ResponseWriter, r *http.Request) {
	it, ok := s.item(w, r)
	if !ok {
		return
	}
	switch kind := r.PathValue("kind"); kind {
	case "card", "card-solo":
		s.renderPartial(w, r, "video_card", map[string]any{"Item": it, "Solo": kind == "card-solo"})
	case "row", "row-large":
		s.renderPartial(w, r, "video_row", map[string]any{"Item": it, "Large": kind == "row-large"})
	case "player":
		if !it.IsPending() {
			// ready (or failed): reload the page to build the player
			w.Header().Set("HX-Refresh", "true")
		}
		s.renderPartial(w, r, "player_pending", it)
	default:
		s.notFound(w, r, "Not found.")
	}
}

func (s *Server) handleEdit(w http.ResponseWriter, r *http.Request) {
	it, ok := s.requireEditor(w, r)
	if !ok {
		return
	}
	l := s.lang(r)
	t := strings.TrimSpace(r.PostFormValue("title"))
	desc := strings.TrimSpace(strings.ReplaceAll(r.PostFormValue("description"), "\r\n", "\n"))
	switch {
	case t == "":
		s.setFlash(w, "error", l.T("Give the video a title."), "")
	case utf8.RuneCountInString(t) > 255:
		s.setFlash(w, "error", l.T("Title too long."), "")
	default:
		if t == title(l, it) && it.Title == "" {
			t = "" // unchanged automatic title: keep it automatic (and translated)
		}
		if err := s.store.Update(it.ID, store.Fields{"title": t, "description": desc}); err != nil {
			s.serverError(w, r, err)
			return
		}
		s.setFlash(w, "success", l.T("Changes saved."), "")
	}
	http.Redirect(w, r, s.url("/v/"+it.Slug), http.StatusSeeOther)
}

func (s *Server) handleDelete(w http.ResponseWriter, r *http.Request) {
	it, ok := s.requireEditor(w, r)
	if !ok {
		return
	}
	if it.IsLive() && !s.lives.End(it.ID) {
		s.setFlash(w, "success", s.lang(r).T("The live ended before anything was recorded."), "")
		http.Redirect(w, r, s.url("/"), http.StatusSeeOther)
		return
	}
	if err := s.store.Update(it.ID, store.Fields{"deleted": s.store.Now()}); err != nil {
		s.serverError(w, r, err)
		return
	}
	s.setFlash(w, "success", s.lang(r).T("Video moved to the trash."), it.Slug)
	http.Redirect(w, r, s.url("/"), http.StatusSeeOther)
}

func (s *Server) handleRestore(w http.ResponseWriter, r *http.Request) {
	it, ok := s.requireEditor(w, r)
	if !ok {
		return
	}
	if err := s.store.Update(it.ID, store.Fields{"deleted": (*time.Time)(nil)}); err != nil {
		s.serverError(w, r, err)
		return
	}
	s.setFlash(w, "success", s.lang(r).T("Video restored."), "")
	s.redirectBack(w, r, s.url("/v/"+it.Slug))
}

func (s *Server) handleDestroy(w http.ResponseWriter, r *http.Request) {
	it, ok := s.requireEditor(w, r)
	if !ok {
		return
	}
	l := s.lang(r)
	if it.Deleted == nil {
		s.setFlash(w, "error", l.T("Move the video to the trash before deleting it permanently."), "")
		http.Redirect(w, r, s.url("/v/"+it.Slug), http.StatusSeeOther)
		return
	}
	if it.IsLive() || it.Status == store.StatusEnding {
		s.setFlash(w, "error", l.T("The recording of the live is still being saved. Try again in a moment."), "")
		http.Redirect(w, r, s.url("/trash"), http.StatusSeeOther)
		return
	}
	// if it is converting right now, stop FFmpeg before deleting the files
	s.worker.Cancel(it.ID)
	if err := s.lib.Destroy(it); err != nil {
		s.log.Error("destroy", "slug", it.Slug, "err", err)
		s.setFlash(w, "error", l.T("Some files could not be deleted. Try again in a moment."), "")
		http.Redirect(w, r, s.url("/trash"), http.StatusSeeOther)
		return
	}
	s.setFlash(w, "success", l.T("Video permanently deleted."), "")
	http.Redirect(w, r, s.url("/trash"), http.StatusSeeOther)
}

// likeState is what the like button shows.
type likeState struct {
	Slug     string
	Count    int
	Liked    bool
	SignedIn bool
}

func (s *Server) likeState(r *http.Request, it *store.Item) (likeState, error) {
	st := likeState{Slug: it.Slug}
	var uid int64
	if u := currentUser(r); u != nil {
		uid, st.SignedIn = u.ID, true
	}
	var err error
	st.Count, st.Liked, err = s.store.Likes(it.ID, uid)
	return st, err
}

// handleLike likes the video, or stops liking it if it was already liked (no dislike).
func (s *Server) handleLike(w http.ResponseWriter, r *http.Request) {
	u, ok := s.requireUser(w, r)
	if !ok {
		return
	}
	it, ok := s.item(w, r)
	if !ok {
		return
	}
	if it.Deleted != nil && !canEdit(u, it) {
		s.notFound(w, r, s.lang(r).T("Video not found."))
		return
	}
	_, liked, err := s.store.Likes(it.ID, u.ID)
	if err == nil {
		_, _, err = s.store.SetLike(it.ID, u.ID, !liked)
	}
	if err != nil {
		s.serverError(w, r, err)
		return
	}
	if r.Header.Get("HX-Request") == "" {
		http.Redirect(w, r, s.url("/v/"+it.Slug), http.StatusSeeOther)
		return
	}
	st, err := s.likeState(r, it)
	if err != nil {
		s.serverError(w, r, err)
		return
	}
	s.renderPartial(w, r, "like_button", st)
}

func (s *Server) handleReprocess(w http.ResponseWriter, r *http.Request) {
	it, ok := s.requireEditor(w, r)
	if !ok {
		return
	}
	if it.OriginalFile != "" && it.Status != store.StatusProcessing {
		if err := s.store.Requeue(it.ID); err != nil {
			s.serverError(w, r, err)
			return
		}
		s.worker.Wake()
		s.setFlash(w, "success", s.lang(r).T("Video sent back for conversion."), "")
	}
	http.Redirect(w, r, s.url("/v/"+it.Slug), http.StatusSeeOther)
}

// handleUploadPage is the upload page (resumable uploads) and the conversion queue.
func (s *Server) handleUploadPage(w http.ResponseWriter, r *http.Request) {
	u, ok := s.requireUser(w, r)
	if !ok {
		return
	}
	_ = s.storage.EnsureDirs()
	queue, err := s.store.Queue(ownerScope(u))
	if err != nil {
		s.serverError(w, r, err)
		return
	}
	accept := "video/*"
	for _, e := range config.VideoExtensions {
		accept += ",." + e
	}
	cfg := map[string]any{
		"tusUrl":     s.url("/api/tus/"),
		"checkUrl":   s.url("/api/uploads/check"),
		"uploadUrl":  s.url("/api/uploads/"),
		"statusUrl":  s.url("/api/status"),
		"watchUrl":   s.url("/v/"),
		"chunkSize":  s.cfg.ChunkSize,
		"maxSize":    s.cfg.MaxUploadBytes,
		"extensions": config.VideoExtensions,
	}
	var firstLAN string
	if lan := s.lanURLs(); len(lan) > 0 {
		firstLAN = lan[0]
	}
	s.renderPage(w, r, http.StatusOK, "upload", layoutData{Section: "upload", Title: s.lang(r).T("Upload videos"), Page: map[string]any{
		"Queue": queue, "Config": cfg, "Accept": accept, "FirstLAN": firstLAN, "MaxSize": s.cfg.MaxUploadBytes, "Channel": u,
	}})
}

// handleShortcutHelp is the step-by-step guide to build the iPhone Shortcut.
func (s *Server) handleShortcutHelp(w http.ResponseWriter, r *http.Request) {
	u, ok := s.requireUser(w, r)
	if !ok {
		return
	}
	endpoint := s.baseURL(r) + "api/shortcut"
	if name := s.localName(); name != "" && s.cfg.PublicURL == "" {
		// the name doesn't change with the IP; plain HTTP because the Shortcuts app refuses
		// certificates that are not installed
		endpoint = "http://" + name + portSuffix(s.cfg.Addr, "80") + s.url("/api/shortcut")
	}
	// on the phone the address must be the computer's IP (not "localhost")
	if strings.Contains(endpoint, "//localhost") || strings.Contains(endpoint, "//127.0.0.1") || strings.Contains(endpoint, "//[::1]") {
		if lan := s.lanURLs(); len(lan) > 0 {
			endpoint = lan[0] + "api/shortcut"
		}
	}
	s.renderPage(w, r, http.StatusOK, "shortcut", layoutData{Section: "shortcut", Title: s.lang(r).T("iPhone Shortcut"), Page: map[string]any{
		"Endpoint": endpoint, "Key": u.UploadKey, "Channel": u,
	}})
}

// handleManifest is the web app manifest ("Add to Home Screen" on iPhone/Android).
func (s *Server) handleManifest(w http.ResponseWriter, r *http.Request) {
	l := s.lang(r)
	icon := func(name, size, purpose string) map[string]string {
		m := map[string]string{"src": s.url("/static/img/" + name), "sizes": size, "type": "image/png"}
		if purpose != "" {
			m["purpose"] = purpose
		}
		return m
	}
	w.Header().Set("Content-Type", "application/manifest+json")
	writeJSONBody(w, map[string]any{
		"name":             s.cfg.Name,
		"short_name":       s.cfg.Name,
		"description":      l.T("Your videos, on your home network."),
		"lang":             l.Code,
		"start_url":        s.cfg.BasePath,
		"scope":            s.cfg.BasePath,
		"display":          "standalone",
		"background_color": "#0f0f0f",
		"theme_color":      "#0f0f0f",
		"icons": []map[string]string{
			icon("icon-192.png", "192x192", ""),
			icon("icon-512.png", "512x512", ""),
			icon("icon-maskable-512.png", "512x512", "maskable"),
		},
	})
}
