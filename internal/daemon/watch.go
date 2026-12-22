package daemon

import (
	"io/fs"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/fsnotify/fsnotify"

	"github.com/biomassa/licloud/internal/engine"
)

// watcher reports user changes below one folder. It sleeps in the kernel until
// something happens.
type watcher struct {
	root   string
	w      *fsnotify.Watcher
	change func(after time.Duration)

	mu   sync.Mutex
	ours map[string]time.Time // paths the engine is writing
}

const echo = 5 * time.Second

func watch(root string, change func(after time.Duration)) (*watcher, error) {
	fw, err := fsnotify.NewWatcher()
	if err != nil {
		return nil, err
	}
	w := &watcher{root: root, w: fw, change: change, ours: map[string]time.Time{}}
	if err := w.add(root); err != nil {
		fw.Close()
		return nil, err
	}
	go w.loop()
	return w, nil
}

func (w *watcher) key(path string) string {
	rel, err := filepath.Rel(w.root, path)
	if err != nil || rel == "." {
		return ""
	}
	return engine.Key(rel)
}

func (w *watcher) add(dir string) error {
	return filepath.WalkDir(dir, func(p string, d fs.DirEntry, err error) error {
		if err != nil || !d.IsDir() {
			return nil // gone again, or a file
		}
		if k := w.key(p); k != "" && engine.Ignores(k) {
			return filepath.SkipDir
		}
		return w.w.Add(p)
	})
}

// wrote marks a path as changed by the engine.
func (w *watcher) wrote(key string) {
	now := time.Now()
	w.mu.Lock()
	defer w.mu.Unlock()
	if len(w.ours) > 1000 {
		for k, t := range w.ours {
			if now.Sub(t) > echo {
				delete(w.ours, k)
			}
		}
	}
	w.ours[key] = now
	for d := engine.Parent(key); d != ""; d = engine.Parent(d) {
		w.ours[d] = now
	}
}

func (w *watcher) mine(key string) bool {
	w.mu.Lock()
	defer w.mu.Unlock()
	t, ok := w.ours[key]
	return ok && time.Since(t) < echo
}

func (w *watcher) loop() {
	for {
		select {
		case e, ok := <-w.w.Events:
			if !ok {
				return
			}
			k := w.key(e.Name)
			if e.Op == fsnotify.Chmod || k == "" || engine.Ignores(k) {
				continue // metadata only: reacting could loop with another watcher
			}
			if e.Has(fsnotify.Create) {
				w.add(e.Name)
			}
			if w.mine(k) {
				// Most likely our own write. Look once it can no longer be, in
				// case the user changed the same file right after it.
				w.change(echo)
			} else {
				w.change(quiet)
			}
		case _, ok := <-w.w.Errors:
			if !ok {
				return
			}
			w.change(quiet) // events were lost: look at everything
		}
	}
}

func (w *watcher) close() { w.w.Close() }

func tidy(p string) string { return strings.TrimSuffix(filepath.Clean(p), "/") }
