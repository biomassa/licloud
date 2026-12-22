package engine

import (
	"context"
	"fmt"
	"maps"
	"math/rand/v2"
	"os"
	"slices"
	"strconv"
	"testing"
	"time"
)

// Random activity on both sides, random failures and edits in the middle of a
// cycle. After every cycle, each version that had not been synced yet must
// still exist somewhere: as a file on either side, a conflict copy, or in a
// trash. At the end both sides must be identical. Most edits keep the size.
func TestRandomNothingIsLost(t *testing.T) {
	seeds, _ := strconv.Atoi(os.Getenv("SYNC_SEEDS"))
	if seeds == 0 {
		seeds = 400
	}
	first, _ := strconv.Atoi(os.Getenv("SYNC_SEED"))
	const shards = 8
	for s := range shards {
		t.Run(fmt.Sprint(s), func(t *testing.T) {
			t.Parallel()
			for seed := first + s; seed < first+seeds; seed += shards {
				scenario(t, uint64(seed))
			}
		})
	}
}

func scenario(t *testing.T, seed uint64) {
	rnd := rand.New(rand.NewPCG(seed, 1))
	chance := func(p float64) bool { return rnd.Float64() < p }
	count := 0
	content := func() string {
		count++
		if chance(0.85) {
			return fmt.Sprintf("v%07d", count)
		}
		return fmt.Sprintf("version %d %0*d", count, 1+rnd.IntN(20), 0)
	}
	pick := func(m map[string]string) string {
		ks := slices.Sorted(maps.Keys(m))
		if len(ks) == 0 {
			return ""
		}
		return ks[rnd.IntN(len(ks))]
	}
	key := func() string {
		return []string{"", "A/", "B/sub/"}[rnd.IntN(3)] + []string{"a.md", "b.md", "c.md", "d.canvas", "e.md"}[rnd.IntN(5)]
	}
	w := setup(t, 0, Rules{AskAbove: 3})
	w.o.Workers = 1
	w.restart()

	existing := func() map[string]bool {
		m := map[string]bool{}
		for _, v := range w.l.tree() {
			m[v] = true
		}
		for _, v := range w.r.tree() {
			m[v] = true
		}
		for _, v := range append(slices.Clone(w.l.trash), w.r.trash...) {
			m[v] = true
		}
		return m
	}
	type side struct {
		tree func() map[string]string
		put  func(string, string)
		del  func(string)
		move func(string, string)
		poke func(string, string) bool
	}
	sides := []side{{w.l.tree, w.l.put, w.l.del, w.l.move, w.l.poke}, {w.r.tree, w.r.put, w.r.del, w.r.move, func(string, string) bool { return false }}}
	act := func(s side) {
		for range rnd.IntN(4) {
			tree := s.tree()
			switch op := rnd.Float64(); {
			case op < 0.35 || len(tree) == 0:
				if k := key(); tree[k] == "" {
					s.put(k, content())
				}
			case op < 0.75:
				k, c := pick(tree), content()
				if !chance(0.5) || !s.poke(k, c) {
					s.put(k, c)
				}
			case op < 0.9:
				s.del(pick(tree))
			default:
				if to := key(); tree[to] == "" {
					s.move(pick(tree), to)
				}
			}
		}
	}

	for round := range 25 {
		act(sides[0])
		act(sides[1])
		if !chance(0.3) { // sometimes no time passes: same-tick edits
			w.c.tick(time.Duration(rnd.IntN(5000)) * time.Millisecond)
		}
		need := map[string]string{}
		for i, s := range sides {
			for k, v := range s.tree() {
				if b := w.s.s.Base[k]; b == nil || b.Hash != sum(v) {
					need[v] = fmt.Sprintf("side %d %s", i, k)
				}
			}
		}
		mid := func(s side) { // the user replaces their own version mid-cycle
			if k := pick(s.tree()); k != "" {
				delete(need, s.tree()[k])
				c := content()
				if !s.poke(k, c) {
					s.put(k, c)
				}
				need[c] = "mid-cycle " + k
			}
		}
		if chance(0.15) {
			w.l.afterScan = func() { mid(sides[0]) }
		}
		if chance(0.15) {
			w.r.afterScan = func() { mid(sides[1]) }
		}
		if chance(0.1) {
			w.r.onDownload = func(k string) {
				delete(need, w.l.get(k))
				c := content()
				w.l.put(k, c)
				need[c] = "during download " + k
			}
		}
		if chance(0.1) {
			w.r.failUp[pick(w.l.tree())] = true
		}
		if chance(0.1) {
			w.r.failDown[pick(w.r.tree())] = true
		}
		if chance(0.05) {
			w.r.authAfter = w.r.calls + rnd.IntN(6)
		}
		c := Cycle{}
		if chance(0.5) {
			c.ReuseWithin = 1 << 50
		}
		res := w.e.Run(context.Background(), c)
		w.l.afterScan, w.r.afterScan, w.r.onDownload, w.r.authAfter = nil, nil, nil, 1<<60
		clear(w.r.failUp)
		clear(w.r.failDown)

		have := existing()
		for v, what := range need {
			if !have[v] {
				t.Fatalf("seed %d round %d: lost %q (%s)\n%+v", seed, round, v, what, res)
			}
		}
		// The record never claims a false sync.
		for k, b := range w.s.s.Base {
			lv, rv := w.l.tree()[k], w.r.tree()[k]
			if lv != "" && rv != "" && b.Hash == sum(lv) && b.Etag == w.r.files[k].etag && lv != rv {
				t.Fatalf("seed %d round %d: %s is recorded as synced but differs", seed, round, k)
			}
		}
		if chance(0.3) {
			ks := slices.Sorted(maps.Keys(w.s.s.Pending))
			if chance(0.5) {
				w.e.Confirm(ks)
			} else if err := w.e.Restore(ks); err != nil {
				t.Fatal(err)
			}
		}
		if chance(0.1) {
			w.restart()
		}
	}
	for range 10 {
		w.c.tick(10 * time.Second)
		w.e.Confirm(slices.Collect(maps.Keys(w.s.s.Pending)))
		w.ok()
	}
	w.same()
	if !maps.Equal(w.l.dirs, w.r.dirs) {
		t.Fatalf("seed %d: folders differ: %v %v", seed, w.l.dirs, w.r.dirs)
	}
}
