package server

import (
	"errors"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/gabrielsouto/localtube/internal/live"
	"github.com/gabrielsouto/localtube/internal/media"
	"github.com/gabrielsouto/localtube/internal/store"
)

// Live broadcasts from the phone's browser:
//
//  1. GET  /live                    camera preview. Browsers only allow the camera on HTTPS, so on the
//     HTTP address the page explains how to continue on the HTTPS one.
//  2. POST /api/live {title}        creates the broadcast; it shows up for everyone.
//  3. POST /api/live/{slug}/data    what the phone recorded, about once a second (?part=1&offset=0).
//  4. POST /api/live/{slug}/end     the recording becomes a video at the same link.
//
// Viewers play HLS from /live/{slug}/index.m3u8 and ask for the status every few seconds.

const maxLivePiece = 64 << 20

// PublicHost is the host name of the address configured for phones ("" if none).
func (s *Server) PublicHost() string {
	u, err := url.Parse(s.cfg.PublicURL)
	if err != nil {
		return ""
	}
	return u.Hostname()
}

// secureLiveURL is the broadcast page on the HTTPS address ("" when it is off).
func (s *Server) secureLiveURL(r *http.Request) string {
	if s.ca == nil {
		return ""
	}
	host := r.Host
	if h, _, err := net.SplitHostPort(host); err == nil {
		host = h
	}
	_, port, err := net.SplitHostPort(s.cfg.HTTPSAddr)
	if err != nil {
		return ""
	}
	return "https://" + net.JoinHostPort(strings.Trim(host, "[]"), port) + s.url("/live")
}

// handleLivePage is the page to broadcast from the phone.
func (s *Server) handleLivePage(w http.ResponseWriter, r *http.Request) {
	u, ok := s.requireUser(w, r)
	if !ok {
		return
	}
	cfg := map[string]any{
		"apiUrl":   s.url("/api/live"),
		"watchUrl": s.url("/v/"),
		"active":   nil,
	}
	// the page was reloaded (or closed) in the middle of a broadcast: offer to continue
	if sess := s.lives.OfUser(u.ID); sess != nil {
		if it, err := s.store.ByID(sess.ItemID()); err == nil && it.IsLive() {
			cfg["active"] = map[string]any{"slug": it.Slug, "title": title(s.lang(r), it), "part": sess.NextPart(), "started": it.DisplayDate().UnixMilli()}
		}
	}
	s.renderPage(w, r, http.StatusOK, "live", layoutData{Section: "live", Title: s.lang(r).T("Go live"), Page: map[string]any{
		"Config": cfg, "Channel": u, "SecureURL": s.secureLiveURL(r), "HasCertificate": s.ca != nil,
	}})
}

// handleCertificate downloads the local certificate authority, to install on the phone.
func (s *Server) handleCertificate(w http.ResponseWriter, r *http.Request) {
	if s.ca == nil {
		s.notFound(w, r, "Not found.")
		return
	}
	w.Header().Set("Content-Type", "application/x-x509-ca-cert")
	w.Header().Set("Content-Disposition", `attachment; filename="localtube.crt"`)
	w.Write(s.ca.Certificate())
}

// handleLiveStart creates a broadcast.
func (s *Server) handleLiveStart(w http.ResponseWriter, r *http.Request) {
	u, ok := s.requireUser(w, r)
	if !ok {
		return
	}
	l := s.lang(r)
	t := strings.TrimSpace(r.PostFormValue("title"))
	fail := func(status int, msg string) { writeJSON(w, status, map[string]any{"error": msg}) }
	if utf8.RuneCountInString(t) > 255 {
		fail(http.StatusBadRequest, l.T("Title too long."))
		return
	}
	if err := s.tr.CheckBinaries(); err != nil {
		fail(http.StatusServiceUnavailable, l.T("FFmpeg is not installed on the computer."))
		return
	}
	if !s.checkSpace(1 << 30) {
		fail(http.StatusInsufficientStorage, l.T("There is not enough disk space on the computer for a live."))
		return
	}
	if sess := s.lives.OfUser(u.ID); sess != nil {
		s.lives.End(sess.ItemID()) // one broadcast at a time for each channel
	}
	if t == "" {
		t = l.T("Live from %s", l.Date(s.store.Now(), true))
	}
	it, err := s.lives.Create(u.ID, t)
	if err != nil {
		s.serverError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"slug": it.Slug, "title": t, "part": 1, "started": it.DisplayDate().UnixMilli()})
}

// ownLive finds the broadcast in the URL, only for whoever may control it.
func (s *Server) ownLive(w http.ResponseWriter, r *http.Request) (*store.Item, *live.Session, bool) {
	it, ok := s.requireEditor(w, r)
	if !ok {
		return nil, nil, false
	}
	sess := s.lives.Get(it.ID)
	if sess == nil || !it.IsLive() {
		writeJSON(w, http.StatusGone, map[string]any{"error": s.lang(r).T("This live has ended.")})
		return nil, nil, false
	}
	return it, sess, true
}

// handleLiveData receives a piece of the recording.
func (s *Server) handleLiveData(w http.ResponseWriter, r *http.Request) {
	_, sess, ok := s.ownLive(w, r)
	if !ok {
		return
	}
	part, err1 := strconv.Atoi(r.URL.Query().Get("part"))
	offset, err2 := strconv.ParseInt(r.URL.Query().Get("offset"), 10, 64)
	if err1 != nil || err2 != nil || part < 1 || part > 999999 || offset < 0 {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "bad part or offset"})
		return
	}
	// read it all first: a piece cut by the Wi-Fi is not stored
	data, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxLivePiece))
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "incomplete piece"})
		return
	}
	switch err := sess.Write(part, offset, data); {
	case err == nil:
		writeJSON(w, http.StatusOK, map[string]any{"viewers": sess.Status().Viewers})
	case errors.Is(err, live.ErrEnded):
		writeJSON(w, http.StatusGone, map[string]any{"error": s.lang(r).T("This live has ended.")})
	case errors.Is(err, live.ErrPart):
		writeJSON(w, http.StatusConflict, map[string]any{"part": sess.NextPart()})
	default:
		s.serverError(w, r, err)
	}
}

// handleLiveStop ends the broadcast from the phone.
func (s *Server) handleLiveStop(w http.ResponseWriter, r *http.Request) {
	it, _, ok := s.ownLive(w, r)
	if !ok {
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"recorded": s.lives.End(it.ID)})
}

// handleEndLive ends the broadcast from the video page (its owner or an administrator).
func (s *Server) handleEndLive(w http.ResponseWriter, r *http.Request) {
	it, ok := s.requireEditor(w, r)
	if !ok {
		return
	}
	if it.IsLive() && !s.lives.End(it.ID) {
		s.setFlash(w, "success", s.lang(r).T("The live ended before anything was recorded."), "")
		http.Redirect(w, r, s.url("/"), http.StatusSeeOther)
		return
	}
	http.Redirect(w, r, s.url("/v/"+it.Slug), http.StatusSeeOther)
}

// handleLiveStatus tells players how the broadcast is going, and counts who is watching.
func (s *Server) handleLiveStatus(w http.ResponseWriter, r *http.Request) {
	it, ok := s.visibleItem(w, r)
	if !ok {
		return
	}
	sess := s.lives.Get(it.ID)
	if !it.IsLive() || sess == nil {
		writeJSON(w, http.StatusOK, map[string]any{"live": false})
		return
	}
	if v := r.URL.Query().Get("viewer"); v != "" && len(v) <= 40 {
		sess.Watching(v)
	}
	st := sess.Status()
	writeJSON(w, http.StatusOK, map[string]any{"live": true, "ready": st.Ready, "waiting": st.Waiting, "viewers": st.Viewers})
}

var livePieceRe = regexp.MustCompile(`^s\d{6,}\.ts$`)

// handleLiveFile serves the HLS playlist and its pieces.
func (s *Server) handleLiveFile(w http.ResponseWriter, r *http.Request) {
	it, ok := s.visibleItem(w, r)
	if !ok {
		return
	}
	file := r.PathValue("file")
	path := filepath.Join(s.lives.Dir(it.Slug), file)
	switch {
	case file == media.LivePlaylist:
		// FFmpeg replaces the playlist every second; on Windows it is missing for an instant.
		// It is read at once so it is never held open while FFmpeg replaces it.
		b, err := os.ReadFile(path)
		for i := 0; err != nil && i < 4; i++ {
			time.Sleep(25 * time.Millisecond)
			b, err = os.ReadFile(path)
		}
		if err != nil {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "application/vnd.apple.mpegurl")
		w.Header().Set("Cache-Control", "no-store")
		w.Write(b)
	case livePieceRe.MatchString(file):
		w.Header().Set("Content-Type", "video/mp2t")
		w.Header().Set("Cache-Control", "private, max-age=120")
		http.ServeFile(w, r, path)
	default:
		http.NotFound(w, r)
	}
}

// handleLiveComments refreshes the list of comments during a broadcast (HTMX).
func (s *Server) handleLiveComments(w http.ResponseWriter, r *http.Request) {
	it, ok := s.visibleItem(w, r)
	if !ok {
		return
	}
	sec, err := s.commentsSection(r, it)
	if err != nil {
		s.serverError(w, r, err)
		return
	}
	if r.URL.Query().Get("view") == "overlay" {
		// over the camera: only the newest ones, the last at the bottom
		sec.Comments = sec.Comments[:min(4, len(sec.Comments))]
		slices.Reverse(sec.Comments)
		s.renderPartial(w, r, "comments_overlay", sec)
		return
	}
	s.renderPartial(w, r, "comments_update", sec)
}
