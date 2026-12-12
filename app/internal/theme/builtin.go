package theme

// Builtin is a theme that comes with Copperforge.
type Builtin struct {
	Key string
	Theme
}

func builtin(key, name, scheme string, c Colors) Builtin {
	return Builtin{Key: key, Theme: Theme{Version: Version, Name: name, Scheme: scheme, Colors: c}}
}

// Builtins are the colour schemes of issue #175. Each uses its five colours
// where they can be read; the others are shades added for text, lines and
// states.
var Builtins = []Builtin{
	// 000d06, 282a29, cccccc, c26e5b, b84c33
	builtin("ember", "Ember", "dark", Colors{Background: "#000d06", Surface: "#282a29", Inset: "#000d06", Text: "#cccccc", Muted: "#a3a6a4", Border: "#4b4f4d",
		Accent: "#c26e5b", AccentText: "#000d06", Bar: "#000d06", BarText: "#cccccc", BarAccent: "#b84c33",
		OK: "#7fa98c", Warning: "#d9a05b", Error: "#e58a75", Info: "#cccccc"}),
	// dcc48e, eaefd3, b3c0a4, 505168, 27233a
	builtin("meadow", "Meadow", "light", Colors{Background: "#eaefd3", Surface: "#f7f9ec", Inset: "#dfe6cb", Text: "#27233a", Muted: "#505168", Border: "#b3c0a4",
		Accent: "#dcc48e", AccentText: "#27233a", Bar: "#27233a", BarText: "#eaefd3", BarAccent: "#dcc48e",
		OK: "#5d7d48", Warning: "#a8762a", Error: "#9c3434", Info: "#505168"}),
	// 2de1fc, 2afc98, 09e85e, 16c172, 214f4b
	builtin("neon", "Neon", "dark", Colors{Background: "#132f2d", Surface: "#214f4b", Inset: "#132f2d", Text: "#ecfff6", Muted: "#a9dccb", Border: "#16c172",
		Accent: "#2afc98", AccentText: "#132f2d", Bar: "#0c201f", BarText: "#ecfff6", BarAccent: "#2de1fc",
		OK: "#09e85e", Warning: "#ffd166", Error: "#ffb0a3", Info: "#2de1fc"}),
	// 2e1f27, 854d27, dd7230, f4c95d, e7e393
	builtin("harvest", "Harvest", "dark", Colors{Background: "#2e1f27", Surface: "#3b2933", Inset: "#2e1f27", Text: "#e7e393", Muted: "#c6b88a", Border: "#854d27",
		Accent: "#f4c95d", AccentText: "#2e1f27", Bar: "#1f141a", BarText: "#e7e393", BarAccent: "#dd7230",
		OK: "#a9c46c", Warning: "#dd7230", Error: "#ff9b7d", Info: "#e7e393"}),
	// ffb2e6, d972ff, 8447ff, 8cffda, ffffe8
	builtin("bubblegum", "Bubblegum", "light", Colors{Background: "#ffffe8", Surface: "#ffffff", Inset: "#ffe8f7", Text: "#2d1457", Muted: "#6a5590", Border: "#ffb2e6",
		Accent: "#8447ff", AccentText: "#ffffe8", Bar: "#2d1457", BarText: "#ffffe8", BarAccent: "#8cffda",
		OK: "#12906a", Warning: "#b86a00", Error: "#b5176b", Info: "#d972ff"}),
	// 01295f, 437f97, 849324, ffb30f, fd151b
	builtin("regatta", "Regatta", "dark", Colors{Background: "#01295f", Surface: "#0b3873", Inset: "#01295f", Text: "#f3f7fb", Muted: "#aac6d6", Border: "#437f97",
		Accent: "#ffb30f", AccentText: "#01295f", Bar: "#011c42", BarText: "#f3f7fb", BarAccent: "#fd151b",
		OK: "#a9bb3a", Warning: "#ffb30f", Error: "#ffa3a0", Info: "#7fc0d9"}),
}
