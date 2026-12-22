package engine

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"
)

func names1(m map[string]string, part string) (out []string) {
	for k := range m {
		if strings.Contains(k, part) {
			out = append(out, k)
		}
	}
	return
}

func TestQuietCyclesDoNothing(t *testing.T) {
	w := setup(t, 5, Rules{})
	w.same()
	calls := w.r.calls
	if r := w.ok(); len(r.Done) != 0 {
		t.Fatal(r.Done)
	}
	if w.r.calls != calls+1 {
		t.Fatalf("an idle check made %d requests, want only the scan", w.r.calls-calls)
	}
}

func TestSameSizeEditsBothWays(t *testing.T) {
	w := setup(t, 5, Rules{})
	w.l.put("n1.md", "NOTE 1")
	w.r.put("n2.md", "NOTE 2")
	w.ok()
	if w.r.get("n1.md") != "NOTE 1" || w.l.get("n2.md") != "NOTE 2" {
		t.Fatal("an edit was missed")
	}
}

func TestConflictKeepsBothNewerKeepsName(t *testing.T) {
	for _, localNewer := range []bool{true, false} {
		w := setup(t, 3, Rules{})
		mine, theirs := func() { w.l.put("n1.md", "mine") }, func() { w.r.put("n1.md", "theirs") }
		want := "mine"
		if localNewer {
			theirs()
			w.c.tick(time.Minute)
			mine()
		} else {
			mine()
			w.c.tick(time.Minute)
			theirs()
			want = "theirs"
		}
		r := w.ok()
		if len(r.Done) != 1 || r.Done[0].Kind != Conflict || w.l.get(r.Done[0].Aside) == "" {
			t.Fatal(r.Done)
		}
		w.same()
		if w.l.get("n1.md") != want || len(names1(w.l.tree(), "(conflict")) != 1 {
			t.Fatal(w.l.tree())
		}
		w.c.tick(10 * time.Second)
		if r := w.ok(); len(r.Done) != 0 {
			t.Fatal("not settled", r.Done)
		}
	}
}

func TestFirstSyncComparesContent(t *testing.T) {
	w := setup(t, 0, Rules{})
	w.l.put("same.md", "abc")
	w.r.put("same.md", "abc")
	w.l.put("diff.md", "abc")
	w.r.put("diff.md", "xyz")
	w.ok()
	w.same()
	if n := len(w.l.tree()); n != 3 {
		t.Fatal(w.l.tree())
	}
}

func TestFailedTransfersLoseNothing(t *testing.T) {
	w := setup(t, 5, Rules{})
	w.l.put("n1.md", "edited")
	w.r.put("n2.md", "remote edit")
	w.r.failUp["n1.md"], w.r.failDown["n2.md"] = true, true
	if r := w.run(); len(r.Failed) != 2 {
		t.Fatal(r.Failed)
	}
	if w.r.get("n1.md") != "note 1" || w.l.get("n1.md") != "edited" || w.l.get("n2.md") != "note 2" {
		t.Fatal("a failure changed something")
	}
	clear(w.r.failUp)
	clear(w.r.failDown)
	w.ok()
	w.same()
}

func TestEditsDuringTheCycle(t *testing.T) {
	w := setup(t, 5, Rules{})
	w.l.put("n1.md", "first")
	w.l.afterScan = func() { w.c.tick(5 * time.Millisecond); w.l.put("n1.md", "second") }
	w.r.put("n2.md", "from the phone")
	w.r.onDownload = func(string) { w.c.tick(5 * time.Millisecond); w.l.put("n2.md", "typed meanwhile") }
	w.run()
	if w.l.get("n2.md") != "typed meanwhile" {
		t.Fatal("an edit was overwritten")
	}
	for range 3 {
		w.c.tick(10 * time.Second)
		w.ok()
	}
	w.same()
	if w.r.get("n1.md") != "second" {
		t.Fatal(w.r.get("n1.md"))
	}
	all := fmt.Sprint(w.l.tree())
	if !strings.Contains(all, "typed meanwhile") || !strings.Contains(all, "from the phone") {
		t.Fatal(all)
	}
}

func TestAuthFailureStopsAtOnce(t *testing.T) {
	w := setup(t, 10, Rules{})
	for i := range 10 {
		w.l.put(fmt.Sprintf("n%d.md", i), "edit")
	}
	w.r.authAfter = w.r.calls + 3
	r := w.run()
	if !errors.Is(r.Err, ErrAuth) || len(r.Done) != 2 || w.r.calls != w.r.authAfter+1 {
		t.Fatal(r.Err, len(r.Done), w.r.calls-w.r.authAfter)
	}
	w.r.authAfter = 1 << 60
	w.ok()
	w.same()
}

func TestBadScansChangeNothing(t *testing.T) {
	w := setup(t, 30, Rules{})
	w.l.unreadable = true
	if r := w.run(); r.Err == nil || len(w.r.files) != 30 {
		t.Fatal("unreadable folder")
	}
	w.l.unreadable = false
	w.r.scanErr = errors.New("3 of 30 items")
	if r := w.run(); r.Err == nil || len(w.l.files) != 30 {
		t.Fatal("short listing")
	}
	w.r.scanErr = nil
	w.l.put("locked.md", "x")
	w.l.locked = "locked.md"
	if r := w.run(); r.Err == nil {
		t.Fatal("an unreadable file must stop the cycle")
	}
}

func TestDeletionGuard(t *testing.T) {
	for _, side := range []Side{Here, ICloud} {
		w := setup(t, 40, Rules{AskAbove: 10})
		del := w.l.del
		if side == ICloud {
			del = w.r.del
		}
		for i := range 10 {
			del(fmt.Sprintf("n%d.md", i))
		}
		if r := w.ok(); len(r.Parked) != 0 || len(r.Done) != 10 {
			t.Fatalf("%s: 10 deletions must pass: %d parked", side, len(r.Parked))
		}
		w.same()
		if len(w.l.trash)+len(w.r.trash) != 10 {
			t.Fatal("not in a trash")
		}
		for i := 10; i < 21; i++ {
			del(fmt.Sprintf("n%d.md", i))
		}
		r := w.ok()
		if len(r.Parked) != 11 || r.Parked[0].From != side || len(r.Done) != 0 {
			t.Fatalf("%s: 11 deletions must wait: %v", side, r)
		}
		w.restart() // the question survives a restart
		if side == Here {
			w.l.put("n10.md", "note 10") // some come back: still a question
		} else {
			w.r.put("n10.md", "note 10")
		}
		if r = w.ok(); len(r.Parked) != 10 {
			t.Fatal(len(r.Parked))
		}
		w.e.Confirm([]string{"n11.md", "n12.md"})
		if err := w.e.Restore([]string{"n13.md", "n14.md", "n15.md", "n16.md", "n17.md", "n18.md", "n19.md", "n20.md"}); err != nil {
			t.Fatal(err)
		}
		if r = w.ok(); len(r.Parked) != 0 {
			t.Fatal(r.Parked)
		}
		w.same()
		if w.l.has("n11.md") || w.l.get("n13.md") != "note 13" {
			t.Fatal("the answers were not carried out")
		}
	}
}

func TestEmptiedFolderAlwaysAsks(t *testing.T) {
	for _, rules := range []Rules{{}, {OnlyWholeFolder: true}} {
		w := setup(t, 2, rules)
		w.r.del("n0.md")
		w.r.del("n1.md")
		if r := w.ok(); len(r.Parked) != 2 {
			t.Fatal(r)
		}
		w.e.Confirm([]string{"n0.md", "n1.md"})
		w.ok()
		if len(w.l.files) != 0 {
			t.Fatal("confirmed, but not done")
		}
	}
}

func TestArdiaRoutineDeletionsPass(t *testing.T) {
	w := setup(t, 40, Rules{OnlyWholeFolder: true})
	for i := range 30 {
		w.r.del(fmt.Sprintf("n%d.md", i))
	}
	if r := w.ok(); len(r.Parked) != 0 || len(w.l.files) != 10 {
		t.Fatal(r.Parked)
	}
}

func TestStaleConfirmationIsForgotten(t *testing.T) {
	w := setup(t, 40, Rules{AskAbove: 1})
	w.r.del("n1.md")
	w.r.del("n2.md")
	w.ok()
	w.e.Confirm([]string{"n1.md", "n2.md"})
	w.r.put("n1.md", "back")
	w.r.put("n2.md", "back")
	w.ok()
	w.r.del("n1.md")
	w.r.del("n2.md")
	if r := w.ok(); len(r.Parked) != 2 {
		t.Fatal("an old answer let a new deletion through")
	}
}

func TestUploadsGoBeforeDeletions(t *testing.T) {
	w := setup(t, 10, Rules{OnlyWholeFolder: true})
	w.l.put("snapshot.nns", "all of it")
	for i := range 5 {
		w.l.del(fmt.Sprintf("n%d.md", i))
	}
	w.r.failUp["snapshot.nns"] = true
	w.run()
	if len(w.r.trash) != 0 {
		t.Fatal("logs were removed although the snapshot did not arrive")
	}
	clear(w.r.failUp)
	w.r.log = nil
	w.ok()
	up := slices.Index(w.r.log, "upload snapshot.nns")
	del := slices.IndexFunc(w.r.log, func(s string) bool { return strings.HasPrefix(s, "trash") })
	if up < 0 || del < up {
		t.Fatal(w.r.log)
	}
	w.same()
}

func TestRenames(t *testing.T) {
	w := setup(t, 0, Rules{})
	for i := range 12 {
		w.l.put(fmt.Sprintf("Projects/p%d.md", i), fmt.Sprintf("p%d", i))
	}
	w.ok()
	w.c.tick(10 * time.Second)
	for i := range 12 {
		w.r.move(fmt.Sprintf("Projects/p%d.md", i), fmt.Sprintf("Work/p%d.md", i))
	}
	delete(w.r.dirs, "Projects")
	r := w.ok()
	if len(r.Parked) != 0 || len(r.Done) != 12 || len(w.l.trash)+len(w.r.trash) != 0 {
		t.Fatal(r)
	}
	if w.l.dirs["Projects"] || !w.l.dirs["Work"] {
		t.Fatal("the emptied folder stayed behind", w.l.dirs)
	}
	w.same()
	w.c.tick(10 * time.Second)
	doc := w.r.files["Work/p1.md"].doc
	w.l.move("Work/p1.md", "one.md")
	w.r.move("Work/p2.md", "two.md")
	w.r.put("two.md", "renamed and edited")
	w.ok()
	w.same()
	if w.r.files["one.md"].doc != doc || w.l.get("two.md") != "renamed and edited" {
		t.Fatal("rename")
	}
}

func TestFolders(t *testing.T) {
	w := setup(t, 1, Rules{})
	w.l.Mkdir("empty/here")
	w.r.Mkdir(context.Background(), "empty/there")
	w.ok()
	for _, d := range []string{"empty/here", "empty/there"} {
		if !w.l.dirs[d] || !w.r.dirs[d] {
			t.Fatal("missing", d)
		}
	}
	w.l.Rmdir("empty/here")
	w.r.Rmdir(context.Background(), "empty/there")
	w.ok()
	w.ok()
	if w.r.dirs["empty/here"] || w.l.dirs["empty/there"] {
		t.Fatal("a deleted folder came back")
	}
	w.r.put("empty/new.md", "x") // arrives while the folder is deleted here
	w.l.Rmdir("empty")
	w.ok()
	w.ok()
	if w.l.get("empty/new.md") != "x" {
		t.Fatal("a folder with a new file was removed")
	}
}

func TestLargeFiles(t *testing.T) {
	w := setup(t, 1, Rules{LargeAbove: 10})
	w.l.put("up.bin", strings.Repeat("u", 11))
	w.r.put("down.bin", strings.Repeat("d", 11))
	r := w.ok()
	if len(r.Large) != 2 || w.r.has("up.bin") || w.l.has("down.bin") {
		t.Fatal(r.Large)
	}
	w.e.AnswerLarge("up.bin", Allow)
	w.e.AnswerLarge("down.bin", Deny)
	w.restart()
	r = w.ok()
	if len(r.Large) != 0 || !w.r.has("up.bin") || w.l.has("down.bin") {
		t.Fatal(r.Large)
	}
}

func TestBundlesAreLeftAlone(t *testing.T) {
	w := setup(t, 3, Rules{})
	w.r.put("deck.key", "zip")
	w.r.bundles["deck.key"] = true
	w.r.del("n1.md")
	r := w.ok()
	if len(r.Unsupported) != 1 || w.l.has("deck.key") || !w.r.has("deck.key") {
		t.Fatal(r)
	}
	if w.l.has("n1.md") {
		t.Fatal("a bundle held up an unrelated deletion")
	}
	calls := w.r.calls
	if r = w.ok(); len(r.Unsupported) != 1 || w.r.calls != calls+1 {
		t.Fatal("the bundle was requested again")
	}
}

func TestCachedScan(t *testing.T) {
	w := setup(t, 10, Rules{})
	reuse := Cycle{ReuseWithin: time.Minute}
	w.ok()
	scans := w.r.scans
	w.l.put("sub/n.md", "new")
	if r := w.e.Run(context.Background(), reuse); !r.Cached || w.r.get("sub/n.md") != "new" {
		t.Fatal(r)
	}
	w.c.tick(5 * time.Second)
	if r := w.e.Run(context.Background(), reuse); !r.Cached || len(r.Done) != 0 {
		t.Fatal("our own upload looked like a change", r.Done)
	}
	w.r.put("n2.md", "phone") // unseen by the cached scan
	w.c.tick(time.Second)
	w.l.put("n2.md", "local")
	if r := w.e.Run(context.Background(), reuse); len(r.Retry) != 1 {
		t.Fatal("a stale upload went through", r)
	}
	if w.r.scans != scans {
		t.Fatal("scanned too often")
	}
	r := w.e.Run(context.Background(), reuse)
	if r.Cached {
		t.Fatal("the cache was not dropped")
	}
	w.same()
	if s := fmt.Sprint(w.l.tree()); !strings.Contains(s, "phone") || !strings.Contains(s, "local") {
		t.Fatal(s)
	}
}

func TestFileFolderClashIsRefused(t *testing.T) {
	w := setup(t, 3, Rules{})
	w.l.put("thing", "a file")
	w.r.put("thing/inside.md", "in a folder")
	r := w.ok()
	if len(r.Refused) != 1 || w.r.has("thing") || w.l.has("thing/inside.md") {
		t.Fatal(r.Refused, w.l.tree(), w.r.tree())
	}
}

func TestIgnores(t *testing.T) {
	for k, want := range map[string]bool{
		".DS_Store": true, "a/._b": true, "a/.x.pdf.icloud": true, ".ardia-sync-staging-1/abc": true, "x/.ardia-vault-2": true,
		".licloud-tmp-1": true, "a/b.md": false, ".env": false, "notes.tmp": true, "a/~$doc.docx": true, "x.crdownload": true, "tmp/a.md": false, "icloud": false,
		"h2zf/abc.nns": false,
	} {
		if Ignores(k) != want {
			t.Errorf("%s: want %v", k, want)
		}
	}
}

func TestAsideNames(t *testing.T) {
	when := time.Date(2026, 9, 29, 14, 30, 0, 0, time.Local)
	n := &names{m: map[string]bool{"a/b (conflict 2026-09-29 1430).md": true}}
	for k, want := range map[string]string{
		"a/b.md": "a/b (conflict 2026-09-29 1430 2).md", "README": "README (conflict 2026-09-29 1430)",
		".profile": ".profile (conflict 2026-09-29 1430)",
	} {
		if got := n.aside(k, when); got != want {
			t.Errorf("%s: %s", k, got)
		}
	}
}

func TestSameTickEdits(t *testing.T) {
	w := setup(t, 3, Rules{})
	w.l.put("n1.md", "edit A")
	w.ok()
	if !w.l.poke("n1.md", "edit B") { // right after the sync, same timestamp
		t.Fatal("no poke")
	}
	w.c.tick(10 * time.Second)
	w.ok()
	if w.r.get("n1.md") != "edit B" {
		t.Fatal("an edit in the same tick was missed")
	}

	w.l.put("n2.md", "typed1")
	w.ok()
	w.r.put("n2.md", "phone!")
	w.r.onDownload = func(string) { // between the scan and the write
		if !w.l.poke("n2.md", "typed2") {
			t.Fatal("no poke")
		}
	}
	w.run()
	if w.l.get("n2.md") != "typed2" {
		t.Fatal("overwrote an edit made in the same tick")
	}
}

func TestSwapWithOlderFileDuringDownload(t *testing.T) {
	w := setup(t, 3, Rules{})
	w.r.put("n1.md", "phone!")
	w.r.onDownload = func(string) { // mv old-copy n1.md: same size, old mtime
		w.l.mu.Lock()
		w.l.files["n1.md"] = w.l.stamp("backup", w.c.now().Add(-24*time.Hour).UnixNano())
		w.l.mu.Unlock()
	}
	if r := w.run(); len(r.Retry) != 1 || w.l.get("n1.md") != "backup" {
		t.Fatal("overwrote a file swapped in during the download")
	}
}
