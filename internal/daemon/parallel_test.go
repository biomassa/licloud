//go:build fake

package daemon

import (
	"context"
	"fmt"
	"maps"
	"math/rand/v2"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func (r *rig) folder(i int) FolderStatus { return r.d.Status().Folders[i] }

func (r *rig) running() (n int) {
	r.d.mu.Lock()
	defer r.d.mu.Unlock()
	for _, f := range r.d.folders {
		if f.busy {
			n++
		}
	}
	return
}

func has(p string) bool { _, err := os.Stat(p); return err == nil }

func slowAfter(t *testing.T, d time.Duration) {
	was := slowScan
	slowScan = d
	t.Cleanup(func() { slowScan = was }) // after the rig has stopped
}

func TestSlowFolderDoesNotHoldUpTheOthers(t *testing.T) {
	slowAfter(t, 200*time.Millisecond)
	r := start(t, "")
	signIn(t, r)
	r.f.PutFile("Documents/deep", "a", "1")
	r.f.PutFile("Ardia Sync", "x.nns", "1")
	r.f.SetSlow("Documents/deep", 1500*time.Millisecond)
	r.addOnly("Documents")
	quick := r.addOnly("Ardia Sync")
	r.until("the quick folder", func(s Status) bool { return s.Folders[1].Checked > 0 })
	if r.folder(0).Checked != 0 || !has(filepath.Join(quick, "x.nns")) {
		t.Fatal("the slow folder went first")
	}
	r.until("the slow folder", func(s Status) bool { return s.Folders[0].Checked > 0 && s.Mode == Idle })

	r.d.mu.Lock()
	slow, fast := r.d.rest(r.d.folders[0]), r.d.rest(r.d.folders[1])
	due := time.Until(r.d.folders[0].due)
	r.d.cfg.CheckSeconds = 5 // so that the slow folder's own pause is the longer one
	long := r.d.rest(r.d.folders[0])
	r.d.cfg.CheckSeconds = 120
	r.d.mu.Unlock()
	if slow != 120*time.Second || fast != 120*time.Second || due < 100*time.Second || long < 15*time.Second || long > 40*time.Second {
		t.Fatal(slow, fast, due, long)
	}

	// Two slow folders take turns, so that a third would still find room.
	r.f.PutFile("Ardia Sync/deep", "y.nns", "1")
	r.f.SetSlow("Ardia Sync/deep", 400*time.Millisecond)
	r.d.SyncNow()
	r.until("both slow", func(Status) bool {
		r.d.mu.Lock()
		defer r.d.mu.Unlock()
		return r.d.folders[1].scan > slowScan && !r.d.folders[0].busy && !r.d.folders[1].busy
	})
	r.d.SyncNow()
	for end := time.Now().Add(time.Second); time.Now().Before(end); time.Sleep(5 * time.Millisecond) {
		if r.running() == 2 {
			t.Fatal("two slow folders at once")
		}
	}
}

func TestJobsAndRemovalEndRunningCycles(t *testing.T) {
	r := start(t, "")
	signIn(t, r)
	for _, n := range []string{"Documents", "Ardia Sync"} {
		r.f.PutFile(n+"/deep", "a", "1")
		r.f.SetSlow(n+"/deep", 3*time.Second)
	}
	docs := r.addOnly("Documents")
	r.addOnly("Ardia Sync")
	wait := func() {
		for end := time.Now().Add(5 * time.Second); time.Now().Before(end); time.Sleep(5 * time.Millisecond) {
			if r.running() == 2 {
				return
			}
		}
		t.Fatal("no two cycles at once")
	}
	wait()
	at, to := time.Now(), filepath.Join(r.dir, "moved")
	if err := r.d.MoveFolder(context.Background(), r.folder(0).ID, to); err != nil {
		t.Fatal(err)
	}
	if d := time.Since(at); d > time.Second || has(docs) || !has(to) {
		t.Fatal("the move waited for the cycles", d)
	}
	wait()
	// Removed and added again at once: the old cycle must be gone first.
	at = time.Now()
	f := r.folder(0).Folder
	if err := r.d.RemoveFolder(f.ID); err != nil {
		t.Fatal(err)
	}
	if err := r.d.AddFolder(f); err != nil {
		t.Fatal(err)
	}
	if d := time.Since(at); d > time.Second {
		t.Fatal("removing waited", d)
	}
	for _, n := range []string{"Documents", "Ardia Sync"} {
		r.f.SetSlow(n+"/deep", 0)
	}
	r.d.SyncNow()
	r.until("all synced", func(s Status) bool { return s.Mode == Idle && s.Checked > 0 && has(filepath.Join(to, "deep/a")) })

	// A job given up while it waits must not run later.
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	r.d.mu.Lock() // nothing can start the job yet
	done := make(chan error, 1)
	go func() { done <- r.d.MoveFolder(ctx, f.ID, filepath.Join(r.dir, "never")) }()
	time.Sleep(20 * time.Millisecond)
	r.d.mu.Unlock()
	if err := <-done; err == nil && !has(filepath.Join(r.dir, "never")) || err != nil && has(filepath.Join(r.dir, "never")) {
		t.Fatal("the answer and the result differ", err)
	}
}

func TestSessionRenewedOnceForTwoFolders(t *testing.T) {
	r := start(t, "")
	signIn(t, r)
	for _, n := range []string{"Documents", "Ardia Sync"} {
		r.f.PutFile(n+"/deep", "a", "1")
		r.add(n)
		r.f.SetSlow(n+"/deep", 50*time.Millisecond)
	}
	r.until("synced", func(s Status) bool { return s.Mode == Idle && s.Checked > 0 })
	for range 5 {
		for r.running() > 0 { // twice in one cycle means a new sign-in
			time.Sleep(time.Millisecond)
		}
		r.f.Expire(true)
		before := r.d.Status().Checked
		r.d.SyncNow()
		s := r.until("renewed", func(s Status) bool { return s.Mode == SignedOut || s.Mode == Idle && s.Checked > before })
		if s.Mode == SignedOut || s.Ended {
			t.Fatal("asked for a new sign-in")
		}
	}
}

// Everything a user can do, at random, while both folders change on both sides.
func TestCommotion(t *testing.T) {
	slowAfter(t, 20*time.Millisecond)
	r := start(t, "")
	signIn(t, r)
	names := []string{"Documents", "Ardia Sync"}
	want := []map[string]string{{}, {}}
	for i, n := range names {
		r.f.PutFile(n+"/deep", "first", "1")
		want[i]["deep/first"] = "1"
		r.add(n)
	}
	r.f.SetSlow("Documents/deep", 30*time.Millisecond)
	seed := rand.Uint64()
	g := rand.New(rand.NewPCG(seed, 1))
	expired := time.Now()
	for step := range 120 {
		i := g.IntN(2)
		f := r.folder(i)
		name := fmt.Sprintf("f%d", step)
		switch k := g.IntN(12); {
		case k < 4:
			if err := os.WriteFile(filepath.Join(f.Local, name), []byte(name), 0o644); err != nil {
				t.Fatal(seed, err)
			}
			want[i][name] = name
		case k < 7:
			r.f.PutFile(names[i], name, name)
			want[i][name] = name
		case k == 7:
			r.d.SetPaused(true)
			r.d.SetPaused(false)
		case k == 8:
			if err := r.d.MoveFolder(context.Background(), f.ID, filepath.Join(r.dir, "at", name)); err != nil {
				t.Fatal(seed, err)
			}
		case k == 9:
			l := r.d.Status().Limits
			l.AskDeletions = 5 + g.IntN(20)
			r.d.SetLimits(l)
		case k == 10:
			if time.Since(expired) > 500*time.Millisecond { // twice in one cycle means a new sign-in
				r.f.Expire(true)
				expired = time.Now()
			}
		default:
			r.d.SyncNow()
		}
		time.Sleep(time.Duration(g.IntN(25)) * time.Millisecond)
	}
	for i, n := range names {
		end := time.Now().Add(20 * time.Second)
		for {
			r.d.SyncNow()
			time.Sleep(150 * time.Millisecond)
			local, dir := map[string]string{}, r.folder(i).Local
			filepath.WalkDir(dir, func(p string, e os.DirEntry, _ error) error {
				if e != nil && e.Type().IsRegular() {
					b, _ := os.ReadFile(p)
					rel, _ := filepath.Rel(dir, p)
					local[rel] = string(b)
				}
				return nil
			})
			top := maps.Clone(want[i])
			delete(top, "deep/first")
			if maps.Equal(local, want[i]) && maps.Equal(r.f.Files(n), top) && maps.Equal(r.f.Files(n+"/deep"), map[string]string{"first": "1"}) {
				break
			}
			if time.Now().After(end) {
				t.Fatalf("seed %d: %s did not settle: %+v\nlocal %v\nwant %v\nicloud %v", seed, n, r.d.Status(), local, want[i], r.f.Files(n))
			}
		}
	}
}
