// Package config reads and writes licloud's settings. Nothing secret is ever
// stored here.
package config

import (
	"encoding/json"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
)

// Folder is one synced folder.
type Folder struct {
	ID       string `json:"id"` // local name of the record; never reused
	RemoteID string `json:"remote_id"`
	ParentID string `json:"parent_id"`
	Path     string `json:"icloud_path"` // for display, e.g. "Documents/Work"
	Local    string `json:"local"`
}

// Config is the settings file.
type Config struct {
	AppleID       string   `json:"apple_id"`
	Base          string   `json:"base"` // where new folders go
	Paused        bool     `json:"paused"`
	Folders       []Folder `json:"folders"`
	CheckSeconds  int      `json:"check_seconds"`       // how often iCloud is checked
	ArdiaSeconds  int      `json:"ardia_check_seconds"` // the Ardia folder, while Ardia runs
	AskDeletions  int      `json:"ask_above_deletions"`
	AskLargeBytes int64    `json:"ask_above_bytes"`
}

// Default returns the settings of a new install.
func Default() Config {
	home, _ := os.UserHomeDir()
	return Config{Base: filepath.Join(home, "iCloud"), CheckSeconds: 120, ArdiaSeconds: 30, AskDeletions: 10, AskLargeBytes: 500 << 20}
}

// Clone returns a copy that shares nothing.
func (c Config) Clone() Config {
	c.Folders = append([]Folder(nil), c.Folders...)
	return c
}

// Dir returns an XDG base directory for licloud.
func Dir(env, fallback string) string {
	base := os.Getenv(env)
	if !filepath.IsAbs(base) {
		home, _ := os.UserHomeDir()
		base = filepath.Join(home, fallback)
	}
	return filepath.Join(base, "licloud")
}

// Path is the settings file.
func Path() string { return filepath.Join(Dir("XDG_CONFIG_HOME", ".config"), "config.json") }

// StatePath is the state database.
func StatePath() string { return filepath.Join(Dir("XDG_STATE_HOME", ".local/state"), "state.db") }

// Socket is the control socket the window talks to.
func Socket() string { return filepath.Join(Dir("XDG_RUNTIME_DIR", ".cache"), "control.sock") }

// Load reads the settings; a missing file gives the defaults.
func Load(path string) (Config, error) {
	c := Default()
	b, err := os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		return c, nil
	}
	if err != nil {
		return c, err
	}
	if err := json.Unmarshal(b, &c); err != nil {
		return Default(), err
	}
	c.Clamp()
	return c, nil
}

// Clamp puts every value in its safe range.
func (c *Config) Clamp() {
	c.CheckSeconds = min(max(c.CheckSeconds, 30), 3600) // never hammer Apple
	c.ArdiaSeconds = min(max(c.ArdiaSeconds, 15), 3600)
	c.AskDeletions = max(c.AskDeletions, 1)
	c.AskLargeBytes = max(c.AskLargeBytes, 0)
	if !filepath.IsAbs(c.Base) {
		c.Base = Default().Base
	}
}

// Save replaces the settings file atomically.
func (c Config) Save(path string) error {
	b, err := json.MarshalIndent(c, "", "  ")
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, append(b, '\n'), 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}

// IsArdia reports whether a folder is Ardia's sync folder, by its name on
// iCloud (the second is the app's former name).
func (f Folder) IsArdia() bool {
	n := f.Path[strings.LastIndexByte(f.Path, '/')+1:]
	return n == "Ardia Sync" || n == "Netnyahoo Sync"
}

// Overlaps reports whether two folders contain one another, on either side.
func (f Folder) Overlaps(o Folder) bool {
	in := func(a, b string) bool { return a == b || strings.HasPrefix(b, strings.TrimSuffix(a, "/")+"/") }
	return in(f.Path, o.Path) || in(o.Path, f.Path) || in(f.Local, o.Local) || in(o.Local, f.Local)
}
