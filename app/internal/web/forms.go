package web

import (
	"math"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"unicode/utf8"
)

// formErrors maps field names to validation messages.
type formErrors map[string]string

func (f formErrors) any() bool { return len(f) > 0 }

// formData carries submitted values and errors back into a form template.
type formData struct {
	Values url.Values
	Errors formErrors
	Extra  any
}

func (f formData) Get(k string) string { return f.Values.Get(k) }

func newForm(r *http.Request) formData {
	_ = r.ParseForm()
	return formData{Values: r.PostForm, Errors: formErrors{}}
}

// text returns a trimmed field and records an error if it is required and
// empty or longer than max characters.
func (f formData) text(name, label string, required bool, max int) string {
	v := strings.TrimSpace(f.Values.Get(name))
	f.Values.Set(name, v)
	switch {
	case required && v == "":
		f.Errors[name] = label + " is required."
	case utf8.RuneCountInString(v) > max:
		f.Errors[name] = label + " must be at most " + strconv.Itoa(max) + " characters."
	}
	return v
}

// number parses an integer field within [min, max].
func (f formData) number(name, label string, min, max int64) int64 {
	v := strings.TrimSpace(f.Values.Get(name))
	n, err := strconv.ParseInt(v, 10, 64)
	if err != nil || n < min || n > max {
		f.Errors[name] = label + " must be a whole number between " + strconv.FormatInt(min, 10) + " and " + strconv.FormatInt(max, 10) + "."
	}
	return n
}

// usd parses an optional dollar amount (blank = 0) between 0 and 100,000,
// rounded to cents (spend caps, issue #92).
func (f formData) usd(name, label string) float64 {
	v := strings.TrimPrefix(strings.TrimSpace(f.Values.Get(name)), "$")
	f.Values.Set(name, v)
	if v == "" {
		return 0
	}
	n, err := strconv.ParseFloat(v, 64)
	if err != nil || n < 0 || n > 100000 || n != n {
		f.Errors[name] = label + " must be an amount in US dollars between 0 and 100,000."
		return 0
	}
	return math.Round(n*100) / 100
}

// usdValue formats a cap for a form field ("" for none).
func usdValue(v float64) string {
	if v <= 0 {
		return ""
	}
	return strconv.FormatFloat(v, 'f', 2, 64)
}

func (f formData) checked(name string) bool {
	v := f.Values.Get(name)
	return v == "on" || v == "true" || v == "1"
}

// validRepoURL accepts http(s), ssh and scp-style git remotes.
func validRepoURL(s string) bool {
	if s == "" {
		return true
	}
	if strings.HasPrefix(s, "git@") && strings.Contains(s, ":") && !strings.ContainsAny(s, " \t") {
		return true
	}
	u, err := url.Parse(s)
	if err != nil || u.Host == "" {
		return false
	}
	switch u.Scheme {
	case "http", "https", "ssh", "git":
		return true
	}
	return false
}
