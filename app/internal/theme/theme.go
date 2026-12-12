// Package theme holds the colour themes (issue #175): the built-in ones, the
// file format administrators import and export, and the stylesheet a theme
// becomes. A theme is plain validated hex colours, so its stylesheet can
// carry nothing else.
package theme

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"regexp"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"
)

// Version is the file format's version (the copperforge_theme field).
const Version = 1

// MaxFile is the largest theme file read.
const MaxFile = 16 << 10

const maxName = 40

// Theme is a colour theme. Its JSON is the import and export format.
type Theme struct {
	Version int    `json:"copperforge_theme"`
	Name    string `json:"name"`
	Scheme  string `json:"scheme"` // light or dark: how the browser draws its own controls
	Colors  Colors `json:"colors"`
}

// Colors are a theme's colours, each #rrggbb.
type Colors struct {
	Background string `json:"background"` // the page
	Surface    string `json:"surface"`    // cards, tables, fields
	Inset      string `json:"inset"`      // code, the chat log, error messages
	Text       string `json:"text"`
	Muted      string `json:"muted"`  // secondary text
	Border     string `json:"border"` // lines around cards and fields
	Accent     string `json:"accent"` // primary buttons, markers, focus
	AccentText string `json:"accent_text"`
	Bar        string `json:"bar"` // the top bar, menus, toasts
	BarText    string `json:"bar_text"`
	BarAccent  string `json:"bar_accent"` // markers on the top bar
	OK         string `json:"ok"`
	Warning    string `json:"warning"`
	Error      string `json:"error"` // also the text of destructive buttons
	Info       string `json:"info"`
}

type namedColor struct {
	name string
	v    *string
}

func (c *Colors) list() []namedColor {
	return []namedColor{{"background", &c.Background}, {"surface", &c.Surface}, {"inset", &c.Inset}, {"text", &c.Text}, {"muted", &c.Muted},
		{"border", &c.Border}, {"accent", &c.Accent}, {"accent_text", &c.AccentText}, {"bar", &c.Bar}, {"bar_text", &c.BarText},
		{"bar_accent", &c.BarAccent}, {"ok", &c.OK}, {"warning", &c.Warning}, {"error", &c.Error}, {"info", &c.Info}}
}

// Swatches are the colours that show what a theme looks like.
func (t Theme) Swatches() []string {
	c := t.Colors
	return []string{c.Background, c.Surface, c.Border, c.Accent, c.Text}
}

var hexColor = regexp.MustCompile(`^#[0-9a-f]{6}$`)

// Parse reads and checks a theme file.
func Parse(r io.Reader) (Theme, error) {
	var t Theme
	b, err := io.ReadAll(io.LimitReader(r, MaxFile+1))
	if err != nil {
		return t, errors.New("the file could not be read")
	}
	if len(b) > MaxFile {
		return t, fmt.Errorf("the file is larger than %d KB", MaxFile>>10)
	}
	dec := json.NewDecoder(bytes.NewReader(bytes.TrimPrefix(b, []byte("\xef\xbb\xbf"))))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&t); err != nil {
		return t, errors.New("this is not a theme file: " + strings.TrimPrefix(err.Error(), "json: "))
	}
	if dec.More() {
		return t, errors.New("this is not a theme file: text follows the theme")
	}
	return t, t.check()
}

// check normalises and validates the theme. Themes whose text could not be
// read are refused: the person who picks one must still find the way back.
func (t *Theme) check() error {
	if t.Version != Version {
		return fmt.Errorf("copperforge_theme must be %d", Version)
	}
	t.Name = strings.TrimSpace(t.Name)
	if t.Name == "" || utf8.RuneCountInString(t.Name) > maxName || strings.ContainsFunc(t.Name, unicode.IsControl) {
		return fmt.Errorf("name must have 1 to %d characters", maxName)
	}
	if t.Scheme != "light" && t.Scheme != "dark" {
		return errors.New(`scheme must be "light" or "dark"`)
	}
	for _, c := range t.Colors.list() {
		*c.v = strings.ToLower(strings.TrimSpace(*c.v))
		if !hexColor.MatchString(*c.v) {
			return fmt.Errorf("colors.%s must be a colour like #1a2b3c", c.name)
		}
	}
	c := t.Colors
	for _, p := range []struct {
		fg, bg, fgName, bgName string
		min                    float64
	}{
		{c.Text, c.Background, "text", "background", 4.5},
		{c.Text, c.Surface, "text", "surface", 4.5},
		{c.Text, c.Inset, "text", "inset", 4.5},
		{c.Error, c.Surface, "error", "surface", 4.5},
		{c.BarText, c.Bar, "bar_text", "bar", 4.5},
		{c.AccentText, c.Accent, "accent_text", "accent", 4.5},
		{c.Muted, c.Background, "muted", "background", 3},
		{c.Muted, c.Surface, "muted", "surface", 3},
		{c.Muted, c.Inset, "muted", "inset", 3},
	} {
		if r := Contrast(p.fg, p.bg); r < p.min {
			return fmt.Errorf("%s (%s) is hard to read on %s (%s): the contrast is %.1f, it must be at least %.1f", p.fgName, p.fg, p.bgName, p.bg, r, p.min)
		}
	}
	return nil
}

// JSON is the theme as a file.
func (t Theme) JSON() []byte {
	b, _ := json.MarshalIndent(t, "", "  ")
	return append(b, '\n')
}

// CSS is the stylesheet loaded after app.css: it sets the variables app.css
// draws with, on screens only (app.css prints in its own light colours).
// Derived shades are mixed here, so the file stays short: soft fills lie
// between a colour and the surface, and colours that app.css also writes
// text with are moved towards the text colour until they can be read.
func (t Theme) CSS() string {
	c := t.Colors
	soft := func(v string) string { return mix(c.Surface, v, .16) }
	hover := "#000000" // away from the button's text
	if Contrast(c.AccentText, "#000000") < Contrast(c.AccentText, "#ffffff") {
		hover = "#ffffff"
	}
	link := readable(c.Accent, c.Text, c.Background, c.Surface, c.Inset, soft(c.Accent))
	danger := readable(c.Error, c.Text, c.Background, c.Surface, soft(c.Error))
	onDanger := "#ffffff"
	if Contrast(danger, "#000000") > Contrast(danger, "#ffffff") {
		onDanger = "#000000"
	}
	var b strings.Builder
	b.WriteString("@media screen {\n:root {\n  color-scheme: " + t.Scheme + ";\n")
	for _, v := range [][2]string{
		{"bg", c.Background}, {"surface", c.Surface}, {"sunken", c.Inset}, {"text", c.Text}, {"muted", c.Muted},
		{"border", c.Border}, {"control", mix(c.Border, c.Text, .4)},
		{"accent", c.Accent}, {"on-accent", c.AccentText}, {"accent-hover", mix(c.Accent, hover, .15)}, {"accent-soft", soft(c.Accent)}, {"accent-text", link},
		{"second", c.Accent}, {"on-second", c.AccentText},
		{"ok", readable(c.OK, c.Text, c.Surface, soft(c.OK))}, {"ok-soft", soft(c.OK)},
		{"warn", readable(c.Warning, c.Text, c.Surface, soft(c.Warning))}, {"warn-soft", soft(c.Warning)},
		{"danger", danger}, {"danger-soft", soft(c.Error)}, {"on-danger", onDanger},
		{"info", readable(c.Info, c.Text, c.Surface, soft(c.Info))}, {"info-soft", soft(c.Info)},
		{"bar", c.Bar}, {"bar-text", c.BarText}, {"bar-muted", mix(c.BarText, c.Bar, .2)}, {"bar-line", mix(c.BarText, c.Bar, .55)}, {"bar-accent", c.BarAccent},
	} {
		b.WriteString("  --damn-" + v[0] + ": " + v[1] + ";\n")
	}
	b.WriteString("}\n}\n")
	return b.String()
}

// readable moves c towards text until it has a contrast of 4.5 on every
// background. Text itself is the last resort.
func readable(c, text string, backgrounds ...string) string {
	for share := 0.0; share < 1; share += .1 {
		v, ok := mix(c, text, share), true
		for _, bg := range backgrounds {
			ok = ok && Contrast(v, bg) >= 4.5
		}
		if ok {
			return v
		}
	}
	return text
}

// Hash changes with the stylesheet, for cache-proof addresses.
func (t Theme) Hash() string {
	h := sha256.Sum256([]byte(t.CSS()))
	return hex.EncodeToString(h[:6])
}

// rgb splits a checked #rrggbb colour.
func rgb(s string) [3]float64 {
	var out [3]float64
	for i := range out {
		n, _ := strconv.ParseUint(s[1+2*i:3+2*i], 16, 8)
		out[i] = float64(n)
	}
	return out
}

// mix moves a towards b by share (0 to 1).
func mix(a, b string, share float64) string {
	x, y := rgb(a), rgb(b)
	out := "#"
	for i := range x {
		out += fmt.Sprintf("%02x", int(math.Round(x[i]+(y[i]-x[i])*share)))
	}
	return out
}

// Contrast is the WCAG contrast ratio of two #rrggbb colours (1 to 21).
func Contrast(a, b string) float64 {
	lum := func(s string) float64 {
		c := rgb(s)
		for i, v := range c {
			if v /= 255; v <= .04045 {
				c[i] = v / 12.92
			} else {
				c[i] = math.Pow((v+.055)/1.055, 2.4)
			}
		}
		return .2126*c[0] + .7152*c[1] + .0722*c[2]
	}
	x, y := lum(a), lum(b)
	return (math.Max(x, y) + .05) / (math.Min(x, y) + .05)
}
