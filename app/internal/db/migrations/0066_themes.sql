-- Issue #175: colour themes. A user's theme is '' (Copperforge's own
-- colours), a built-in theme's key, or custom-<themes.id>; the built-in
-- administrator's is the setting theme_builtin_admin.
CREATE TABLE themes (
    id         INTEGER PRIMARY KEY,
    name       TEXT     NOT NULL UNIQUE COLLATE NOCASE,
    spec       TEXT     NOT NULL,  -- the theme as JSON (package theme)
    created_at DATETIME NOT NULL,
    updated_at DATETIME NOT NULL
);

ALTER TABLE users ADD COLUMN theme TEXT NOT NULL DEFAULT '';
