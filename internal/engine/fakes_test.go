package engine

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"maps"
	"strings"
	"sync"
	"testing"
	"time"
)

func sum(s string) string { h := sha256.Sum256([]byte(s)); return hex.EncodeToString(h[:]) }

type clock struct {
	mu sync.Mutex
	t  time.Time
}

func newClock() *clock { return &clock{t: time.Unix(1_700_000_000, 0)} }
func (c *clock) now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.t
}
func (c *clock) tick(d time.Duration) { c.mu.Lock(); c.t = c.t.Add(d); c.mu.Unlock() }

type lfile struct {
	data string
	Stamp
}

type fakeLocal struct {
	mu         sync.Mutex
	c          *clock
	files      map[string]lfile
	dirs       map[string]bool
	trash      []string
	ino        uint64
	unreadable bool
	locked     string
	afterScan  func()
}

func newLocal(c *clock) *fakeLocal {
	return &fakeLocal{c: c, files: map[string]lfile{}, dirs: map[string]bool{}}
}

func parents(m map[string]bool, k string) {
	for d := Parent(k); d != ""; d = Parent(d) {
		m[d] = true
	}
}

func (l *fakeLocal) stamp(s string, mtime int64) lfile {
	l.ino++
	return lfile{s, Stamp{int64(len(s)), mtime, l.c.now().UnixNano(), l.ino}}
}

func (l *fakeLocal) put(k, s string) { // editors save through a new file
	l.mu.Lock()
	defer l.mu.Unlock()
	l.files[k] = l.stamp(s, l.c.now().UnixNano())
	parents(l.dirs, k)
}

// poke edits in place within one timestamp tick: same size, times and inode.
// Nothing but the content tells the two versions apart.
func (l *fakeLocal) poke(k, s string) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	f, ok := l.files[k]
	if now := l.c.now().UnixNano(); !ok || f.Mtime != now || f.Ctime != now || len(s) != len(f.data) {
		return false
	}
	f.data = s
	l.files[k] = f
	return true
}

func (l *fakeLocal) move(from, to string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	f := l.files[from]
	delete(l.files, from)
	f.Ctime = l.c.now().UnixNano()
	l.files[to] = f
	parents(l.dirs, to)
}
func (l *fakeLocal) del(k string)        { l.mu.Lock(); delete(l.files, k); l.mu.Unlock() }
func (l *fakeLocal) get(k string) string { l.mu.Lock(); defer l.mu.Unlock(); return l.files[k].data }
func (l *fakeLocal) has(k string) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	_, ok := l.files[k]
	return ok
}
func (l *fakeLocal) tree() map[string]string {
	l.mu.Lock()
	defer l.mu.Unlock()
	m := map[string]string{}
	for k, f := range l.files {
		m[k] = f.data
	}
	return m
}

func (l *fakeLocal) Scan(_ context.Context, _ func(string) bool) (*LocalScan, error) {
	l.mu.Lock()
	if l.unreadable {
		l.mu.Unlock()
		return nil, fmt.Errorf("permission denied")
	}
	s := &LocalScan{Files: map[string]*LocalFile{}, Dirs: maps.Clone(l.dirs)}
	for k, f := range l.files {
		if !Ignores(k) {
			s.Files[k] = &LocalFile{Key: k, Stamp: f.Stamp}
		}
	}
	hook := l.afterScan
	l.afterScan = nil
	l.mu.Unlock()
	if hook != nil {
		hook()
	}
	return s, nil
}
func (l *fakeLocal) Open(k string) (io.ReadCloser, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if k == l.locked {
		return nil, fmt.Errorf("permission denied")
	}
	f, ok := l.files[k]
	if !ok {
		return nil, ErrNotExist
	}
	return io.NopCloser(strings.NewReader(f.data)), nil
}
func (l *fakeLocal) Stat(k string) (Stamp, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	f, ok := l.files[k]
	if !ok {
		return Stamp{}, ErrNotExist
	}
	return f.Stamp, nil
}

type fakeStage struct{ bytes.Buffer }

func (s *fakeStage) Finish() (string, int64, error) { return sum(s.String()), int64(s.Len()), nil }
func (s *fakeStage) Discard()                       {}

func (l *fakeLocal) Stage() (Staged, error) { return &fakeStage{}, nil }
func (l *fakeLocal) Commit(s Staged, k string, mtime int64, replace bool) (Stamp, error) {
	if w, ok := s.(*staged); ok {
		s = w.Staged
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	if _, ok := l.files[k]; ok && !replace {
		return Stamp{}, ErrChanged
	}
	ns := mtime * 1e6
	if mtime == 0 {
		ns = l.c.now().UnixNano()
	}
	f := l.stamp(s.(*fakeStage).String(), ns)
	l.files[k] = f
	parents(l.dirs, k)
	return f.Stamp, nil
}
func (l *fakeLocal) Rename(from, to string) error {
	l.mu.Lock()
	defer l.mu.Unlock()
	f, ok := l.files[from]
	if !ok {
		return ErrNotExist
	}
	if _, ok := l.files[to]; ok {
		return ErrChanged
	}
	delete(l.files, from)
	f.Ctime = l.c.now().UnixNano()
	l.files[to] = f
	parents(l.dirs, to)
	return nil
}
func (l *fakeLocal) Trash(k string) error {
	l.mu.Lock()
	defer l.mu.Unlock()
	f, ok := l.files[k]
	if !ok {
		return ErrNotExist
	}
	delete(l.files, k)
	l.trash = append(l.trash, f.data)
	return nil
}
func (l *fakeLocal) Mkdir(k string) error {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.dirs[k] = true
	parents(l.dirs, k)
	return nil
}

func holds[V any](files map[string]V, dirs map[string]bool, k string) bool {
	for f := range files {
		if strings.HasPrefix(f, k+"/") {
			return true
		}
	}
	for d := range dirs {
		if strings.HasPrefix(d, k+"/") {
			return true
		}
	}
	return false
}

func (l *fakeLocal) Rmdir(k string) error {
	l.mu.Lock()
	defer l.mu.Unlock()
	if holds(l.files, l.dirs, k) {
		return fmt.Errorf("not empty")
	}
	delete(l.dirs, k)
	return nil
}

type rfile struct {
	data, etag, doc string
	modified        int64
}

type fakeRemote struct {
	mu                sync.Mutex
	c                 *clock
	files             map[string]rfile
	dirs              map[string]bool
	trash             []string
	seq, calls, scans int
	failUp, failDown  map[string]bool
	bundles           map[string]bool
	authAfter         int
	scanErr           error
	afterScan         func()
	onDownload        func(string)
	log               []string
}

func newRemote(c *clock) *fakeRemote {
	return &fakeRemote{c: c, files: map[string]rfile{}, dirs: map[string]bool{}, failUp: map[string]bool{}, failDown: map[string]bool{}, bundles: map[string]bool{}, authAfter: 1 << 60}
}

func (r *fakeRemote) next() string { r.seq++; return fmt.Sprintf("e%d", r.seq) }

// put is another device writing a file: same document if it exists.
func (r *fakeRemote) put(k, s string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	doc := r.files[k].doc
	if doc == "" {
		doc = "doc-" + r.next()
	}
	r.files[k] = rfile{s, r.next(), doc, r.c.now().UnixMilli()}
	parents(r.dirs, k)
}
func (r *fakeRemote) move(from, to string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	f := r.files[from]
	delete(r.files, from)
	f.etag = r.next()
	r.files[to] = f
	parents(r.dirs, to)
}
func (r *fakeRemote) del(k string)        { r.mu.Lock(); delete(r.files, k); r.mu.Unlock() }
func (r *fakeRemote) get(k string) string { r.mu.Lock(); defer r.mu.Unlock(); return r.files[k].data }
func (r *fakeRemote) has(k string) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	_, ok := r.files[k]
	return ok
}
func (r *fakeRemote) tree() map[string]string {
	r.mu.Lock()
	defer r.mu.Unlock()
	m := map[string]string{}
	for k, f := range r.files {
		m[k] = f.data
	}
	return m
}
func (r *fakeRemote) tick(what string) error {
	r.calls++
	r.log = append(r.log, what)
	if r.calls > r.authAfter {
		return fmt.Errorf("%w: expired", ErrAuth)
	}
	return nil
}
func (r *fakeRemote) file(k string) *RemoteFile {
	f := r.files[k]
	return &RemoteFile{Key: k, Size: int64(len(f.data)), Modified: f.modified, Etag: f.etag, DocID: f.doc}
}

func (r *fakeRemote) Scan(context.Context) (*RemoteScan, error) {
	r.mu.Lock()
	r.scans++
	if err := r.tick("scan"); err != nil {
		r.mu.Unlock()
		return nil, err
	}
	if r.scanErr != nil {
		r.mu.Unlock()
		return nil, r.scanErr
	}
	s := &RemoteScan{Files: map[string]*RemoteFile{}, Dirs: maps.Clone(r.dirs)}
	for k := range r.files {
		if !Ignores(k) {
			s.Files[k] = r.file(k)
		}
	}
	hook := r.afterScan
	r.afterScan = nil
	r.mu.Unlock()
	if hook != nil {
		hook()
	}
	return s, nil
}
func (r *fakeRemote) Download(_ context.Context, f *RemoteFile, w io.Writer) error {
	r.mu.Lock()
	err := r.tick("download " + f.Key)
	cur, ok := r.files[f.Key]
	hook := r.onDownload
	r.onDownload = nil
	switch {
	case err != nil:
	case r.bundles[f.Key]:
		err = ErrUnsupported
	case r.failDown[f.Key]:
		w.Write([]byte("par")) // a cut-off transfer
		err = fmt.Errorf("network error")
	case !ok:
		err = fmt.Errorf("gone")
	}
	r.mu.Unlock()
	if err != nil {
		return err
	}
	if hook != nil {
		hook(f.Key)
	}
	_, err = io.WriteString(w, cur.data)
	return err
}
func (r *fakeRemote) Upload(_ context.Context, k string, rd io.Reader, size, mtime int64, old *RemoteFile) (*RemoteFile, error) {
	b, err := io.ReadAll(rd)
	if err != nil {
		return nil, err
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if err := r.tick("upload " + k); err != nil {
		return nil, err
	}
	if r.failUp[k] || int64(len(b)) != size {
		return nil, fmt.Errorf("network error")
	}
	cur, ok := r.files[k]
	doc := "doc-" + r.next()
	if old != nil {
		if !ok || cur.doc != old.DocID || cur.etag != old.Etag {
			return nil, ErrChanged
		}
		doc = cur.doc
	} else if ok {
		return nil, ErrChanged
	}
	r.files[k] = rfile{string(b), r.next(), doc, mtime}
	parents(r.dirs, k)
	return r.file(k), nil
}
func (r *fakeRemote) Move(_ context.Context, f *RemoteFile, to string) (*RemoteFile, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if err := r.tick("move " + f.Key); err != nil {
		return nil, err
	}
	cur, ok := r.files[f.Key]
	if _, taken := r.files[to]; !ok || cur.etag != f.Etag || taken {
		return nil, ErrChanged
	}
	delete(r.files, f.Key)
	cur.etag = r.next()
	r.files[to] = cur
	parents(r.dirs, to)
	return r.file(to), nil
}
func (r *fakeRemote) Trash(_ context.Context, f *RemoteFile) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if err := r.tick("trash " + f.Key); err != nil {
		return err
	}
	cur, ok := r.files[f.Key]
	if !ok {
		return nil
	}
	if cur.etag != f.Etag {
		return ErrChanged
	}
	delete(r.files, f.Key)
	r.trash = append(r.trash, cur.data)
	return nil
}
func (r *fakeRemote) Mkdir(_ context.Context, k string) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.dirs[k] = true
	parents(r.dirs, k)
	return r.tick("mkdir " + k)
}
func (r *fakeRemote) Rmdir(_ context.Context, k string) (bool, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if holds(r.files, r.dirs, k) {
		return false, nil
	}
	delete(r.dirs, k)
	return true, r.tick("rmdir " + k)
}

type memStore struct{ s *State }

func newMem() *memStore { return &memStore{NewState()} }
func (m *memStore) Load() (*State, error) {
	c := &State{map[string]*Base{}, maps.Clone(m.s.Dirs), maps.Clone(m.s.Pending), maps.Clone(m.s.Large)}
	for k, b := range m.s.Base {
		v := *b
		c.Base[k] = &v
	}
	return c, nil
}
func (m *memStore) PutBase(b *Base) error                  { v := *b; m.s.Base[b.Key] = &v; return nil }
func (m *memStore) DeleteBase(k string) error              { delete(m.s.Base, k); return nil }
func (m *memStore) PutDir(k string) error                  { m.s.Dirs[k] = true; return nil }
func (m *memStore) DeleteDir(k string) error               { delete(m.s.Dirs, k); return nil }
func (m *memStore) SetPending(p map[string]Deletion) error { m.s.Pending = maps.Clone(p); return nil }
func (m *memStore) SetLarge(k string, a Answer) error      { m.s.Large[k] = a; return nil }

type world struct {
	t *testing.T
	c *clock
	l *fakeLocal
	r *fakeRemote
	s *memStore
	e *Engine
	o Options
}

func setup(t *testing.T, n int, rules Rules) *world {
	c := newClock()
	w := &world{t: t, c: c, l: newLocal(c), r: newRemote(c), s: newMem()}
	if rules.AskAbove == 0 {
		rules.AskAbove = 10
	}
	w.o = Options{Rules: rules, Workers: 1, Now: c.now}
	w.restart()
	for i := range n {
		w.l.put(fmt.Sprintf("n%d.md", i), fmt.Sprintf("note %d", i))
	}
	if n > 0 {
		w.ok()
		c.tick(10 * time.Second)
		w.ok() // settle files hashed in the tick they were written
		c.tick(10 * time.Second)
	}
	return w
}

func (w *world) restart()     { w.e = New(w.l, w.r, w.s, w.o) }
func (w *world) run() *Result { return w.e.Run(context.Background(), Cycle{}) }
func (w *world) ok() *Result {
	w.t.Helper()
	r := w.run()
	if r.Err != nil || len(r.Failed) > 0 {
		w.t.Fatalf("cycle: %v %v", r.Err, r.Failed)
	}
	return r
}
func (w *world) same() {
	w.t.Helper()
	if l, r := w.l.tree(), w.r.tree(); !maps.Equal(l, r) {
		w.t.Fatalf("the sides differ:\nhere   %v\nicloud %v", l, r)
	}
}
