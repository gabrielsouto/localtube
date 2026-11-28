package server

import (
	"context"
	"errors"
	"io"
	"mime/multipart"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/google/uuid"

	"github.com/gabrielsouto/localtube/internal/media"
	"github.com/gabrielsouto/localtube/internal/store"
)

// channelPage is a channel: banner, picture, name, description and its videos.
type channelPage struct {
	Channel *store.User
	Count   int
	IsOwner bool
	homePage
}

// handleChannel shows a channel (/c/{handle}).
func (s *Server) handleChannel(w http.ResponseWriter, r *http.Request) {
	l := s.lang(r)
	ch, err := s.store.UserByHandle(r.PathValue("handle"))
	if errors.Is(err, store.ErrNotFound) {
		s.notFound(w, r, l.T("Channel not found."))
		return
	}
	if err != nil {
		s.serverError(w, r, err)
		return
	}
	pageNum, _ := strconv.Atoi(r.URL.Query().Get("page"))
	pageNum = max(pageNum, 1)
	per := s.cfg.PageSize
	items, err := s.store.List(store.ListFilter{UserID: ch.ID, Limit: per + 1, Offset: (pageNum - 1) * per})
	if err != nil {
		s.serverError(w, r, err)
		return
	}
	p := channelPage{Channel: ch}
	p.Solo = true
	if len(items) > per {
		items = items[:per]
		p.NextURL = s.url("/c/"+ch.Handle) + "?" + url.Values{"page": {strconv.Itoa(pageNum + 1)}}.Encode()
	}
	p.Items = items
	if r.Header.Get("HX-Request") != "" && pageNum > 1 {
		s.renderPartial(w, r, "home_more", p.homePage)
		return
	}
	if p.Count, err = s.store.CountVideos(ch.ID); err != nil {
		s.serverError(w, r, err)
		return
	}
	me := currentUser(r)
	p.IsOwner = me != nil && me.ID == ch.ID
	p.IsEmpty = len(items) == 0 && pageNum == 1
	section := "channel"
	if p.IsOwner {
		section = "mychannel"
	}
	s.renderPage(w, r, http.StatusOK, "channel", layoutData{Section: section, Title: ch.Name, Page: p})
}

// handleChannels lists every channel.
func (s *Server) handleChannels(w http.ResponseWriter, r *http.Request) {
	users, err := s.store.Users()
	if err != nil {
		s.serverError(w, r, err)
		return
	}
	s.renderPage(w, r, http.StatusOK, "channels", layoutData{Section: "channels", Title: s.lang(r).T("Channels"), Page: map[string]any{
		"Channels": users, "CanSignUp": s.canSignUp() && currentUser(r) == nil,
	}})
}

// handleSettings shows the channel settings (name, @handle, description, pictures, password).
func (s *Server) handleSettings(w http.ResponseWriter, r *http.Request) {
	u, ok := s.requireUser(w, r)
	if !ok {
		return
	}
	s.renderPage(w, r, http.StatusOK, "settings", layoutData{Section: "settings", Title: s.lang(r).T("Customize channel"), Page: map[string]any{
		"Channel": u,
	}})
}

const maxPictureBytes = 30 << 20

// handleSaveChannel saves the channel settings, including new pictures.
func (s *Server) handleSaveChannel(w http.ResponseWriter, r *http.Request) {
	u, ok := s.requireUser(w, r)
	if !ok {
		return
	}
	l := s.lang(r)
	r.Body = http.MaxBytesReader(w, r.Body, 2*maxPictureBytes+1<<20)
	fail := func(msg string) {
		s.setFlash(w, "error", msg, "")
		http.Redirect(w, r, s.url("/settings"), http.StatusSeeOther)
	}
	if err := r.ParseMultipartForm(1 << 20); err != nil {
		fail(l.T("The pictures are too big (up to %s each).", l.Bytes(maxPictureBytes)))
		return
	}
	defer r.MultipartForm.RemoveAll()

	name := strings.Join(strings.Fields(r.FormValue("name")), " ")
	handle := strings.ToLower(strings.TrimPrefix(strings.TrimSpace(r.FormValue("handle")), "@"))
	bio := strings.TrimSpace(strings.ReplaceAll(r.FormValue("bio"), "\r\n", "\n"))
	if msg := checkName(l, name); msg != "" {
		fail(msg)
		return
	}
	if msg := checkHandle(l, handle); msg != "" {
		fail(msg)
		return
	}
	if utf8.RuneCountInString(bio) > 1000 {
		fail(l.T("The description can have up to %d characters.", 1000))
		return
	}
	fields := store.Fields{"name": name, "handle": handle, "bio": bio}
	var oldFiles, newFiles []string

	for _, pic := range []struct {
		field, column, old string
		w, h               int
	}{
		{"avatar", "avatar_file", u.AvatarFile, 400, 400},
		{"banner", "banner_file", u.BannerFile, 2048, 340},
	} {
		if r.FormValue("remove_"+pic.field) != "" && pic.old != "" {
			fields[pic.column] = ""
			oldFiles = append(oldFiles, pic.old)
			continue
		}
		file, hdr, err := r.FormFile(pic.field)
		if errors.Is(err, http.ErrMissingFile) {
			continue
		}
		if err != nil {
			fail(l.T("Could not read the picture."))
			return
		}
		rel, err := s.savePicture(r.Context(), file, hdr, u.ID, pic.field, pic.w, pic.h)
		file.Close()
		if err != nil {
			s.log.Warn("channel picture", "handle", u.Handle, "err", err)
			for _, f := range newFiles {
				_ = s.storage.Remove(f)
			}
			fail(l.T("Could not read the picture. Use a JPEG, PNG or HEIC photo."))
			return
		}
		fields[pic.column] = rel
		newFiles = append(newFiles, rel)
		if pic.old != "" {
			oldFiles = append(oldFiles, pic.old)
		}
	}

	err := s.store.UpdateUser(u.ID, fields)
	if errors.Is(err, store.ErrHandleTaken) {
		for _, f := range newFiles {
			_ = s.storage.Remove(f)
		}
		fail(l.T("@%s is already taken. Try another one.", handle))
		return
	}
	if err != nil {
		s.serverError(w, r, err)
		return
	}
	for _, f := range oldFiles {
		_ = s.storage.Remove(f)
	}
	s.setFlash(w, "success", l.T("Changes saved."), "")
	http.Redirect(w, r, s.url("/c/"+handle), http.StatusSeeOther)
}

// savePicture converts an uploaded picture to a JPEG of w×h in media/channels.
func (s *Server) savePicture(ctx context.Context, file multipart.File, hdr *multipart.FileHeader, userID int64, kind string, w, h int) (string, error) {
	if hdr.Size > maxPictureBytes {
		return "", errors.New("picture too big")
	}
	if err := s.storage.EnsureDirs(); err != nil {
		return "", err
	}
	ext := strings.ToLower(filepath.Ext(hdr.Filename))
	if len(ext) > 6 {
		ext = ""
	}
	tmp := filepath.Join(s.storage.IncomingDir(), "picture-"+uuid.NewString()+ext)
	out, err := os.Create(tmp)
	if err != nil {
		return "", err
	}
	_, err = io.Copy(out, io.LimitReader(file, maxPictureBytes))
	out.Close()
	defer os.Remove(tmp)
	if err != nil {
		return "", err
	}
	rel := media.Channels + "/" + strconv.FormatInt(userID, 10) + "-" + kind + "-" + store.NewKey(4) + ".jpg"
	ctx, cancel := context.WithTimeout(ctx, time.Minute)
	defer cancel()
	if err := s.tr.Picture(ctx, tmp, s.storage.MustPath(rel), w, h); err != nil {
		_ = s.storage.Remove(rel)
		return "", err
	}
	return rel, nil
}
