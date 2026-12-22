package localfs

import (
	"errors"
	"fmt"
	"io/fs"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/biomassa/licloud/internal/engine"
)

// trash moves a file to the desktop's trash (the freedesktop.org Trash
// specification), so file managers show it and can restore it.
func trash(path string) error {
	home, err := os.UserHomeDir()
	if err != nil {
		return err
	}
	data := os.Getenv("XDG_DATA_HOME")
	if !filepath.IsAbs(data) {
		data = filepath.Join(home, ".local", "share")
	}
	err = trashTo(filepath.Join(data, "Trash"), path, path)
	if !errors.Is(err, syscall.EXDEV) {
		return err
	}
	// Another filesystem: its own trash, at its top.
	top, err := mountTop(path)
	if err != nil {
		return err
	}
	rel, err := filepath.Rel(top, path)
	if err != nil {
		return err
	}
	return trashTo(filepath.Join(top, fmt.Sprintf(".Trash-%d", os.Getuid())), path, rel)
}

func mountTop(path string) (string, error) {
	dev := func(p string) (uint64, error) {
		i, err := os.Lstat(p)
		if err != nil {
			return 0, err
		}
		return i.Sys().(*syscall.Stat_t).Dev, nil
	}
	dir := filepath.Dir(path)
	want, err := dev(dir)
	if err != nil {
		return "", err
	}
	for dir != "/" {
		up := filepath.Dir(dir)
		if d, err := dev(up); err != nil || d != want {
			break
		}
		dir = up
	}
	return dir, nil
}

func trashTo(dir, path, record string) error {
	files, info := filepath.Join(dir, "files"), filepath.Join(dir, "info")
	for _, d := range []string{files, info} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			return err
		}
	}
	base := filepath.Base(path)
	ext := filepath.Ext(base)
	stem := strings.TrimSuffix(base, ext)
	for i := 1; ; i++ {
		name := base
		if i > 1 {
			name = fmt.Sprintf("%s.%d%s", stem, i, ext)
		}
		// Creating the info file first reserves the name.
		note := filepath.Join(info, name+".trashinfo")
		f, err := os.OpenFile(note, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
		if errors.Is(err, fs.ErrExist) {
			continue
		}
		if err != nil {
			return err
		}
		_, err = fmt.Fprintf(f, "[Trash Info]\nPath=%s\nDeletionDate=%s\n", (&url.URL{Path: record}).EscapedPath(), time.Now().Format("2006-01-02T15:04:05"))
		if cerr := f.Close(); err == nil {
			err = cerr
		}
		target := filepath.Join(files, name)
		if _, serr := os.Lstat(target); err == nil && serr == nil {
			os.Remove(note) // an orphan without info holds the name
			continue
		}
		if err == nil {
			err = os.Rename(path, target)
		}
		if err != nil {
			os.Remove(note)
			if errors.Is(err, fs.ErrNotExist) {
				return engine.ErrNotExist
			}
		}
		return err
	}
}
