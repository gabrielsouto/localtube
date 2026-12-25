package server

import (
	"errors"
	"net/http"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/gabrielsouto/localtube/internal/store"
)

// Comments on videos. Signed-in accounts comment and like comments (no dislike). The author can
// delete their comment; the video's owner and administrators can delete any comment on it.

const maxCommentRunes = 2000

type commentView struct {
	*store.Comment
	Author    *store.User
	CanDelete bool
	SignedIn  bool
}

// commentsSection is the comments block of the video page (re-rendered by HTMX).
type commentsSection struct {
	Slug     string
	Me       *store.User
	Count    int
	Comments []commentView
	Error    string
	Draft    string
	Live     bool // on a live broadcast, new comments appear by themselves
}

func (s *Server) commentsSection(r *http.Request, it *store.Item) (commentsSection, error) {
	me := currentUser(r)
	sec := commentsSection{Slug: it.Slug, Me: me, Live: it.IsLive()}
	var uid int64
	if me != nil {
		uid = me.ID
	}
	list, err := s.store.Comments(it.ID, uid)
	if err != nil {
		return sec, err
	}
	for _, c := range list {
		author, err := s.store.UserByID(c.UserID)
		if err != nil {
			continue
		}
		sec.Comments = append(sec.Comments, s.commentView(me, it, c, author))
	}
	sec.Count = len(sec.Comments)
	return sec, nil
}

func (s *Server) commentView(me *store.User, it *store.Item, c *store.Comment, author *store.User) commentView {
	return commentView{
		Comment: c, Author: author, SignedIn: me != nil,
		CanDelete: me != nil && (me.ID == c.UserID || canEdit(me, it)),
	}
}

// visibleItem is item() that hides videos in the trash from whoever can't restore them.
func (s *Server) visibleItem(w http.ResponseWriter, r *http.Request) (*store.Item, bool) {
	it, ok := s.item(w, r)
	if !ok {
		return nil, false
	}
	if it.Deleted != nil && !canEdit(currentUser(r), it) {
		s.notFound(w, r, s.lang(r).T("Video not found."))
		return nil, false
	}
	return it, true
}

// renderComments answers HTMX with the comments block, and plain forms with a redirect.
func (s *Server) renderComments(w http.ResponseWriter, r *http.Request, it *store.Item, errMsg, draft string) {
	if r.Header.Get("HX-Request") == "" {
		if errMsg != "" {
			s.setFlash(w, "error", errMsg, "")
		}
		http.Redirect(w, r, s.url("/v/"+it.Slug)+"#comments", http.StatusSeeOther)
		return
	}
	sec, err := s.commentsSection(r, it)
	if err != nil {
		s.serverError(w, r, err)
		return
	}
	sec.Error, sec.Draft = errMsg, draft
	s.renderPartial(w, r, "comments", sec)
}

// handleAddComment posts a comment on a video.
func (s *Server) handleAddComment(w http.ResponseWriter, r *http.Request) {
	u, ok := s.requireUser(w, r)
	if !ok {
		return
	}
	it, ok := s.visibleItem(w, r)
	if !ok {
		return
	}
	l := s.lang(r)
	body := strings.TrimSpace(strings.ReplaceAll(r.PostFormValue("body"), "\r\n", "\n"))
	switch n := utf8.RuneCountInString(body); {
	case n == 0:
		s.renderComments(w, r, it, l.T("Write something to comment."), "")
		return
	case n > maxCommentRunes:
		s.renderComments(w, r, it, l.T("The comment can have up to %d characters.", maxCommentRunes), body)
		return
	}
	if _, err := s.store.AddComment(it.ID, u.ID, body); err != nil {
		s.serverError(w, r, err)
		return
	}
	s.renderComments(w, r, it, "", "")
}

// comment finds the comment in the URL and its video.
func (s *Server) comment(w http.ResponseWriter, r *http.Request, viewerID int64) (*store.Comment, *store.Item, bool) {
	l := s.lang(r)
	id, _ := strconv.ParseInt(r.PathValue("id"), 10, 64)
	c, err := s.store.CommentByID(id, viewerID)
	if errors.Is(err, store.ErrNotFound) {
		s.notFound(w, r, l.T("Comment not found."))
		return nil, nil, false
	}
	if err != nil {
		s.serverError(w, r, err)
		return nil, nil, false
	}
	it, err := s.store.ByID(c.ItemID)
	if err != nil {
		s.notFound(w, r, l.T("Video not found."))
		return nil, nil, false
	}
	if it.Deleted != nil && !canEdit(currentUser(r), it) {
		s.notFound(w, r, l.T("Video not found."))
		return nil, nil, false
	}
	return c, it, true
}

// handleDeleteComment removes a comment (its author, the video's owner or an administrator).
func (s *Server) handleDeleteComment(w http.ResponseWriter, r *http.Request) {
	u, ok := s.requireUser(w, r)
	if !ok {
		return
	}
	c, it, ok := s.comment(w, r, u.ID)
	if !ok {
		return
	}
	if c.UserID != u.ID && !canEdit(u, it) {
		s.forbidden(w, r, s.lang(r).T("Only the author or the video's owner can delete this comment."))
		return
	}
	if err := s.store.DeleteComment(c.ID); err != nil {
		s.serverError(w, r, err)
		return
	}
	s.renderComments(w, r, it, "", "")
}

// handleCommentLike likes a comment, or stops liking it.
func (s *Server) handleCommentLike(w http.ResponseWriter, r *http.Request) {
	u, ok := s.requireUser(w, r)
	if !ok {
		return
	}
	c, it, ok := s.comment(w, r, u.ID)
	if !ok {
		return
	}
	if err := s.store.SetCommentLike(c.ID, u.ID, !c.Liked); err != nil {
		s.serverError(w, r, err)
		return
	}
	if r.Header.Get("HX-Request") == "" {
		http.Redirect(w, r, s.url("/v/"+it.Slug)+"#comments", http.StatusSeeOther)
		return
	}
	c, err := s.store.CommentByID(c.ID, u.ID)
	if err != nil {
		s.serverError(w, r, err)
		return
	}
	author, _ := s.store.UserByID(c.UserID)
	s.renderPartial(w, r, "comment_like", s.commentView(u, it, c, author))
}
