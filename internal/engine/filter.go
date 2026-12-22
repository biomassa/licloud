package engine

import (
	"path"
	"strings"

	"golang.org/x/text/unicode/norm"
)

// TempPrefix starts every temporary name licloud creates inside a folder.
const TempPrefix = ".licloud-"

// ignored names never sync on either side. Both scans and the watcher use the
// same list: filtering one side only would make a file look deleted there.
var ignored = []string{
	TempPrefix + "*",
	".DS_Store", "._*", // macOS droppings
	".*.icloud",                       // placeholders for files a Mac has not downloaded
	".ardia-sync-*", ".ardia-vault-*", // Ardia's staging folders
	"*.swp", "*.tmp", "*.part", "*.crdownload", "~$*", // unfinished or temporary
}

// Ignores reports whether key, or a folder above it, must not sync.
func Ignores(key string) bool {
	for _, part := range strings.Split(key, "/") {
		for _, p := range ignored {
			if ok, _ := path.Match(p, part); ok {
				return true
			}
		}
	}
	return false
}

// Key is the canonical form of a path.
func Key(p string) string { return norm.NFC.String(strings.TrimPrefix(p, "/")) }

// Fold maps names that Apple devices cannot hold side by side to one value.
func Fold(key string) string { return strings.ToLower(key) }

// Parent returns the folder of key, "" at the top.
func Parent(key string) string {
	if i := strings.LastIndexByte(key, '/'); i >= 0 {
		return key[:i]
	}
	return ""
}
