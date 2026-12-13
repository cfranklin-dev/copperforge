package web

import (
	"context"
	"errors"
	"net/http"
	"regexp"
	"strings"

	"copperforge/internal/store"
	"copperforge/internal/theme"
)

// Colour themes (issue #175): everyone picks their own, administrators on
// Settings and portal users on /portal/theme. A theme is a stylesheet of
// its own (/themes/<key>.css) after app.css, because the CSP forbids inline
// styles. Administrators import and export themes as JSON.

const maxCustomThemes = 50

// pageTheme is the theme a page is drawn with.
type pageTheme struct {
	Key  string
	Hash string
	Bar  string // the browser's own toolbar colour
}

// themeByKey finds a built-in or imported theme.
func (s *Server) themeByKey(ctx context.Context, key string) (theme.Theme, error) {
	for _, b := range theme.Builtins {
		if b.Key == key {
			return b.Theme, nil
		}
	}
	c, err := s.store.ThemeByKey(ctx, key)
	if err != nil {
		return theme.Theme{}, err
	}
	return theme.Parse(strings.NewReader(c.Spec))
}

// pageTheme returns the signed-in person's theme, or nil for Copperforge's
// own colours. A problem with a theme never breaks a page.
func (s *Server) pageTheme(ctx context.Context) *pageTheme {
	sess := sessionFrom(ctx)
	if sess == nil {
		return nil
	}
	key, err := s.store.UserTheme(ctx, sess.UserID)
	if err != nil || key == "" {
		return nil
	}
	t, err := s.themeByKey(ctx, key)
	if err != nil {
		return nil
	}
	return &pageTheme{Key: key, Hash: t.Hash(), Bar: t.Colors.Bar}
}

// swatch is one colour of a theme's sample, at X in its drawing.
type swatch struct {
	X     int
	Color string
}

func swatches(colors []string) []swatch {
	out := make([]swatch, len(colors))
	for i, c := range colors {
		out[i] = swatch{i * 16, c}
	}
	return out
}

// themeOption is one choice of the picker.
type themeOption struct {
	Key, Name string
	Swatches  []swatch
	Custom    bool
	Current   bool
}

// themePicker is the data of the theme-picker partial.
type themePicker struct {
	Options []themeOption
}

func (s *Server) themePicker(ctx context.Context) (themePicker, error) {
	current := ""
	if t := s.pageTheme(ctx); t != nil {
		current = t.Key
	}
	p := themePicker{Options: []themeOption{{Name: "Copperforge (follows your system's light or dark mode)",
		Swatches: swatches([]string{"#fdfbfa", "#f7f4f0", "#d8d3ce", "#e79729", "#1d1a17"})}}}
	for _, b := range theme.Builtins {
		p.Options = append(p.Options, themeOption{Key: b.Key, Name: b.Name, Swatches: swatches(b.Swatches())})
	}
	custom, err := s.store.ListThemes(ctx)
	if err != nil {
		return p, err
	}
	for _, c := range custom {
		if t, err := theme.Parse(strings.NewReader(c.Spec)); err == nil {
			p.Options = append(p.Options, themeOption{Key: c.Key(), Name: c.Name, Swatches: swatches(t.Swatches()), Custom: true})
		}
	}
	for i := range p.Options {
		p.Options[i].Current = p.Options[i].Key == current
	}
	return p, nil
}

// handleThemeCSS serves a theme's stylesheet. Its address carries the
// content's hash, so browsers may keep it.
func (s *Server) handleThemeCSS(w http.ResponseWriter, r *http.Request) {
	key, ok := strings.CutSuffix(r.PathValue("file"), ".css")
	if !ok {
		s.notFound(w, r)
		return
	}
	t, err := s.themeByKey(r.Context(), key)
	if err != nil {
		http.Error(w, "theme not found", http.StatusNotFound)
		return
	}
	w.Header().Set("Content-Type", "text/css; charset=utf-8")
	cache := "no-cache"
	if r.URL.Query().Get("v") == t.Hash() {
		cache = "private, max-age=31536000, immutable"
	}
	w.Header().Set("Cache-Control", cache)
	_, _ = w.Write([]byte(t.CSS()))
}

// themePage is where a person picks their theme.
func themePage(r *http.Request) string {
	if sess := sessionFrom(r.Context()); sess.isUser() {
		return "/portal/theme"
	}
	return "/settings#theme"
}

// handleThemePick saves the signed-in person's theme. Its form is not
// boosted: the stylesheet is in the page's head, which htmx keeps.
func (s *Server) handleThemePick(w http.ResponseWriter, r *http.Request) {
	key := r.PostFormValue("theme")
	if key != "" {
		if _, err := s.themeByKey(r.Context(), key); err != nil {
			s.setFlash(w, r, "error", "That theme does not exist any more.")
			s.redirect(w, r, themePage(r))
			return
		}
	}
	if err := s.store.SetUserTheme(r.Context(), sessionFrom(r.Context()).UserID, key); err != nil {
		s.storeError(w, r, err)
		return
	}
	s.setFlash(w, r, "ok", "Theme saved.")
	s.redirect(w, r, themePage(r))
}

// handlePortalTheme is the portal's theme page.
func (s *Server) handlePortalTheme(w http.ResponseWriter, r *http.Request) {
	if !sessionFrom(r.Context()).isUser() {
		s.redirect(w, r, themePage(r)) // administrators pick theirs in Settings
		return
	}
	p, err := s.themePicker(r.Context())
	if err != nil {
		s.serverError(w, r, err)
		return
	}
	s.page(w, r, http.StatusOK, "portal_theme", "theme", "Theme", p)
}

func (s *Server) handleThemeImport(w http.ResponseWriter, r *http.Request) {
	fail := func(msg string) {
		s.setFlash(w, r, "error", "Theme not imported: "+msg+".")
		s.redirect(w, r, "/settings#theme")
	}
	file, _, err := r.FormFile("file")
	if err != nil {
		fail("choose a theme file")
		return
	}
	defer file.Close()
	t, err := theme.Parse(file)
	if err != nil {
		fail(err.Error())
		return
	}
	for _, b := range theme.Builtins {
		if strings.EqualFold(b.Name, t.Name) {
			fail(b.Name + " is a built-in theme; give yours another name")
			return
		}
	}
	list, err := s.store.ListThemes(r.Context())
	if err != nil {
		s.serverError(w, r, err)
		return
	}
	known := false
	for _, c := range list {
		known = known || strings.EqualFold(c.Name, t.Name)
	}
	if !known && len(list) >= maxCustomThemes {
		fail("there are already as many themes as Copperforge keeps; delete one first")
		return
	}
	replaced, err := s.store.SaveTheme(r.Context(), t.Name, string(t.JSON()))
	if err != nil {
		s.storeError(w, r, err)
		return
	}
	done := map[bool]string{true: "replaced", false: "imported"}[replaced]
	_ = s.store.AddEvent(r.Context(), 0, "info", "theme."+done, "Theme \""+t.Name+"\" "+done)
	s.setFlash(w, r, "ok", "Theme "+t.Name+" "+done+".")
	s.redirect(w, r, "/settings#theme")
}

var themeFileChars = regexp.MustCompile(`[^a-z0-9]+`)

func (s *Server) handleThemeExport(w http.ResponseWriter, r *http.Request) {
	t, err := s.themeByKey(r.Context(), r.PathValue("key"))
	if errors.Is(err, store.ErrNotFound) {
		s.notFound(w, r)
		return
	}
	if err != nil {
		s.serverError(w, r, err)
		return
	}
	name := strings.Trim(themeFileChars.ReplaceAllString(strings.ToLower(t.Name), "-"), "-")
	if name == "" {
		name = "theme"
	}
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Content-Disposition", `attachment; filename="`+name+`.copperforge-theme.json"`)
	_, _ = w.Write(t.JSON())
}

func (s *Server) handleThemeDelete(w http.ResponseWriter, r *http.Request) {
	t, err := s.store.ThemeByKey(r.Context(), r.PathValue("key"))
	if err == nil {
		err = s.store.DeleteTheme(r.Context(), t)
	}
	if err != nil {
		s.storeError(w, r, err)
		return
	}
	_ = s.store.AddEvent(r.Context(), 0, "info", "theme.deleted", "Theme \""+t.Name+"\" deleted")
	s.setFlash(w, r, "ok", "Theme "+t.Name+" deleted.")
	if isHTMX(r) { // a full load: the theme may be this person's own
		w.Header().Set("HX-Refresh", "true")
		w.WriteHeader(http.StatusOK)
		return
	}
	s.redirect(w, r, "/settings#theme")
}
