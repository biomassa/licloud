// Package localfs is the engine's view of a folder on this computer.
package localfs

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"hash"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"syscall"
	"time"

	"golang.org/x/sys/unix"

	"github.com/biomassa/licloud/internal/engine"
)

// FS is one synced folder. Everything goes through an os.Root, so neither a
// name from iCloud nor a symlink can reach outside it.
type FS struct {
	path string
	root *os.Root

	mu    sync.Mutex
	names map[string]string // key -> name on disk, where they differ (NFD)
}

// Open opens an existing folder. It does not create it: a missing folder must
// never look like an empty one.
func Open(path string) (*FS, error) {
	r, err := os.OpenRoot(path)
	if err != nil {
		return nil, err
	}
	return &FS{path: path, root: r, names: map[string]string{}}, nil
}

// Close releases the folder.
func (f *FS) Close() error { return f.root.Close() }

func (f *FS) name(key string) string {
	f.mu.Lock()
	defer f.mu.Unlock()
	if n, ok := f.names[key]; ok {
		return n
	}
	// A new file in a folder whose real name is decomposed goes into that folder.
	for d := engine.Parent(key); d != ""; d = engine.Parent(d) {
		if n, ok := f.names[d]; ok {
			return n + key[len(d):]
		}
	}
	return key
}

func stampOf(i fs.FileInfo) engine.Stamp {
	st := i.Sys().(*syscall.Stat_t)
	return engine.Stamp{Size: st.Size, Mtime: st.Mtim.Nano(), Ctime: st.Ctim.Nano(), Ino: st.Ino}
}

func gone(err error) error {
	if errors.Is(err, fs.ErrNotExist) || errors.Is(err, syscall.ENOTDIR) {
		return engine.ErrNotExist
	}
	return err
}

// Scan implements engine.Local.
func (f *FS) Scan(ctx context.Context, tracked func(string) bool) (*engine.LocalScan, error) {
	// The folder may have been replaced or unmounted since it was opened.
	now, err := os.Stat(f.path)
	if err != nil {
		return nil, err
	}
	if opened, err := f.root.Stat("."); err != nil || !os.SameFile(opened, now) {
		return nil, errors.New("the folder was replaced; it must be opened again")
	}
	s := &engine.LocalScan{Files: map[string]*engine.LocalFile{}, Dirs: map[string]bool{}}
	names, seen := map[string]string{}, map[string]bool{}
	refuse := func(key, why string) {
		s.Skipped = append(s.Skipped, engine.Skipped{Key: key, Reason: why})
	}
	var walk func(dir string) error
	walk = func(dir string) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		d, err := f.root.Open(dir)
		if err != nil {
			return err
		}
		entries, err := d.ReadDir(-1)
		d.Close()
		if err != nil {
			return err
		}
		for _, e := range entries {
			name := e.Name()
			if dir != "." {
				name = dir + "/" + name
			}
			key := engine.Key(name)
			if engine.Ignores(key) {
				continue
			}
			if seen[key] {
				delete(s.Files, key)
				delete(s.Dirs, key)
				refuse(key, "two names here differ only in how accents are stored")
				continue
			}
			seen[key] = true
			if name != key {
				names[key] = name
			}
			switch t := e.Type(); {
			case t.IsDir():
				s.Dirs[key] = true
				if err := walk(name); err != nil {
					if errors.Is(gone(err), engine.ErrNotExist) {
						delete(s.Dirs, key) // deleted while scanning
						continue
					}
					return err
				}
			case t.IsRegular():
				i, err := e.Info()
				if errors.Is(gone(err), engine.ErrNotExist) {
					continue
				}
				if err != nil {
					return err
				}
				s.Files[key] = &engine.LocalFile{Key: key, Stamp: stampOf(i)}
			case t&fs.ModeSymlink != 0:
				refuse(key, "a symbolic link")
			default:
				refuse(key, "not a regular file")
			}
		}
		return nil
	}
	if err := walk("."); err != nil {
		return nil, err
	}
	collide(s, tracked, refuse)
	f.mu.Lock()
	f.names = names
	f.mu.Unlock()
	return s, nil
}

// collide refuses files whose names differ only in letter case, which Apple
// devices cannot hold side by side. The one already synced is kept.
func collide(s *engine.LocalScan, tracked func(string) bool, refuse func(string, string)) {
	first := map[string]string{}
	keys := make([]string, 0, len(s.Files))
	for k := range s.Files {
		keys = append(keys, k)
	}
	slices.SortFunc(keys, func(a, b string) int {
		if ta, tb := tracked(a), tracked(b); ta != tb {
			if ta {
				return -1
			}
			return 1
		}
		return strings.Compare(a, b)
	})
	for _, k := range keys {
		if kept, ok := first[engine.Fold(k)]; ok {
			delete(s.Files, k)
			refuse(k, "differs only in letter case from "+kept)
		} else {
			first[engine.Fold(k)] = k
		}
	}
}

// Open implements engine.Local.
func (f *FS) Open(key string) (io.ReadCloser, error) {
	h, err := f.root.OpenFile(f.name(key), os.O_RDONLY|unix.O_NOFOLLOW|unix.O_NONBLOCK, 0)
	if err != nil {
		return nil, gone(err)
	}
	if i, err := h.Stat(); err != nil || !i.Mode().IsRegular() {
		h.Close()
		return nil, fmt.Errorf("%s is not a regular file", key)
	}
	return h, nil
}

// Stat implements engine.Local.
func (f *FS) Stat(key string) (engine.Stamp, error) {
	i, err := f.root.Lstat(f.name(key))
	if err != nil {
		return engine.Stamp{}, gone(err)
	}
	if !i.Mode().IsRegular() {
		return engine.Stamp{}, fmt.Errorf("%s is not a regular file", key)
	}
	return stampOf(i), nil
}

type stage struct {
	fs   *FS
	name string
	f    *os.File
	h    hash.Hash
	n    int64
	done bool
}

// Stage implements engine.Local. The temporary file sits at the top of the
// synced folder: on the same filesystem, so putting it in place is one rename.
func (f *FS) Stage() (engine.Staged, error) {
	name := engine.TempPrefix + "tmp-" + strings.ToLower(rand.Text())
	h, err := f.root.OpenFile(name, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return nil, err
	}
	return &stage{fs: f, name: name, f: h, h: sha256.New()}, nil
}

func (s *stage) Write(p []byte) (int, error) {
	n, err := s.f.Write(p)
	s.h.Write(p[:n])
	s.n += int64(n)
	return n, err
}

func (s *stage) Finish() (string, int64, error) {
	err := s.f.Sync()
	if cerr := s.f.Close(); err == nil {
		err = cerr
	}
	return hex.EncodeToString(s.h.Sum(nil)), s.n, err
}

func (s *stage) Discard() {
	if !s.done {
		s.done = true
		s.f.Close()
		s.fs.root.Remove(s.name)
	}
}

// The engine wraps a Staged; Unwrap gives the original back.
type unwrapper interface{ Unwrap() engine.Staged }

// Commit implements engine.Local.
func (f *FS) Commit(in engine.Staged, key string, mtimeMS int64, replace bool) (engine.Stamp, error) {
	if u, ok := in.(unwrapper); ok {
		in = u.Unwrap()
	}
	s := in.(*stage)
	to := f.name(key)
	if err := f.parent(to); err != nil {
		return engine.Stamp{}, err
	}
	mode := fs.FileMode(0o644) // the usual result of umask 022
	if replace {
		if i, err := f.root.Lstat(to); err == nil && i.Mode().IsRegular() {
			mode = i.Mode().Perm() // keep, for example, an executable bit
		}
	}
	if err := f.root.Chmod(s.name, mode); err != nil {
		return engine.Stamp{}, err
	}
	if mtimeMS > 0 {
		if err := f.root.Chtimes(s.name, time.Time{}, time.UnixMilli(mtimeMS)); err != nil {
			return engine.Stamp{}, err
		}
	}
	var err error
	if replace {
		err = f.root.Rename(s.name, to)
	} else {
		err = f.renameNew(s.name, to)
	}
	if err != nil {
		return engine.Stamp{}, err
	}
	s.done = true
	return f.Stat(key)
}

func (f *FS) parent(name string) error {
	if d := engine.Parent(name); d != "" {
		return f.root.MkdirAll(d, 0o755)
	}
	return nil
}

// renameNew renames without ever replacing an existing file.
func (f *FS) renameNew(from, to string) error {
	open := func(name string) (*os.File, string, error) {
		dir := engine.Parent(name)
		if dir == "" {
			dir = "."
		}
		d, err := f.root.Open(dir)
		return d, filepath.Base(name), err
	}
	a, an, err := open(from)
	if err != nil {
		return gone(err)
	}
	defer a.Close()
	b, bn, err := open(to)
	if err != nil {
		return gone(err)
	}
	defer b.Close()
	err = unix.Renameat2(int(a.Fd()), an, int(b.Fd()), bn, unix.RENAME_NOREPLACE)
	switch {
	case errors.Is(err, unix.EEXIST):
		return fmt.Errorf("%s already exists: %w", to, engine.ErrChanged)
	case errors.Is(err, unix.EINVAL): // a filesystem without NOREPLACE
		if _, serr := f.root.Lstat(to); serr == nil {
			return fmt.Errorf("%s already exists: %w", to, engine.ErrChanged)
		}
		return f.root.Rename(from, to)
	}
	return gone(err)
}

// Rename implements engine.Local.
func (f *FS) Rename(from, to string) error {
	src, dst := f.name(from), f.name(to)
	if err := f.parent(dst); err != nil {
		return err
	}
	if err := f.renameNew(src, dst); err != nil {
		return err
	}
	f.mu.Lock()
	delete(f.names, from)
	f.mu.Unlock()
	return nil
}

// Mkdir implements engine.Local.
func (f *FS) Mkdir(key string) error { return f.root.MkdirAll(f.name(key), 0o755) }

// Rmdir implements engine.Local.
func (f *FS) Rmdir(key string) error {
	name := f.name(key)
	if i, err := f.root.Lstat(name); err != nil || !i.IsDir() {
		return fmt.Errorf("%s is not a folder", key)
	}
	return f.root.Remove(name) // refuses a folder that is not empty
}

// Trash implements engine.Local.
func (f *FS) Trash(key string) error {
	return trash(filepath.Join(f.path, f.name(key)))
}

// CleanUp removes temporary files left by a crash. Call it before syncing.
func (f *FS) CleanUp() {
	d, err := f.root.Open(".")
	if err != nil {
		return
	}
	defer d.Close()
	list, _ := d.Readdirnames(-1)
	for _, n := range list {
		if strings.HasPrefix(n, engine.TempPrefix+"tmp-") {
			f.root.Remove(n)
		}
	}
}
