package localfs

import (
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/biomassa/licloud/internal/engine"
)

func open(t *testing.T) (*FS, string) {
	d := t.TempDir()
	t.Setenv("XDG_DATA_HOME", filepath.Join(d, "data"))
	root := filepath.Join(d, "sync")
	os.Mkdir(root, 0o755)
	f, err := Open(root)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { f.Close() })
	return f, root
}

func write(t *testing.T, root, name, s string) {
	t.Helper()
	p := filepath.Join(root, name)
	os.MkdirAll(filepath.Dir(p), 0o755)
	if err := os.WriteFile(p, []byte(s), 0o644); err != nil {
		t.Fatal(err)
	}
}

func scan(t *testing.T, f *FS, tracked ...string) *engine.LocalScan {
	t.Helper()
	s, err := f.Scan(context.Background(), func(k string) bool {
		for _, x := range tracked {
			if x == k {
				return true
			}
		}
		return false
	})
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func commit(t *testing.T, f *FS, key, s string, replace bool) (engine.Stamp, error) {
	t.Helper()
	st, err := f.Stage()
	if err != nil {
		t.Fatal(err)
	}
	defer st.Discard()
	io.WriteString(st, s)
	if _, n, err := st.Finish(); err != nil || n != int64(len(s)) {
		t.Fatal(n, err)
	}
	return f.Commit(st, key, 1_600_000_000_000, replace)
}

func TestScan(t *testing.T) {
	f, root := open(t)
	const nfd, nfc = "Cafe\u0301", "Caf\u00e9"
	for _, n := range []string{"a.md", "back\\slash.md", nfd + "/x.md", ".DS_Store", ".ardia-sync-staging-1/tmp", "Note.md", "note.md", "sub/.env"} {
		write(t, root, n, n)
	}
	os.Mkdir(filepath.Join(root, "empty"), 0o755)
	os.Symlink("/etc", filepath.Join(root, "link"))
	s := scan(t, f, "note.md")
	for _, k := range []string{"a.md", "back\\slash.md", nfc + "/x.md", "note.md", "sub/.env"} {
		if s.Files[k] == nil {
			t.Error("missing", k)
		}
	}
	if len(s.Files) != 5 || len(s.Skipped) != 2 || !s.Dirs["empty"] || !s.Dirs[nfc] || s.Dirs["link"] {
		t.Fatal(s.Files, s.Skipped, s.Dirs)
	}
	r, err := f.Open(nfc + "/x.md")
	if err != nil {
		t.Fatal(err)
	}
	r.Close()
	if _, err := commit(t, f, nfc+"/new.md", "n", false); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(root, nfd, "new.md")); err != nil {
		t.Fatal("a second folder was made instead of using the existing one")
	}
}

func TestUnreadableFolderFailsTheScan(t *testing.T) {
	if os.Getuid() == 0 {
		t.Skip("root reads everything")
	}
	f, root := open(t)
	write(t, root, "p/x.md", "x")
	os.Chmod(filepath.Join(root, "p"), 0)
	defer os.Chmod(filepath.Join(root, "p"), 0o755)
	if _, err := f.Scan(context.Background(), func(string) bool { return false }); err == nil {
		t.Fatal("files vanished silently")
	}
}

func TestReplacedRootFailsTheScan(t *testing.T) {
	f, root := open(t)
	os.Rename(root, root+".old")
	if _, err := f.Scan(context.Background(), func(string) bool { return false }); err == nil {
		t.Fatal("missing root")
	}
	os.Mkdir(root, 0o755)
	if _, err := f.Scan(context.Background(), func(string) bool { return false }); err == nil {
		t.Fatal("another folder took its place")
	}
	if _, err := Open(root + "/none"); err == nil {
		t.Fatal("opened a missing folder")
	}
}

func TestCommit(t *testing.T) {
	f, root := open(t)
	st, err := commit(t, f, "d/run.sh", "one", false)
	if err != nil || st.Mtime != 1_600_000_000_000*1e6 {
		t.Fatal(st, err)
	}
	if _, err := commit(t, f, "d/run.sh", "two", false); !errors.Is(err, engine.ErrChanged) {
		t.Fatal("overwrote a file", err)
	}
	os.Chmod(filepath.Join(root, "d/run.sh"), 0o755)
	if _, err := commit(t, f, "d/run.sh", "two", true); err != nil {
		t.Fatal(err)
	}
	i, _ := os.Stat(filepath.Join(root, "d/run.sh"))
	b, _ := os.ReadFile(filepath.Join(root, "d/run.sh"))
	if string(b) != "two" || i.Mode().Perm() != 0o755 {
		t.Fatal(string(b), i.Mode())
	}
	left, _ := filepath.Glob(filepath.Join(root, ".licloud-*"))
	if len(left) != 0 {
		t.Fatal("left behind", left)
	}
	write(t, root, ".licloud-tmp-old", "crash")
	f.CleanUp()
	if left, _ = filepath.Glob(filepath.Join(root, ".licloud-*")); len(left) != 0 {
		t.Fatal("not cleaned", left)
	}
}

func TestNothingEscapesTheFolder(t *testing.T) {
	f, root := open(t)
	out := filepath.Join(filepath.Dir(root), "outside")
	os.Mkdir(out, 0o755)
	os.Symlink(out, filepath.Join(root, "link"))
	for _, k := range []string{"../evil", "link/evil", "a/../../evil"} {
		if _, err := commit(t, f, k, "x", false); err == nil {
			t.Error("wrote", k)
		}
	}
	write(t, root, "secret", "")
	os.Remove(filepath.Join(root, "secret"))
	os.Symlink("/etc/passwd", filepath.Join(root, "secret"))
	if _, err := f.Open("secret"); err == nil {
		t.Error("followed a symlink")
	}
	if l, _ := os.ReadDir(out); len(l) != 0 {
		t.Error("something was written outside")
	}
}

func TestRenameRmdirTrash(t *testing.T) {
	f, root := open(t)
	write(t, root, "a b%.md", "1")
	write(t, root, "b.md", "2")
	if err := f.Rename("a b%.md", "b.md"); !errors.Is(err, engine.ErrChanged) {
		t.Fatal(err)
	}
	if err := f.Rename("a b%.md", "n/a b%.md"); err != nil {
		t.Fatal(err)
	}
	if f.Rmdir("n") == nil {
		t.Fatal("removed a folder with a file in it")
	}
	if err := f.Trash("n/a b%.md"); err != nil {
		t.Fatal(err)
	}
	if err := f.Trash("n/a b%.md"); !errors.Is(err, engine.ErrNotExist) {
		t.Fatal(err)
	}
	write(t, root, "n/a b%.md", "again")
	if err := f.Trash("n/a b%.md"); err != nil {
		t.Fatal(err)
	}
	if err := f.Rmdir("n"); err != nil {
		t.Fatal(err)
	}
	tr := filepath.Join(filepath.Dir(root), "data/Trash")
	for _, n := range []string{"files/a b%.md", "files/a b%.2.md"} {
		if _, err := os.Stat(filepath.Join(tr, n)); err != nil {
			t.Error(err)
		}
	}
	b, _ := os.ReadFile(filepath.Join(tr, "info/a b%.md.trashinfo"))
	if !strings.Contains(string(b), "Path="+strings.ReplaceAll(root, " ", "%20")+"/n/a%20b%25.md\n") {
		t.Error(string(b))
	}
	if _, err := f.Stat("n/a b%.md"); !errors.Is(err, engine.ErrNotExist) {
		t.Error(err)
	}
}
