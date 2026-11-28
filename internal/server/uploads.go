package server

import (
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/tus/tusd/v2/pkg/filestore"
	tusd "github.com/tus/tusd/v2/pkg/handler"
	"github.com/tus/tusd/v2/pkg/memorylocker"
	xslog "golang.org/x/exp/slog"

	"github.com/gabrielsouto/localtube/internal/config"
	"github.com/gabrielsouto/localtube/internal/i18n"
	"github.com/gabrielsouto/localtube/internal/media"
	"github.com/gabrielsouto/localtube/internal/store"
)

// Browser uploads use the tus protocol (https://tus.io) and are resumable:
//
//  1. POST /api/uploads/check  {filename, size, force} -> duplicate? started before? fits on disk?
//  2. tus at /api/tus/          create (POST), find where to continue (HEAD), send parts (PATCH);
//     DELETE cancels and removes what arrived.
//  3. GET  /api/uploads/{id}    after the last byte: which video was created.
//
// If the Wi-Fi drops or the phone screen locks, the upload continues from the last byte received.
// When the last part arrives, the file becomes a library item and is queued for conversion.

func (s *Server) newTusHandler() (*tusd.Handler, error) {
	fstore := filestore.New(s.storage.IncomingDir())
	composer := tusd.NewStoreComposer()
	fstore.UseIn(composer)
	// MemoryLocker asks an old connection to let go of the upload when a new one arrives: on
	// iPhones a connection can hang forever after Safari goes to the background.
	memorylocker.New().UseIn(composer)

	logger := xslog.New(xslog.NewTextHandler(os.Stderr, &xslog.HandlerOptions{Level: xslog.LevelWarn}))
	h, err := tusd.NewHandler(tusd.Config{
		BasePath:                  s.cfg.BasePath + "api/tus/",
		StoreComposer:             composer,
		MaxSize:                   s.cfg.MaxUploadBytes,
		DisableDownload:           true,
		DisableConcatenation:      true,
		Cors:                      &tusd.CorsConfig{Disable: true},
		NotifyTerminatedUploads:   true,
		PreUploadCreateCallback:   s.tusPreCreate,
		PreFinishResponseCallback: s.tusPreFinish,
		Logger:                    logger,
	})
	if err != nil {
		return nil, err
	}
	go func() {
		for ev := range h.TerminatedUploads {
			if err := s.store.DeleteUpload(ev.Upload.ID); err != nil {
				s.log.Error("cancel upload", "id", ev.Upload.ID, "err", err)
			}
		}
	}()
	return h, nil
}

// checkSpace checks that the original, the converted copy (estimated at up to 50% of the
// original) and the configured reserve fit on the disk.
func (s *Server) checkSpace(needed int64) bool {
	free, _, err := s.storage.DiskSpace()
	if err != nil {
		return true
	}
	return free-needed*3/2 >= s.cfg.ReserveBytes
}

// checkFile validates an incoming file; it returns an HTTP status and a message on failure.
func (s *Server) checkFile(l *i18n.Lang, name string, size int64) (int, string) {
	switch {
	case name == "" || size <= 0:
		return http.StatusBadRequest, l.T("Invalid file.")
	case !media.IsVideoName(name, config.VideoExtensions):
		return http.StatusUnsupportedMediaType, l.T("%q does not look like a video.", name)
	case s.cfg.MaxUploadBytes > 0 && size > s.cfg.MaxUploadBytes:
		return http.StatusRequestEntityTooLarge, l.T("This video is larger than the limit of %s.", l.Bytes(s.cfg.MaxUploadBytes))
	case !s.checkSpace(size):
		return http.StatusInsufficientStorage, l.T("There is not enough disk space on the computer for this video.")
	}
	return 0, ""
}

func (s *Server) langFromHeader(h http.Header) *i18n.Lang {
	if s.fixedLang != nil {
		return s.fixedLang
	}
	return i18n.FromAcceptLanguage(h.Get("Accept-Language"), i18n.English)
}

// tusAuth lets only signed-in accounts upload, and each one touch only its own uploads.
func (s *Server) tusAuth(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		u := currentUser(r)
		if u == nil {
			writeText(w, http.StatusUnauthorized, s.lang(r).T("Sign in to continue."))
			return
		}
		id := strings.Trim(strings.TrimPrefix(r.URL.Path, "/api/tus/"), "/")
		if id != "" {
			up, err := s.store.GetUpload(id)
			if err == nil && up.UserID != u.ID && !u.IsAdmin {
				writeText(w, http.StatusForbidden, s.lang(r).T("This upload belongs to another channel."))
				return
			}
		}
		next.ServeHTTP(w, r)
	})
}

func (s *Server) tusPreCreate(ev tusd.HookEvent) (tusd.HTTPResponse, tusd.FileInfoChanges, error) {
	l := s.langFromHeader(ev.HTTPRequest.Header)
	u, _ := ev.Context.Value(userKey).(*store.User)
	if u == nil {
		return tusd.HTTPResponse{}, tusd.FileInfoChanges{}, tusd.NewError("ERR_LOGIN", l.T("Sign in to continue."), http.StatusUnauthorized)
	}
	name := media.CleanName(ev.Upload.MetaData["filename"], 255)
	size := ev.Upload.Size
	if ev.Upload.SizeIsDeferred {
		size = 0
	}
	if status, msg := s.checkFile(l, name, size); status != 0 {
		return tusd.HTTPResponse{}, tusd.FileInfoChanges{}, tusd.NewError("ERR_REJECTED", msg, status)
	}
	mime := ev.Upload.MetaData["filetype"]
	if len(mime) > 100 {
		mime = mime[:100]
	}
	id := uuid.NewString()
	if err := s.store.CreateUpload(id, name, size, mime, u.ID); err != nil {
		return tusd.HTTPResponse{}, tusd.FileInfoChanges{}, err
	}
	return tusd.HTTPResponse{}, tusd.FileInfoChanges{ID: id, MetaData: tusd.MetaData{"filename": name, "filetype": mime}}, nil
}

// tusPreFinish runs when the last byte arrives: the file becomes a library item.
func (s *Server) tusPreFinish(ev tusd.HookEvent) (tusd.HTTPResponse, error) {
	id := ev.Upload.ID
	up, err := s.store.GetUpload(id)
	if err != nil {
		return tusd.HTTPResponse{}, fmt.Errorf("upload %s: %w", id, err)
	}
	it, err := s.lib.AddFile(ev.Upload.Storage["Path"], up.Filename, true, up.UserID)
	if err != nil {
		return tusd.HTTPResponse{}, tusd.NewError("ERR_SAVE", err.Error(), http.StatusInternalServerError)
	}
	os.Remove(ev.Upload.Storage["InfoPath"])
	if err := s.store.CompleteUpload(id, it.ID); err != nil {
		s.log.Error("finish upload", "id", id, "err", err)
	}
	s.log.Info("upload finished", "file", up.Filename, "slug", it.Slug, "size", i18n.English.Bytes(up.Size))
	return tusd.HTTPResponse{Header: tusd.HTTPHeader{"X-LocalTube-Item": it.Slug}}, nil
}

func (s *Server) incomingPath(id string) string {
	return filepath.Join(s.storage.IncomingDir(), filepath.Base(id))
}

// handleUploadCheck runs before every upload.
func (s *Server) handleUploadCheck(w http.ResponseWriter, r *http.Request) {
	l := s.lang(r)
	u, ok := s.requireUser(w, r)
	if !ok {
		return
	}
	var req struct {
		Filename string `json:"filename"`
		Size     int64  `json:"size"`
		Force    bool   `json:"force"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 64*1024)).Decode(&req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": l.T("Invalid file.")})
		return
	}
	name := media.CleanName(req.Filename, 255)

	// Same file (name and size) already in the library? Avoids duplicates by accident.
	if !req.Force && name != "" && req.Size > 0 {
		dup, err := s.store.FindDuplicate(name, req.Size, u.ID)
		if err != nil {
			s.serverError(w, r, err)
			return
		}
		if dup != nil {
			writeJSON(w, http.StatusOK, map[string]any{"duplicate": true, "item": map[string]any{
				"slug": dup.Slug, "title": title(l, dup), "status": dup.Status,
			}})
			return
		}
	}

	// Started before (on this or another device)? Continue where it stopped.
	resp := map[string]any{"filename": name}
	var received int64
	if up, err := s.store.FindResumable(name, req.Size, u.ID); err != nil {
		s.serverError(w, r, err)
		return
	} else if up != nil {
		st, err1 := os.Stat(s.incomingPath(up.ID))
		_, err2 := os.Stat(s.incomingPath(up.ID) + ".info")
		if err1 == nil && err2 == nil {
			received = st.Size()
			resp["resumeUrl"] = s.url("/api/tus/" + up.ID)
			_ = s.store.TouchUpload(up.ID)
		} else {
			_ = s.store.DeleteUpload(up.ID)
		}
	}
	if status, msg := s.checkFile(l, name, req.Size); status != 0 && status != http.StatusInsufficientStorage {
		writeJSON(w, status, map[string]any{"error": msg})
		return
	}
	if !s.checkSpace(req.Size - received) {
		writeJSON(w, http.StatusInsufficientStorage, map[string]any{"error": l.T("There is not enough disk space on the computer for this video.")})
		return
	}
	writeJSON(w, http.StatusOK, resp)
}

// handleUploadStatus tells whether an upload finished and which video it became.
func (s *Server) handleUploadStatus(w http.ResponseWriter, r *http.Request) {
	l := s.lang(r)
	u, ok := s.requireUser(w, r)
	if !ok {
		return
	}
	up, err := s.store.GetUpload(r.PathValue("id"))
	if err == nil && up.UserID != u.ID && !u.IsAdmin {
		err = store.ErrNotFound
	}
	if errors.Is(err, store.ErrNotFound) {
		writeJSON(w, http.StatusNotFound, map[string]any{"error": l.T("Upload not found.")})
		return
	}
	if err != nil {
		s.serverError(w, r, err)
		return
	}
	if up.Completed == nil {
		var received int64
		if st, err := os.Stat(s.incomingPath(up.ID)); err == nil {
			received = st.Size()
		}
		writeJSON(w, http.StatusOK, map[string]any{"done": false, "received": received, "size": up.Size})
		return
	}
	resp := map[string]any{"done": true, "received": up.Size, "item": nil}
	if it, err := s.store.ByID(up.MediaItemID); err == nil {
		resp["item"] = map[string]any{"slug": it.Slug, "title": title(l, it), "url": s.url("/v/" + it.Slug)}
	}
	writeJSON(w, http.StatusOK, resp)
}

// handleShortcut receives a whole video from the iOS Shortcut (PUT with the file as the body).
// The file goes straight to disk, without passing through memory. The answer is plain text,
// which the Shortcut shows in a notification. The key says which channel receives the video.
func (s *Server) handleShortcut(w http.ResponseWriter, r *http.Request) {
	l := s.lang(r)
	key := strings.TrimSpace(r.Header.Get("X-LocalTube-Key"))
	var ownerID int64
	if owner, err := s.store.UserByUploadKey(key); err == nil {
		ownerID = owner.ID
	} else if key != "" && s.shortcutKey != "" && subtle.ConstantTimeCompare([]byte(key), []byte(s.shortcutKey)) == 1 {
		// old shared key: the first administrator's channel (or no channel yet)
		if admin, err := s.store.FirstAdmin(); err == nil && admin != nil {
			ownerID = admin.ID
		}
	} else {
		writeText(w, http.StatusForbidden, "LocalTube: "+l.T("invalid key. Check the X-LocalTube-Key header in the Shortcut."))
		return
	}
	if r.Method != http.MethodPut {
		writeText(w, http.StatusMethodNotAllowed, "LocalTube: "+l.T(`in the Shortcut, choose the PUT method in "Get Contents of URL".`))
		return
	}

	rawName := r.Header.Get("X-Filename")
	if rawName == "" {
		rawName = r.URL.Query().Get("name")
	}
	if dec, err := url.PathUnescape(rawName); err == nil {
		rawName = dec
	}
	name := media.CleanName(rawName, 200)
	length := r.ContentLength

	if err := s.storage.EnsureDirs(); err != nil {
		writeText(w, http.StatusInternalServerError, "LocalTube: "+err.Error())
		return
	}
	if s.cfg.MaxUploadBytes > 0 {
		if length > s.cfg.MaxUploadBytes {
			writeText(w, http.StatusRequestEntityTooLarge, "LocalTube: "+l.T("This video is larger than the limit of %s.", l.Bytes(s.cfg.MaxUploadBytes)))
			return
		}
		r.Body = http.MaxBytesReader(w, r.Body, s.cfg.MaxUploadBytes)
	}
	if length > 0 && !s.checkSpace(length) {
		writeText(w, http.StatusInsufficientStorage, "LocalTube: "+l.T("There is not enough disk space on the computer for this video."))
		return
	}

	tmp := filepath.Join(s.storage.IncomingDir(), "shortcut-"+uuid.NewString()+".part")
	out, err := os.Create(tmp)
	if err != nil {
		writeText(w, http.StatusInternalServerError, "LocalTube: "+l.T("could not save the file."))
		return
	}
	size, copyErr := io.Copy(out, r.Body)
	closeErr := out.Close()
	fail := func(status int, msg string) {
		os.Remove(tmp)
		writeText(w, status, "LocalTube: "+msg)
	}
	var tooBig *http.MaxBytesError
	switch {
	case errors.As(copyErr, &tooBig):
		fail(http.StatusRequestEntityTooLarge, l.T("This video is larger than the limit of %s.", l.Bytes(s.cfg.MaxUploadBytes)))
		return
	case size == 0:
		fail(http.StatusBadRequest, l.T(`no file arrived. In the Shortcut, the Request Body must be "File".`))
		return
	case copyErr != nil || closeErr != nil || (length > 0 && size < length):
		fail(http.StatusBadRequest, l.T("the upload stopped before the end. Try again."))
		return
	}

	ext := media.DetectExtension(tmp)
	if ext == "" {
		fail(http.StatusUnsupportedMediaType, l.T("the file received does not look like a video."))
		return
	}
	if name == "" || !media.IsVideoName(name, config.VideoExtensions) {
		if name == "" {
			name = "Video"
		}
		name += "." + ext
	}

	if dup, err := s.store.FindDuplicate(name, size, ownerID); err == nil && dup != nil {
		os.Remove(tmp)
		writeText(w, http.StatusOK, "LocalTube: "+l.T("%s was already in the library.", name))
		return
	}
	if _, err := s.lib.AddFile(tmp, name, true, ownerID); err != nil {
		fail(http.StatusInternalServerError, err.Error())
		return
	}
	s.log.Info("received from the Shortcut", "file", name, "size", i18n.English.Bytes(size))
	writeText(w, http.StatusOK, l.T("Sent to LocalTube: %s (%s)", name, l.Bytes(size)))
}

// cleanupUploads removes uploads abandoned for a while (and the parts left on disk).
func (s *Server) cleanupUploads() {
	stale, err := s.store.StaleUploads(time.Now().Add(-s.cfg.StaleUploads))
	if err != nil {
		s.log.Error("upload cleanup", "err", err)
		return
	}
	for _, up := range stale {
		if up.Completed == nil {
			os.Remove(s.incomingPath(up.ID))
			os.Remove(s.incomingPath(up.ID) + ".info")
		}
		_ = s.store.DeleteUpload(up.ID)
	}
	// leftovers: interrupted Shortcut uploads and files without a record
	entries, _ := os.ReadDir(s.storage.IncomingDir())
	for _, e := range entries {
		info, err := e.Info()
		if err != nil || e.IsDir() {
			continue
		}
		age := time.Since(info.ModTime())
		id := strings.TrimSuffix(e.Name(), ".info")
		switch {
		case strings.HasPrefix(e.Name(), "shortcut-") && age > 24*time.Hour:
			os.Remove(filepath.Join(s.storage.IncomingDir(), e.Name()))
		case age > s.cfg.StaleUploads:
			if _, err := s.store.GetUpload(id); errors.Is(err, store.ErrNotFound) {
				os.Remove(filepath.Join(s.storage.IncomingDir(), e.Name()))
			}
		}
	}
}

// handleStatus returns the progress of items being converted (used by the upload page).
func (s *Server) handleStatus(w http.ResponseWriter, r *http.Request) {
	l := s.lang(r)
	var slugs []string
	for _, v := range strings.Split(r.URL.Query().Get("slugs"), ",") {
		if v = strings.TrimSpace(v); v != "" && len(slugs) < 100 {
			slugs = append(slugs, v)
		}
	}
	items, err := s.store.BySlugs(slugs)
	if err != nil {
		s.serverError(w, r, err)
		return
	}
	rows := make([]map[string]any, 0, len(items))
	for _, it := range items {
		rows = append(rows, map[string]any{
			"slug": it.Slug, "status": it.Status, "progress": it.Progress, "text": statusText(l, it), "title": title(l, it),
		})
	}
	pending, _ := s.store.CountPending()
	if pending > 0 {
		s.worker.Wake()
	}
	writeJSON(w, http.StatusOK, map[string]any{"items": rows, "pending": pending, "worker": s.worker.Busy()})
}

// handleViewed counts a view.
func (s *Server) handleViewed(w http.ResponseWriter, r *http.Request) {
	it, ok := s.item(w, r)
	if !ok {
		return
	}
	n, err := s.store.IncViews(it.ID)
	if err != nil {
		s.serverError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"views": n})
}

var mediaTypes = map[string]string{
	".mp4": "video/mp4", ".m4v": "video/mp4", ".mov": "video/quicktime", ".mkv": "video/x-matroska",
	".webm": "video/webm", ".avi": "video/x-msvideo", ".3gp": "video/3gpp", ".mts": "video/mp2t",
	".m2ts": "video/mp2t", ".wmv": "video/x-ms-wmv", ".mpg": "video/mpeg", ".mpeg": "video/mpeg",
	".jpg": "image/jpeg",
}

// handleMedia serves videos and thumbnails with Range support (seeking in the player).
func (s *Server) handleMedia(w http.ResponseWriter, r *http.Request) {
	dir, file := r.PathValue("dir"), r.PathValue("file")
	if (dir != media.Originals && dir != media.Web && dir != media.Thumbs && dir != media.Channels) || strings.HasPrefix(file, ".") || strings.HasSuffix(file, ".part") {
		http.NotFound(w, r)
		return
	}
	p, err := s.storage.Path(dir + "/" + file)
	if err != nil {
		http.NotFound(w, r)
		return
	}
	f, err := os.Open(p)
	if err != nil {
		http.NotFound(w, r)
		return
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil || st.IsDir() {
		http.NotFound(w, r)
		return
	}
	if ct, ok := mediaTypes[strings.ToLower(filepath.Ext(file))]; ok {
		w.Header().Set("Content-Type", ct)
	}
	if (dir == media.Thumbs || dir == media.Channels) && r.URL.Query().Get("v") != "" {
		w.Header().Set("Cache-Control", "public, max-age=31536000, immutable")
	} else {
		w.Header().Set("Cache-Control", "no-cache")
	}
	if name := r.URL.Query().Get("download"); name != "" {
		w.Header().Set("Content-Disposition", "attachment; filename*=UTF-8''"+url.PathEscape(media.CleanName(name, 200)))
	}
	http.ServeContent(w, r, file, st.ModTime(), f)
}

// staticHandler serves the CSS, JavaScript and images embedded in the program.
func (s *Server) staticHandler() http.Handler {
	files := http.StripPrefix("/static/", http.FileServerFS(mustSub(s.web, "static")))
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/") {
			http.NotFound(w, r)
			return
		}
		if r.URL.Query().Get("v") != "" && !s.cfg.Dev {
			w.Header().Set("Cache-Control", "public, max-age=31536000, immutable")
		} else {
			w.Header().Set("Cache-Control", "no-cache")
		}
		files.ServeHTTP(w, r)
	})
}

func writeJSONBody(w http.ResponseWriter, v any) {
	enc := json.NewEncoder(w)
	enc.SetEscapeHTML(false)
	enc.SetIndent("", "  ")
	enc.Encode(v)
}

func mustSub(fsys fs.FS, dir string) fs.FS {
	sub, err := fs.Sub(fsys, dir)
	if err != nil {
		panic(err)
	}
	return sub
}
