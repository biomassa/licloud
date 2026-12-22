//go:build fake

package daemon

import (
	"context"
	"fmt"
	"io"
	"log"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/biomassa/licloud/internal/apple"
	"github.com/biomassa/licloud/internal/config"
	"github.com/biomassa/licloud/internal/state"
)

type rig struct {
	t     *testing.T
	d     *Daemon
	f     *apple.Fake
	store *apple.MemStore
	dir   string
	stop  func()
}

func start(t *testing.T, code string) *rig {
	t.Setenv("XDG_DATA_HOME", t.TempDir())
	r := &rig{t: t, f: apple.NewFake(t.Errorf), store: &apple.MemStore{}, dir: t.TempDir()}
	r.f.Seed(code, "Ardia Sync", "Documents")
	r.boot()
	t.Cleanup(func() { r.stop() })
	return r
}

func (r *rig) boot() {
	db, err := state.Open(filepath.Join(r.dir, "state.db"))
	if err != nil {
		r.t.Fatal(err)
	}
	r.d, err = New(filepath.Join(r.dir, "config.json"), db, func(id string) (*apple.Auth, error) { return r.f.Open(id, r.store) }, nil)
	if err != nil {
		r.t.Fatal(err)
	}
	r.d.log = log.New(io.Discard, "", 0)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { r.d.Run(ctx); close(done) }()
	r.stop = func() { cancel(); <-done; db.Close() }
}

func (r *rig) until(what string, ok func(Status) bool) Status {
	r.t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	rev := -1
	for {
		s := r.d.Wait(ctx, rev)
		if ok(s) {
			return s
		}
		if ctx.Err() != nil {
			r.t.Fatalf("timed out waiting for %s: %+v", what, s)
		}
		rev = s.Rev
	}
}

func (r *rig) add(name string) string {
	r.t.Helper()
	local := r.addOnly(name)
	r.until(name+" checked", func(s Status) bool { return s.Folders[len(s.Folders)-1].Checked > 0 })
	return local
}

func (r *rig) addOnly(name string) string {
	r.t.Helper()
	top, err := r.d.Browse(context.Background(), "")
	if err != nil {
		r.t.Fatal(err)
	}
	for _, e := range top {
		if e.Name == name {
			local := filepath.Join(r.dir, "iCloud", name)
			if err := r.d.AddFolder(config.Folder{RemoteID: e.ID, ParentID: e.Parent, Path: name, Local: local}); err != nil {
				r.t.Fatal(err)
			}
			return local
		}
	}
	r.t.Fatal("no folder", name)
	return ""
}

func idle(s Status) bool { return s.Mode == Idle }

func TestFromSignInToSync(t *testing.T) {
	r := start(t, "123456")
	bg := context.Background()
	r.f.PutFile("Documents/Work", "plan.txt", "from the Mac")
	if s := r.d.Status(); s.Mode != SignedOut {
		t.Fatal(s.Mode)
	}
	need, err := r.d.SignIn(bg, "me@example.com", "hunter2")
	if !need || err != nil {
		t.Fatal(need, err)
	}
	if _, hint, err := r.d.RequestCode(bg, false); err != nil || hint == "" {
		t.Fatal(hint, err)
	}
	if ok, err := r.d.SubmitCode(bg, "000000"); ok || err != nil {
		t.Fatal(ok, err)
	}
	if ok, err := r.d.SubmitCode(bg, "123456"); !ok || err != nil {
		t.Fatal(ok, err)
	}
	local := r.add("Documents")
	if b, _ := os.ReadFile(filepath.Join(local, "Work/plan.txt")); string(b) != "from the Mac" {
		t.Fatalf("%q", b)
	}
	// A local edit travels by itself, without waiting for the regular check.
	os.WriteFile(filepath.Join(local, "note.txt"), []byte("typed here"), 0o644)
	end := time.Now().Add(10 * time.Second)
	for r.f.Files("Documents")["note.txt"] != "typed here" {
		if time.Now().After(end) {
			t.Fatal("the edit was not noticed")
		}
		time.Sleep(50 * time.Millisecond)
	}
	r.until("idle", idle)
	if err := r.d.AddFolder(config.Folder{RemoteID: "x", ParentID: "y", Path: "Other", Local: local + "/Work"}); err == nil {
		t.Fatal("overlapping folders were accepted")
	}
	b, _ := os.ReadFile(filepath.Join(r.dir, "config.json"))
	if strings.Contains(string(b), "hunter2") || strings.Contains(string(b), "trust") || strings.Contains(string(r.store.B()), "hunter2") {
		t.Fatal("a secret was written")
	}

	// A restart needs neither password nor code.
	r.stop()
	before := r.f.Count("signin")
	r.boot()
	r.until("checked after restart", func(s Status) bool { return idle(s) && s.Checked > 0 })
	if r.f.Count("signin") != before {
		t.Fatal("signed in again")
	}
	if ev, _ := r.d.Recent(10); len(ev) != 2 {
		t.Fatal(ev)
	}
}

func signIn(t *testing.T, r *rig) {
	t.Helper()
	if need, err := r.d.SignIn(context.Background(), "me@example.com", "pw"); need || err != nil {
		t.Fatal(need, err)
	}
}

func TestQuestionsAndPause(t *testing.T) {
	r := start(t, "")
	signIn(t, r)
	for i := range 30 {
		r.f.PutFile("Documents", fmt.Sprintf("a%d", i), "x")
	}
	local := r.add("Documents")
	id := r.d.Status().Folders[0].ID
	count := func() int { l, _ := os.ReadDir(local); return len(l) }
	r.f.DeleteFiles("Documents", "a1") // 11 files
	r.d.SyncNow()
	s := r.until("a question", func(s Status) bool { return s.Mode == Question })
	if len(s.Folders[0].Deletions) != 11 || count() != 30 {
		t.Fatal(len(s.Folders[0].Deletions), count())
	}
	if err := r.d.AnswerDeletions(id, false); err != nil {
		t.Fatal(err)
	}
	r.until("restored", idle)
	if len(r.f.Files("Documents")) != 30 {
		t.Fatal("not copied back")
	}
	r.d.SetPaused(true)
	r.f.DeleteFiles("Documents", "a2") // 11 files
	time.Sleep(100 * time.Millisecond)
	if s := r.d.Status(); s.Mode != Paused || count() != 30 {
		t.Fatal(s.Mode)
	}
	r.stop()
	r.boot()
	time.Sleep(50 * time.Millisecond)
	if s := r.d.Status(); s.Mode != Paused {
		t.Fatal("a restart ended the pause")
	}
	r.d.SetPaused(false)
	r.until("a second question", func(s Status) bool { return s.Mode == Question })
	r.d.AnswerDeletions(id, true)
	r.until("deleted", idle)
	if count() != 19 {
		t.Fatal(count())
	}
	if err := r.d.RemoveFolder(id); err != nil || count() != 19 || len(r.f.Files("Documents")) != 19 {
		t.Fatal("removing a folder from the list touched its files", err)
	}
}

func TestExpiryAndOutage(t *testing.T) {
	r := start(t, "")
	signIn(t, r)
	r.add("Ardia Sync")
	r.f.Expire(true)
	r.f.PutFile("Ardia Sync", "x.nns", "sealed")
	r.d.SyncNow()
	r.until("silent renewal", func(s Status) bool { return idle(s) && fileIs(r, "x.nns", "sealed") })
	r.f.SetOffline(true)
	r.d.SyncNow()
	r.until("offline", func(s Status) bool { return s.Mode == Offline })
	r.f.SetOffline(false)
	r.d.SyncNow()
	r.until("back", idle)

	passwords := r.f.Count("signin/complete")
	r.f.Expire(false)
	r.d.SyncNow()
	if s := r.until("signed out", func(s Status) bool { return s.Mode == SignedOut }); !s.Ended {
		t.Fatal("not marked as ended by Apple")
	}
	n := r.f.Count("")
	time.Sleep(200 * time.Millisecond)
	if r.f.Count("") != n || r.f.Count("signin/complete") != passwords {
		t.Fatal("kept contacting Apple after the session ended")
	}
	r.f.PutFile("Ardia Sync", "y.nns", "later")
	signIn(t, r)
	r.until("synced again", func(s Status) bool { return idle(s) && fileIs(r, "y.nns", "later") })
}

func fileIs(r *rig, name, want string) bool {
	b, _ := os.ReadFile(filepath.Join(r.dir, "iCloud/Ardia Sync", name))
	return string(b) == want
}

func TestMovingFolders(t *testing.T) {
	r := start(t, "")
	signIn(t, r)
	bg := context.Background()
	if err := r.d.SetBase(bg, filepath.Join(r.dir, "iCloud"), false); err != nil {
		t.Fatal(err)
	}
	r.f.PutFile("Documents/Work", "a", "1")
	r.add("Documents")
	id := r.d.Status().Folders[0].ID
	r.until("idle", idle)
	loads := r.f.Count("by_id")
	os.MkdirAll(filepath.Join(r.dir, "taken"), 0o755)
	if r.d.MoveFolder(bg, id, filepath.Join(r.dir, "taken")) == nil || r.d.MoveFolder(bg, id, filepath.Join(r.dir, "iCloud/Documents/in")) == nil {
		t.Fatal("accepted a bad target")
	}
	was := r.d.Status().Base
	os.MkdirAll(filepath.Join(r.dir, "busy/Documents"), 0o755)
	for _, bad := range []string{"iCloud/Documents", "iCloud/Documents/Work", "busy"} {
		if r.d.SetBase(bg, filepath.Join(r.dir, bad), true) == nil || r.d.Status().Base != was {
			t.Fatal("accepted a base that cannot work", bad)
		}
	}
	if err := r.d.SetBase(bg, filepath.Join(r.dir, "new base"), true); err != nil {
		t.Fatal(err)
	}
	at := filepath.Join(r.dir, "new base/Documents")
	if r.d.Status().Folders[0].Local != at {
		t.Fatal(r.d.Status().Folders[0].Local)
	}
	r.f.PutFile("Documents", "b", "2")
	r.d.SyncNow()
	r.until("synced in the new place", func(Status) bool { b, _ := os.ReadFile(filepath.Join(at, "b")); return string(b) == "2" })
	r.until("idle", idle)
	if n := r.f.Count("by_id") - loads; n != 1 || len(r.f.Files("Documents/Work")) != 1 {
		t.Fatal("transferred again", n)
	}
	r.d.SignOut()
	if s := r.d.Status(); s.Mode != SignedOut || s.Ended {
		t.Fatal("signing out on purpose looks like Apple did it")
	}
}

func TestDeletionRightAfterDownloadIsNoticed(t *testing.T) {
	r := start(t, "")
	signIn(t, r)
	for i := range 12 {
		r.f.PutFile("Documents", fmt.Sprintf("a%d", i), "x")
	}
	r.f.PutFile("Documents", "keep", "x")
	local := r.add("Documents")
	for i := range 12 {
		os.Remove(filepath.Join(local, fmt.Sprintf("a%d", i)))
	}
	r.until("the question, long before the next regular check", func(s Status) bool { return s.Mode == Question })
}

func TestPassingServerErrorIsNotAFailure(t *testing.T) {
	r := start(t, "")
	signIn(t, r)
	local := r.add("Documents")
	r.f.SetShaky(1)
	os.WriteFile(filepath.Join(local, "big.bin"), []byte("stored anyway"), 0o644)
	r.until("the error", func(s Status) bool {
		if s.Mode == Problem || len(s.Folders[0].Failed) > 0 {
			t.Fatal("shown as a failure")
		}
		return s.Mode == Syncing && s.Folders[0].Total == 0
	})
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	for s := r.d.Status(); s.Mode != Idle; s = r.d.Wait(ctx, s.Rev) {
		if ctx.Err() != nil || s.Mode == Problem {
			t.Fatal("did not recover", s)
		}
	}
	if fs := r.f.Files("Documents"); len(fs) != 1 || fs["big.bin"] != "stored anyway" {
		t.Fatal("duplicated or lost", fs)
	}
}

// A slow folder must not keep the ones after it waiting.
func TestNextIsFair(t *testing.T) {
	now := time.Now()
	ago := func(s int) time.Time { return now.Add(-time.Duration(s) * time.Second) }
	mk := func(due, dirty, last time.Time) *folder { return &folder{due: due, dirty: dirty, last: last} }
	never := time.Time{}
	for name, c := range map[string]struct {
		folders []*folder
		want    int // -1: sleep
		full    bool
		wait    time.Duration
	}{
		"new folder after overdue ones": {[]*folder{mk(ago(60), never, never), mk(ago(5), never, never), mk(never, never, never)}, 2, true, 0},
		"longest wait":                  {[]*folder{mk(ago(5), never, never), mk(ago(60), never, never)}, 1, true, 0},
		"local change waits its turn":   {[]*folder{mk(ago(-60), ago(5), never), mk(ago(30), never, never)}, 1, true, 0},
		"local change":                  {[]*folder{mk(ago(-60), never, never), mk(ago(-60), ago(5), never)}, 1, false, 0},
		"local change ran just now":     {[]*folder{mk(ago(-60), ago(5), ago(5))}, -1, false, 10 * time.Second},
		"change and check both due":     {[]*folder{mk(ago(5), ago(9), never)}, 0, true, 0},
		"nothing due":                   {[]*folder{mk(ago(-60), never, never), mk(ago(-20), never, never)}, -1, false, 20 * time.Second},
	} {
		d := &Daemon{cfg: config.Config{AppleID: "x"}, folders: c.folders}
		f, full, wait := d.next(now)
		got := slices.Index(c.folders, f)
		if got != c.want || full != c.full || wait != c.wait {
			t.Errorf("%s: folder %d, full %v, wait %v", name, got, full, wait)
		}
	}
}
