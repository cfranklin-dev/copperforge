# Colour themes

Pick the colours you see Copperforge in, or add your own.

## Choose and share themes

Everyone picks the colours they see Copperforge in: administrators on **Settings** in the *Theme* card, portal users under **Theme** in the navigation. The choice belongs to the account and changes nobody else's view. *Copperforge* follows your system's light or dark mode; Ember, Meadow, Neon, Harvest, Bubblegum and Regatta keep one look. The login page always has Copperforge's own colours.

Administrators add themes under *Import and export* in the same card: export a theme, change its `name` and `colors`, and import the file. Everyone can then pick it. Importing a file with the name of an imported theme replaces that theme for everyone who uses it; deleting one gives its users Copperforge's own colours back.

```json
{
  "copperforge_theme": 1,
  "name": "My theme",
  "scheme": "dark",
  "colors": {
    "background": "#01295f", "surface": "#0b3873", "inset": "#01295f",
    "text": "#f3f7fb", "muted": "#aac6d6", "border": "#437f97",
    "accent": "#ffb30f", "accent_text": "#01295f",
    "bar": "#011c42", "bar_text": "#f3f7fb", "bar_accent": "#fd151b",
    "ok": "#a9bb3a", "warning": "#ffb30f", "error": "#ffa3a0", "info": "#7fc0d9"
  }
}
```

All fields are required and colours are written `#rrggbb`. `scheme` (`light` or `dark`) is how the browser draws its own controls. `inset` is behind code and error messages, `bar` is the top bar. A theme whose text would be hard to read is refused, and the message names the two colours: text, error text, button labels and the top bar need a contrast of 4.5, secondary text 3.
