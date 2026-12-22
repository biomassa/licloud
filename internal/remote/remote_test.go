package remote

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/biomassa/licloud/internal/apple"
	"github.com/biomassa/licloud/internal/engine"
	"github.com/biomassa/licloud/internal/localfs"
	"github.com/biomassa/licloud/internal/state"
)

// cloud is iCloud Drive in memory, with its real quirks: a stale etag makes a
// trash a silent no-op, and a replace ignores etags.
type cloud struct {
	mu    sync.Mutex
	seq   int
	kids  map[string][]apple.Item
	data  map[string]string
	lists int
}

func newCloud() *cloud {
	return &cloud{kids: map[string][]apple.Item{"root": {{ID: "top", DocID: "top", Name: "Shared", Type: "folder", Etag: "t"}}, "top": {}}, data: map[string]string{}}
}
func (c *cloud) next(p string) string { c.seq++; return fmt.Sprint(p, c.seq) }
func (c *cloud) at(id string) (string, int) {
	for p, k := range c.kids {
		for i := range k {
			if k[i].ID == id {
				return p, i
			}
		}
	}
	return "", -1
}
func (c *cloud) List(_ context.Context, fs ...apple.Item) ([][]apple.Item, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.lists++
	var out [][]apple.Item
	for _, f := range fs {
		k, ok := c.kids[f.ID]
		if !ok {
			return nil, apple.ErrIncomplete
		}
		out = append(out, append([]apple.Item{}, k...))
	}
	return out, nil
}
func (c *cloud) Download(_ context.Context, f apple.Item, w io.Writer) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if strings.HasSuffix(f.Name, ".bundle") {
		return apple.ErrBundle
	}
	_, err := io.WriteString(w, c.data[f.DocID])
	return err
}
func (c *cloud) Put(_ context.Context, p apple.Item, name string, r io.Reader, size, mt int64, old *apple.Item) (apple.Item, error) {
	b, _ := io.ReadAll(r)
	c.mu.Lock()
	defer c.mu.Unlock()
	it := apple.Item{Name: name, Type: "file", Size: size, Modified: mt / 1000 * 1000, Etag: c.next("e")}
	if old != nil {
		parent, i := c.at(old.ID)
		it.ID, it.DocID, it.Name = old.ID, old.DocID, old.Name
		c.kids[parent][i] = it
	} else {
		for _, k := range c.kids[p.ID] {
			if k.Name == name {
				return it, errors.New("Uniqueness constraint violation")
			}
		}
		it.DocID = c.next("d")
		it.ID = "f" + it.DocID
		c.kids[p.ID] = append(c.kids[p.ID], it)
	}
	c.data[it.DocID] = string(b)
	return it, nil
}
func (c *cloud) Mkdir(_ context.Context, p apple.Item, name string) (apple.Item, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	id := c.next("dir")
	it := apple.Item{ID: id, DocID: id, Name: name, Type: "folder", Etag: c.next("e")}
	c.kids[p.ID] = append(c.kids[p.ID], it)
	c.kids[id] = []apple.Item{}
	return it, nil
}
func (c *cloud) take(it apple.Item) (apple.Item, bool) {
	p, i := c.at(it.ID)
	if i < 0 || c.kids[p][i].Etag != it.Etag {
		return it, false
	}
	it = c.kids[p][i]
	c.kids[p] = append(c.kids[p][:i:i], c.kids[p][i+1:]...)
	it.Etag = c.next("e")
	return it, true
}
func (c *cloud) Trash(_ context.Context, it apple.Item) (bool, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	_, ok := c.take(it)
	return ok, nil
}
func (c *cloud) Move(_ context.Context, it, d apple.Item) (apple.Item, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	it, _ = c.take(it)
	c.kids[d.ID] = append(c.kids[d.ID], it)
	return it, nil
}
func (c *cloud) Rename(_ context.Context, it apple.Item, name string) (apple.Item, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	p, i := c.at(it.ID)
	c.kids[p][i].Name, c.kids[p][i].Etag = name, c.next("e")
	return c.kids[p][i], nil
}

type machine struct {
	t    *testing.T
	root string
	e    *engine.Engine
}

func newMachine(t *testing.T, c *cloud, name string) *machine {
	dir := filepath.Join(t.TempDir(), name)
	os.Mkdir(dir, 0o755)
	f, err := localfs.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	db, err := state.Open(filepath.Join(t.TempDir(), "state.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { f.Close(); db.Close() })
	return &machine{t, dir, engine.New(f, New(c, "top", "root"), db.Pair("x"), engine.Options{Rules: engine.Rules{AskAbove: 10}})}
}

func (m *machine) sync() *engine.Result {
	m.t.Helper()
	r := m.e.Run(context.Background(), engine.Cycle{})
	if r.Err != nil || len(r.Failed) > 0 {
		m.t.Fatal(m.root, r.Err, r.Failed)
	}
	return r
}
func (m *machine) write(k, s string) {
	p := filepath.Join(m.root, k)
	os.MkdirAll(filepath.Dir(p), 0o755)
	if err := os.WriteFile(p, []byte(s), 0o644); err != nil {
		m.t.Fatal(err)
	}
}
func (m *machine) tree() map[string]string {
	out := map[string]string{}
	filepath.WalkDir(m.root, func(p string, d fs.DirEntry, err error) error {
		rel, _ := filepath.Rel(m.root, p)
		if d.IsDir() {
			out[rel+"/"] = ""
		} else {
			b, _ := os.ReadFile(p)
			out[rel] = string(b)
		}
		return err
	})
	return out
}

func TestTwoComputers(t *testing.T) {
	t.Setenv("XDG_DATA_HOME", t.TempDir())
	c := newCloud()
	a, b := newMachine(t, c, "a"), newMachine(t, c, "b")
	round := func(what string) {
		t.Helper()
		for range 3 {
			a.sync()
			b.sync()
		}
		if x, y := a.tree(), b.tree(); !maps.Equal(x, y) {
			t.Fatalf("%s:\na %v\nb %v", what, x, y)
		}
	}
	for i := range 60 {
		a.write(fmt.Sprintf("dir%d/file.txt", i), fmt.Sprint("content ", i))
	}
	a.write("chain/scope/abc.nns", "sealed")
	a.write("zero", "")
	os.MkdirAll(filepath.Join(b.root, "only/empty"), 0o755)
	round("first sync")
	if len(b.tree()) != 60*2+3+1+1+2 {
		t.Fatal(len(b.tree()), b.tree())
	}
	c.lists = 0
	a.sync()
	if c.lists > 12 { // the widest level holds 60 folders: 8 requests at once
		t.Errorf("an idle check of 65 folders took %d requests", c.lists)
	}
	b.write("dir1/file.txt", "CONTENT 1")
	os.Rename(filepath.Join(a.root, "dir2"), filepath.Join(a.root, "renamed"))
	os.RemoveAll(filepath.Join(b.root, "dir3"))
	round("edit, rename, delete")
	if a.tree()["dir1/file.txt"] != "CONTENT 1" || a.tree()["renamed/file.txt"] != "content 2" {
		t.Fatal(a.tree())
	}
	if _, ok := a.tree()["dir3/"]; ok {
		t.Fatal("the deleted folder is still there")
	}
	a.write("dir5/file.txt", "from a")
	b.write("dir5/file.txt", "from b")
	round("conflict")
	if n := strings.Count(fmt.Sprint(a.tree()), "(conflict"); n != 1 {
		t.Fatal(a.tree())
	}
}

func TestMissingFolderIsNotEmpty(t *testing.T) {
	c := newCloud()
	m := newMachine(t, c, "a")
	m.write("x", "x")
	m.sync()
	c.kids["root"][0].Name = "New name" // renamed elsewhere: still ours
	c.kids["root"][0].Etag = "t2"
	m.sync()
	c.kids["root"] = nil
	r := m.e.Run(context.Background(), engine.Cycle{})
	if !errors.Is(r.Err, ErrMissing) || m.tree()["x"] != "x" {
		t.Fatal(r)
	}
}
