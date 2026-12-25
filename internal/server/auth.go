package server

import (
	"context"
	"crypto/pbkdf2"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/gabrielsouto/localtube/internal/i18n"
	"github.com/gabrielsouto/localtube/internal/store"
)

// Accounts and channels.
//
// Every account is a channel. People sign in with their @handle and a password; the browser
// keeps a random session token in a cookie and the database keeps only its SHA-256. Who may
// create channels is set by "signup" (open, or admin = only administrators); the first account
// is always an administrator and receives the videos uploaded before channels existed.
// "guest_access = false" asks visitors to sign in before watching.

const (
	sessionCookie = "lt_session"
	sessionTTL    = 365 * 24 * time.Hour

	pbkdf2Iter = 300_000
)

type ctxKey int

const userKey ctxKey = 1

// hashPassword makes "pbkdf2-sha256$iterations$salt$hash" (standard library only).
func hashPassword(pw string) (string, error) {
	salt := make([]byte, 16)
	if _, err := rand.Read(salt); err != nil {
		return "", err
	}
	key, err := pbkdf2.Key(sha256.New, pw, salt, pbkdf2Iter, 32)
	if err != nil {
		return "", err
	}
	enc := base64.RawStdEncoding
	return fmt.Sprintf("pbkdf2-sha256$%d$%s$%s", pbkdf2Iter, enc.EncodeToString(salt), enc.EncodeToString(key)), nil
}

func checkPassword(hash, pw string) bool {
	parts := strings.Split(hash, "$")
	if len(parts) != 4 || parts[0] != "pbkdf2-sha256" {
		return false
	}
	iter, err := strconv.Atoi(parts[1])
	if err != nil || iter < 1 {
		return false
	}
	enc := base64.RawStdEncoding
	salt, err1 := enc.DecodeString(parts[2])
	want, err2 := enc.DecodeString(parts[3])
	if err1 != nil || err2 != nil {
		return false
	}
	got, err := pbkdf2.Key(sha256.New, pw, salt, iter, len(want))
	return err == nil && subtle.ConstantTimeCompare(got, want) == 1
}

// dummyHash makes a failed sign-in with an unknown handle take as long as one with a wrong password.
var dummyHash, _ = hashPassword("localtube")

func tokenHash(token string) string {
	sum := sha256.Sum256([]byte(token))
	return hex.EncodeToString(sum[:])
}

// startSession signs the account in on this browser.
func (s *Server) startSession(w http.ResponseWriter, r *http.Request, u *store.User) error {
	token := store.NewKey(32)
	expires := s.store.Now().Add(sessionTTL)
	if err := s.store.CreateSession(tokenHash(token), u.ID, expires); err != nil {
		return err
	}
	http.SetCookie(w, &http.Cookie{
		Name: sessionCookie, Value: token, Path: s.cfg.BasePath, Expires: expires,
		HttpOnly: true, SameSite: http.SameSiteLaxMode,
		// Not Secure: the HTTP and HTTPS addresses share cookies (they differ only in the port), and
		// a Secure cookie would sign the person out of the HTTP one.
	})
	return nil
}

func (s *Server) sessionHash(r *http.Request) string {
	c, err := r.Cookie(sessionCookie)
	if err != nil || c.Value == "" {
		return ""
	}
	return tokenHash(c.Value)
}

// currentUser is the signed-in account (nil for visitors).
func currentUser(r *http.Request) *store.User {
	u, _ := r.Context().Value(userKey).(*store.User)
	return u
}

// publicPath is reachable without signing in even when guest access is off.
func publicPath(p string) bool {
	switch p {
	case "/login", "/signup", "/manifest.webmanifest", "/favicon.ico", "/api/shortcut":
		return true
	}
	return strings.HasPrefix(p, "/static/")
}

// withUser finds the signed-in account and, when guest access is off, sends visitors to sign in.
func (s *Server) withUser(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var u *store.User
		if h := s.sessionHash(r); h != "" {
			var err error
			u, err = s.store.SessionUser(h)
			if err != nil && !errors.Is(err, store.ErrNotFound) {
				s.serverError(w, r, err)
				return
			}
		}
		if u != nil {
			r = r.WithContext(context.WithValue(r.Context(), userKey, u))
		} else if !s.cfg.GuestAccess && !publicPath(r.URL.Path) {
			s.askToSignIn(w, r)
			return
		}
		next.ServeHTTP(w, r)
	})
}

// askToSignIn sends a visitor to the sign-in page (or answers 401 to the API).
func (s *Server) askToSignIn(w http.ResponseWriter, r *http.Request) {
	l := s.lang(r)
	if strings.HasPrefix(r.URL.Path, "/api/") || strings.HasPrefix(r.URL.Path, "/media/") {
		writeJSON(w, http.StatusUnauthorized, map[string]any{"error": l.T("Sign in to continue.")})
		return
	}
	next := r.URL.Path
	if r.Method != http.MethodGet {
		next = ""
		if ref := s.sameSiteReferer(r); ref != "" {
			next = ref
		}
	} else if r.URL.RawQuery != "" {
		next += "?" + r.URL.RawQuery
	}
	target := s.url("/login")
	if next != "" && next != "/" {
		target += "?" + url.Values{"next": {next}}.Encode()
	}
	if r.Header.Get("HX-Request") != "" {
		w.Header().Set("HX-Redirect", target)
		w.WriteHeader(http.StatusUnauthorized)
		return
	}
	http.Redirect(w, r, target, http.StatusSeeOther)
}

// requireUser returns the signed-in account or sends the visitor to sign in.
func (s *Server) requireUser(w http.ResponseWriter, r *http.Request) (*store.User, bool) {
	if u := currentUser(r); u != nil {
		return u, true
	}
	s.askToSignIn(w, r)
	return nil, false
}

// canEdit tells whether the account may change a video: its channel's owner or an administrator.
func canEdit(u *store.User, it *store.Item) bool {
	return u != nil && (u.IsAdmin || (it.UserID != 0 && it.UserID == u.ID))
}

// requireEditor is item() for actions that change a video.
func (s *Server) requireEditor(w http.ResponseWriter, r *http.Request) (*store.Item, bool) {
	u, ok := s.requireUser(w, r)
	if !ok {
		return nil, false
	}
	it, ok := s.item(w, r)
	if !ok {
		return nil, false
	}
	if !canEdit(u, it) {
		s.forbidden(w, r, s.lang(r).T("Only the channel owner can change this video."))
		return nil, false
	}
	return it, true
}

func (s *Server) forbidden(w http.ResponseWriter, r *http.Request, msg string) {
	if strings.HasPrefix(r.URL.Path, "/api/") || r.Header.Get("HX-Request") != "" {
		writeJSON(w, http.StatusForbidden, map[string]any{"error": msg})
		return
	}
	l := s.lang(r)
	s.renderPage(w, r, http.StatusForbidden, "error", layoutData{Title: l.T("Not allowed"), Page: map[string]any{
		"Heading": msg, "Text": l.T("Sign in with another account, or ask an administrator."),
	}})
}

// sameSiteReferer is the previous page's path inside this site ("" if none).
func (s *Server) sameSiteReferer(r *http.Request) string {
	ref := r.Referer()
	i := strings.Index(ref, "://")
	if i < 0 {
		return ""
	}
	host, p, _ := strings.Cut(ref[i+3:], "/")
	p = "/" + p
	if host != r.Host || !strings.HasPrefix(p, s.cfg.BasePath) {
		return ""
	}
	return "/" + strings.TrimPrefix(p, s.cfg.BasePath)
}

// safeNext keeps only paths inside the site for the "next" redirect after signing in.
func safeNext(next string) string {
	if !strings.HasPrefix(next, "/") || strings.HasPrefix(next, "//") || strings.HasPrefix(next, "/\\") ||
		strings.HasPrefix(next, "/login") || strings.HasPrefix(next, "/signup") {
		return "/"
	}
	return next
}

// canSignUp tells whether this visitor may create a channel on the sign-up page.
func (s *Server) canSignUp() bool {
	if s.cfg.Signup == "open" {
		return true
	}
	n, err := s.store.CountUsers()
	return err == nil && n == 0
}

var handleRe = regexp.MustCompile(`^[a-z0-9][a-z0-9._-]{2,29}$`)

// channelForm holds and checks the fields of a new channel.
type channelForm struct {
	Name, Handle, Password string
	Admin                  bool
	Error                  string
}

func (f *channelForm) read(r *http.Request) {
	f.Name = strings.Join(strings.Fields(r.PostFormValue("name")), " ")
	f.Handle = strings.ToLower(strings.TrimPrefix(strings.TrimSpace(r.PostFormValue("handle")), "@"))
	f.Password = r.PostFormValue("password")
	f.Admin = r.PostFormValue("admin") != ""
}

// checkName, checkHandle and checkPassword return an error message ("" when valid).
func checkName(l *i18n.Lang, name string) string {
	switch n := utf8.RuneCountInString(name); {
	case n == 0:
		return l.T("Give the channel a name.")
	case n > 60:
		return l.T("The channel name can have up to %d characters.", 60)
	}
	return ""
}

func checkHandle(l *i18n.Lang, handle string) string {
	if !handleRe.MatchString(handle) {
		return l.T("The @handle needs 3 to 30 characters: lowercase letters, numbers, dot, dash or underscore.")
	}
	return ""
}

func checkNewPassword(l *i18n.Lang, pw, again string) string {
	switch n := utf8.RuneCountInString(pw); {
	case n < 6:
		return l.T("The password needs at least %d characters.", 6)
	case n > 200:
		return l.T("Password too long.")
	case pw != again:
		return l.T("The passwords don't match.")
	}
	return ""
}

func (f *channelForm) validate(l *i18n.Lang, again string) bool {
	for _, msg := range []string{checkName(l, f.Name), checkHandle(l, f.Handle), checkNewPassword(l, f.Password, again)} {
		if msg != "" {
			f.Error = msg
			return false
		}
	}
	return true
}

// createChannel saves the account from a valid form.
func (s *Server) createChannel(l *i18n.Lang, f *channelForm) (*store.User, int64, bool, error) {
	hash, err := hashPassword(f.Password)
	if err != nil {
		return nil, 0, false, err
	}
	u := &store.User{Handle: f.Handle, Name: f.Name, PasswordHash: hash, IsAdmin: f.Admin}
	claimed, err := s.store.CreateUser(u)
	if errors.Is(err, store.ErrHandleTaken) {
		f.Error = l.T("@%s is already taken. Try another one.", f.Handle)
		return nil, 0, false, nil
	}
	if err != nil {
		return nil, 0, false, err
	}
	s.log.Info("channel created", "handle", u.Handle, "admin", u.IsAdmin, "videos", claimed)
	return u, claimed, true, nil
}

// handleLogin shows and processes the sign-in form.
func (s *Server) handleLogin(w http.ResponseWriter, r *http.Request) {
	l := s.lang(r)
	next := safeNext(r.FormValue("next"))
	if currentUser(r) != nil {
		http.Redirect(w, r, s.url(next), http.StatusSeeOther)
		return
	}
	count, err := s.store.CountUsers()
	if err != nil {
		s.serverError(w, r, err)
		return
	}
	if count == 0 {
		// nobody has an account yet: the first one is created on the sign-up page
		http.Redirect(w, r, s.url("/signup")+"?"+url.Values{"next": {next}}.Encode(), http.StatusSeeOther)
		return
	}
	page := map[string]any{"Next": next, "Handle": "", "Error": "", "CanSignUp": s.canSignUp()}
	status := http.StatusOK
	if r.Method == http.MethodPost {
		handle := strings.ToLower(strings.TrimPrefix(strings.TrimSpace(r.PostFormValue("handle")), "@"))
		pw := r.PostFormValue("password")
		u, err := s.store.UserByHandle(handle)
		if err != nil && !errors.Is(err, store.ErrNotFound) {
			s.serverError(w, r, err)
			return
		}
		if u != nil && checkPassword(u.PasswordHash, pw) {
			if err := s.startSession(w, r, u); err != nil {
				s.serverError(w, r, err)
				return
			}
			http.Redirect(w, r, s.url(next), http.StatusSeeOther)
			return
		}
		if u == nil {
			checkPassword(dummyHash, pw)
		}
		time.Sleep(300 * time.Millisecond)
		page["Handle"] = handle
		page["Error"] = l.T("Wrong @handle or password.")
		status = http.StatusUnauthorized
	}
	s.renderPage(w, r, status, "login", layoutData{Section: "login", Title: l.T("Sign in"), Page: page})
}

// handleSignup creates a channel (anyone, when signup is open; or the very first one).
func (s *Server) handleSignup(w http.ResponseWriter, r *http.Request) {
	l := s.lang(r)
	next := safeNext(r.FormValue("next"))
	if currentUser(r) != nil {
		http.Redirect(w, r, s.url(next), http.StatusSeeOther)
		return
	}
	count, err := s.store.CountUsers()
	if err != nil {
		s.serverError(w, r, err)
		return
	}
	if count > 0 && s.cfg.Signup != "open" {
		s.forbidden(w, r, l.T("Only an administrator can create channels here."))
		return
	}
	orphans := 0
	if count == 0 {
		orphans, _ = s.store.CountOrphans()
	}
	f := &channelForm{}
	status := http.StatusOK
	if r.Method == http.MethodPost {
		f.read(r)
		f.Admin = false
		if f.validate(l, r.PostFormValue("password2")) {
			u, claimed, ok, err := s.createChannel(l, f)
			if err != nil {
				s.serverError(w, r, err)
				return
			}
			if ok {
				if err := s.startSession(w, r, u); err != nil {
					s.serverError(w, r, err)
					return
				}
				msg := l.T("Welcome to your channel, %s!", u.Name)
				if claimed == 1 {
					msg = l.T("Channel created. The video that was already here is now in it.")
				} else if claimed > 1 {
					msg = l.T("Channel created. The %d videos already here are now in it.", claimed)
				}
				s.setFlash(w, "success", msg, "")
				if next == "/" {
					next = "/c/" + u.Handle
				}
				http.Redirect(w, r, s.url(next), http.StatusSeeOther)
				return
			}
		}
		status = http.StatusBadRequest
	}
	s.renderPage(w, r, status, "signup", layoutData{Section: "login", Title: l.T("Create your channel"), Page: map[string]any{
		"Form": f, "Next": next, "First": count == 0, "Orphans": orphans,
	}})
}

// handleLogout signs out on this browser.
func (s *Server) handleLogout(w http.ResponseWriter, r *http.Request) {
	if h := s.sessionHash(r); h != "" {
		_ = s.store.DeleteSession(h)
	}
	http.SetCookie(w, &http.Cookie{Name: sessionCookie, Path: s.cfg.BasePath, MaxAge: -1})
	http.Redirect(w, r, s.url("/"), http.StatusSeeOther)
}

// handlePassword changes the signed-in account's password (and signs out the other browsers).
func (s *Server) handlePassword(w http.ResponseWriter, r *http.Request) {
	u, ok := s.requireUser(w, r)
	if !ok {
		return
	}
	l := s.lang(r)
	pw := r.PostFormValue("password")
	if !checkPassword(u.PasswordHash, r.PostFormValue("current")) {
		time.Sleep(300 * time.Millisecond)
		s.setFlash(w, "error", l.T("The current password is wrong."), "")
	} else if msg := checkNewPassword(l, pw, r.PostFormValue("password2")); msg != "" {
		s.setFlash(w, "error", msg, "")
	} else {
		hash, err := hashPassword(pw)
		if err == nil {
			err = s.store.UpdateUser(u.ID, store.Fields{"password_hash": hash})
		}
		if err == nil {
			err = s.store.DeleteUserSessions(u.ID, s.sessionHash(r))
		}
		if err != nil {
			s.serverError(w, r, err)
			return
		}
		s.setFlash(w, "success", l.T("Password changed. Other devices were signed out."), "")
	}
	http.Redirect(w, r, s.url("/settings"), http.StatusSeeOther)
}

// handleNewShortcutKey replaces the channel's iOS Shortcut key (the old one stops working).
func (s *Server) handleNewShortcutKey(w http.ResponseWriter, r *http.Request) {
	u, ok := s.requireUser(w, r)
	if !ok {
		return
	}
	if err := s.store.UpdateUser(u.ID, store.Fields{"upload_key": store.NewKey(12)}); err != nil {
		s.serverError(w, r, err)
		return
	}
	s.setFlash(w, "success", s.lang(r).T("New key created. Update it in the Shortcut."), "")
	http.Redirect(w, r, s.url("/shortcut"), http.StatusSeeOther)
}

// Administration: list, create and manage accounts.

func (s *Server) requireAdmin(w http.ResponseWriter, r *http.Request) (*store.User, bool) {
	u, ok := s.requireUser(w, r)
	if !ok {
		return nil, false
	}
	if !u.IsAdmin {
		s.forbidden(w, r, s.lang(r).T("Only administrators can open this page."))
		return nil, false
	}
	return u, true
}

func (s *Server) handleAccounts(w http.ResponseWriter, r *http.Request) {
	me, ok := s.requireAdmin(w, r)
	if !ok {
		return
	}
	l := s.lang(r)
	f := &channelForm{}
	status := http.StatusOK
	if r.Method == http.MethodPost {
		f.read(r)
		if f.validate(l, r.PostFormValue("password")) {
			u, _, ok, err := s.createChannel(l, f)
			if err != nil {
				s.serverError(w, r, err)
				return
			}
			if ok {
				s.setFlash(w, "success", l.T("Channel @%s created.", u.Handle), "")
				http.Redirect(w, r, s.url("/accounts"), http.StatusSeeOther)
				return
			}
		}
		status = http.StatusBadRequest
	}
	users, err := s.store.Users()
	if err != nil {
		s.serverError(w, r, err)
		return
	}
	s.renderPage(w, r, status, "accounts", layoutData{Section: "accounts", Title: l.T("Accounts"), Page: map[string]any{
		"Users": users, "Form": f, "Me": me, "Signup": s.cfg.Signup,
	}})
}

func (s *Server) accountTarget(w http.ResponseWriter, r *http.Request) (*store.User, *store.User, bool) {
	me, ok := s.requireAdmin(w, r)
	if !ok {
		return nil, nil, false
	}
	id, _ := strconv.ParseInt(r.PathValue("id"), 10, 64)
	u, err := s.store.UserByID(id)
	if err != nil {
		s.notFound(w, r, s.lang(r).T("Channel not found."))
		return nil, nil, false
	}
	return me, u, true
}

// handleAccountPassword lets an administrator set a new password for someone who forgot theirs.
func (s *Server) handleAccountPassword(w http.ResponseWriter, r *http.Request) {
	_, u, ok := s.accountTarget(w, r)
	if !ok {
		return
	}
	l := s.lang(r)
	pw := r.PostFormValue("password")
	if msg := checkNewPassword(l, pw, pw); msg != "" {
		s.setFlash(w, "error", msg, "")
	} else {
		hash, err := hashPassword(pw)
		if err == nil {
			err = s.store.UpdateUser(u.ID, store.Fields{"password_hash": hash})
		}
		if err == nil {
			err = s.store.DeleteUserSessions(u.ID, "")
		}
		if err != nil {
			s.serverError(w, r, err)
			return
		}
		s.setFlash(w, "success", l.T("New password set for @%s.", u.Handle), "")
	}
	http.Redirect(w, r, s.url("/accounts"), http.StatusSeeOther)
}

// handleAccountAdmin gives or takes away administrator rights (never one's own).
func (s *Server) handleAccountAdmin(w http.ResponseWriter, r *http.Request) {
	me, u, ok := s.accountTarget(w, r)
	if !ok {
		return
	}
	l := s.lang(r)
	if u.ID == me.ID {
		s.setFlash(w, "error", l.T("You can't change your own administrator rights."), "")
	} else {
		if err := s.store.UpdateUser(u.ID, store.Fields{"is_admin": !u.IsAdmin}); err != nil {
			s.serverError(w, r, err)
			return
		}
		if u.IsAdmin {
			s.setFlash(w, "success", l.T("@%s is no longer an administrator.", u.Handle), "")
		} else {
			s.setFlash(w, "success", l.T("@%s is now an administrator.", u.Handle), "")
		}
	}
	http.Redirect(w, r, s.url("/accounts"), http.StatusSeeOther)
}
