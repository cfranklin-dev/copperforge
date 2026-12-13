package web

import (
	"net/http"
	"strings"

	"copperforge/internal/store"
	"copperforge/internal/techprefs"
)

// Tech preferences (issue #184): the form fields of Settings and of the
// project form. Their inputs are named tp_<field>.

// techPrefsView is the data of the tech-prefs-fields partial.
type techPrefsView struct {
	Fields []techPrefField
	Own    bool // a project's: blank fields use Global
	Set    int  // how many fields hold a value
	Error  bool
}

type techPrefField struct {
	techprefs.Field
	Value, Global, Error string
}

func newTechPrefsView(p, global techprefs.Prefs, errs formErrors, own bool) techPrefsView {
	v := techPrefsView{Own: own}
	for _, f := range techprefs.Fields {
		e := errs["tp_"+f.Key]
		v.Error = v.Error || e != ""
		if p[f.Key] != "" {
			v.Set++
		}
		v.Fields = append(v.Fields, techPrefField{Field: f, Value: p[f.Key], Global: global[f.Key], Error: e})
	}
	return v
}

// techPrefsFromForm reads the fields. ok is false when the post has none of
// them (a script, or another form on the same route): nothing to save then.
func techPrefsFromForm(f formData) (p techprefs.Prefs, ok bool) {
	p = techprefs.Prefs{}
	for _, tf := range techprefs.Fields {
		name := "tp_" + tf.Key
		if !f.Values.Has(name) {
			continue
		}
		ok = true
		f.Values.Set(name, strings.ReplaceAll(f.Values.Get(name), "\r\n", "\n")) // browsers send CRLF
		if v := f.text(name, tf.Label, false, tf.Max); v != "" {
			p[tf.Key] = v
		}
	}
	return p, ok
}

func (s *Server) handleTechPrefsSave(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	f := newForm(r)
	p, _ := techPrefsFromForm(f)
	if f.Errors.any() {
		d, err := s.settingsData(ctx)
		if err != nil {
			s.serverError(w, r, err)
			return
		}
		d.TechPrefs = newTechPrefsView(p, nil, f.Errors, false)
		s.page(w, r, http.StatusUnprocessableEntity, "settings", "settings", "Settings", d)
		return
	}
	if err := s.store.SetSetting(ctx, store.SettingTechPrefs, p.String()); err != nil {
		s.serverError(w, r, err)
		return
	}
	_ = s.store.AddEvent(ctx, 0, "info", "settings.tech_prefs", "Tech preferences updated")
	s.setFlash(w, r, "ok", "Tech preferences saved. New steps and chat replies follow them.")
	s.redirect(w, r, "/settings#tech")
}
