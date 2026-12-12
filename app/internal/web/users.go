package web

import (
	"errors"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"unicode/utf8"

	"copperforge/internal/store"

	"golang.org/x/crypto/bcrypt"
)

const (
	// reservedUsername logs in as the administrator, so no user may take it.
	reservedUsername = "admin"
	// maxPasswordBytes is bcrypt's input limit; longer passwords are rejected
	// rather than silently truncated.
	maxPasswordBytes = 72
	minPasswordChars = 10
	// minAdminPasswordChars matches AGENTFLOW_ADMIN_PASSWORD's minimum for
	// users who are administrators (issue #86).
	minAdminPasswordChars = 12
)

var usernameRe = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,63}$`)

func truncateRunes(s string, n int) string {
	if utf8.RuneCountInString(s) <= n {
		return s
	}
	return string([]rune(s)[:n])
}

type usersData struct {
	Users    []store.User
	Projects map[int64]string
}

func (s *Server) handleUsers(w http.ResponseWriter, r *http.Request) {
	users, err := s.store.ListUsers(r.Context())
	if err != nil {
		s.serverError(w, r, err)
		return
	}
	projects, err := s.store.ListProjects(r.Context())
	if err != nil {
		s.serverError(w, r, err)
		return
	}
	names := map[int64]string{}
	for _, p := range projects {
		names[p.ID] = p.Name
	}
	s.page(w, r, http.StatusOK, "users", "users", "Users", usersData{Users: users, Projects: names})
}

type userFormExtra struct {
	ID       int64
	Projects []store.Project
	Selected map[int64]bool
}

func (s *Server) userForm(r *http.Request, v url.Values, id int64, selected []int64) (formData, error) {
	projects, err := s.store.ListProjects(r.Context())
	if err != nil {
		return formData{}, err
	}
	sel := map[int64]bool{}
	for _, pid := range selected {
		sel[pid] = true
	}
	return formData{Values: v, Errors: formErrors{}, Extra: userFormExtra{ID: id, Projects: projects, Selected: sel}}, nil
}

func (s *Server) handleUserNew(w http.ResponseWriter, r *http.Request) {
	var sel []int64
	if pid, err := strconv.ParseInt(r.URL.Query().Get("project_id"), 10, 64); err == nil && pid > 0 {
		sel = []int64{pid}
	}
	f, err := s.userForm(r, url.Values{}, 0, sel)
	if err != nil {
		s.serverError(w, r, err)
		return
	}
	s.page(w, r, http.StatusOK, "user_form", "users", "New user", f)
}

func (s *Server) handleUserEdit(w http.ResponseWriter, r *http.Request) {
	id, ok := pathID(r, "id")
	if !ok {
		s.notFound(w, r)
		return
	}
	u, err := s.store.GetUser(r.Context(), id)
	if err != nil {
		s.storeError(w, r, err)
		return
	}
	v := url.Values{"username": {u.Username}, "display_name": {u.DisplayName}}
	if u.Admin {
		v.Set("admin", "on")
	}
	f, err := s.userForm(r, v, id, u.ProjectIDs)
	if err != nil {
		s.serverError(w, r, err)
		return
	}
	s.page(w, r, http.StatusOK, "user_form", "users", "Edit "+u.Username, f)
}

func (s *Server) handleUserSave(w http.ResponseWriter, r *http.Request) {
	var id int64
	var old store.User
	if r.PathValue("id") != "" {
		var ok bool
		if id, ok = pathID(r, "id"); !ok {
			s.notFound(w, r)
			return
		}
		var err error
		if old, err = s.store.GetUser(r.Context(), id); err != nil {
			s.storeError(w, r, err)
			return
		}
	}
	f := newForm(r)
	u := store.User{
		ID:          id,
		Username:    f.text("username", "User name", true, 64),
		DisplayName: f.text("display_name", "Display name", false, 100),
		Admin:       f.checked("admin"),
	}
	if sess := sessionFrom(r.Context()); id > 0 && sess != nil && sess.UserID == id && old.Admin && !u.Admin {
		f.Errors["admin"] = "You cannot remove your own administrator rights; ask another administrator."
	}
	if u.Username != "" && !usernameRe.MatchString(u.Username) {
		f.Errors["username"] = "Use letters, digits, dots, dashes and underscores, starting with a letter or digit."
	} else if strings.EqualFold(u.Username, reservedUsername) {
		f.Errors["username"] = "\"admin\" is reserved for the administrator."
	}
	// Passwords are not trimmed and never rendered back.
	pw := f.Values.Get("password")
	f.Values.Del("password")
	switch {
	case pw == "" && id == 0:
		f.Errors["password"] = "Password is required."
	case pw == "" && u.Admin && !old.Admin:
		// The existing password may be shorter than an administrator's.
		f.Errors["password"] = "Set a new password of at least " + strconv.Itoa(minAdminPasswordChars) + " characters to make this user an administrator."
	case pw != "" && u.Admin && utf8.RuneCountInString(pw) < minAdminPasswordChars:
		f.Errors["password"] = "An administrator's password must be at least " + strconv.Itoa(minAdminPasswordChars) + " characters."
	case pw != "" && utf8.RuneCountInString(pw) < minPasswordChars:
		f.Errors["password"] = "Password must be at least " + strconv.Itoa(minPasswordChars) + " characters."
	case len(pw) > maxPasswordBytes:
		f.Errors["password"] = "Password must be at most " + strconv.Itoa(maxPasswordBytes) + " bytes."
	}

	projects, err := s.store.ListProjects(r.Context())
	if err != nil {
		s.serverError(w, r, err)
		return
	}
	known := map[int64]bool{}
	for _, p := range projects {
		known[p.ID] = true
	}
	for _, v := range f.Values["project"] {
		pid, err := strconv.ParseInt(v, 10, 64)
		if err != nil || !known[pid] {
			f.Errors["project"] = "Choose projects from the list."
			continue
		}
		if !slices.Contains(u.ProjectIDs, pid) {
			u.ProjectIDs = append(u.ProjectIDs, pid)
		}
	}

	title := "New user"
	if id > 0 {
		title = "Edit user"
	}
	rerender := func() {
		sel := map[int64]bool{}
		for _, pid := range u.ProjectIDs {
			sel[pid] = true
		}
		f.Extra = userFormExtra{ID: id, Projects: projects, Selected: sel}
		s.page(w, r, http.StatusUnprocessableEntity, "user_form", "users", title, f)
	}
	if f.Errors.any() {
		rerender()
		return
	}

	var hash string
	if pw != "" {
		b, err := bcrypt.GenerateFromPassword([]byte(pw), bcrypt.DefaultCost)
		if err != nil {
			s.serverError(w, r, err)
			return
		}
		hash = string(b)
	}
	if id > 0 {
		err = s.store.UpdateUser(r.Context(), u, hash)
	} else {
		id, err = s.store.CreateUser(r.Context(), u, hash)
	}
	if errors.Is(err, store.ErrConflict) {
		f.Errors["username"] = "A user with this name already exists."
		rerender()
		return
	}
	if err != nil {
		s.storeError(w, r, err)
		return
	}
	msg := "User \"" + u.Username + "\" saved (" + strconv.Itoa(len(u.ProjectIDs)) + " projects"
	if u.Admin {
		msg += ", administrator"
	}
	msg += ")"
	switch {
	case old.ID != 0 && old.Admin != u.Admin && u.Admin:
		msg += "; administrator rights granted and sessions ended"
	case old.ID != 0 && old.Admin != u.Admin:
		msg += "; administrator rights removed and sessions ended"
	case pw != "" && title == "Edit user":
		msg += "; password changed and sessions ended"
	}
	if by := actorName(r); by != "" {
		msg += " by " + by
	}
	_ = s.store.AddEvent(r.Context(), 0, "info", "user.saved", msg)
	s.setFlash(w, r, "ok", "User saved.")
	s.redirect(w, r, "/users")
}

func (s *Server) handleUserDelete(w http.ResponseWriter, r *http.Request) {
	id, ok := pathID(r, "id")
	if !ok {
		s.notFound(w, r)
		return
	}
	u, err := s.store.GetUser(r.Context(), id)
	if err != nil {
		s.storeError(w, r, err)
		return
	}
	if sess := sessionFrom(r.Context()); sess != nil && sess.UserID == id {
		s.setFlash(w, r, "error", "You cannot delete your own account; ask another administrator.")
		s.redirect(w, r, "/users")
		return
	}
	if err := s.store.DeleteUser(r.Context(), id); err != nil {
		s.storeError(w, r, err)
		return
	}
	msg := "User \"" + u.Username + "\" deleted"
	if by := actorName(r); by != "" {
		msg += " by " + by
	}
	_ = s.store.AddEvent(r.Context(), 0, "warn", "user.deleted", msg)
	s.setFlash(w, r, "ok", "User deleted. Their tickets are kept.")
	s.redirect(w, r, "/users")
}

// actorName names the administrator user making a request for audit events
// (issue #86), or "" for the env-configured administrator.
func actorName(r *http.Request) string {
	if sess := sessionFrom(r.Context()); sess != nil && sess.Admin {
		return sess.UserName
	}
	return ""
}
