package engine

import (
	"fmt"
	"maps"
	"slices"
	"time"
)

// Kind is what a step does.
type Kind string

const (
	Upload      Kind = "upload"
	Download    Kind = "download"
	Compare     Kind = "compare"  // both new, same size: compare before deciding
	Conflict    Kind = "conflict" // keep both versions
	TrashLocal  Kind = "trash here"
	TrashRemote Kind = "trash on iCloud"
	RenameLocal Kind = "rename here"
	MoveRemote  Kind = "rename on iCloud"
	forget      Kind = "forget"
	refresh     Kind = "refresh"
)

// Action is one planned step.
type Action struct {
	Kind   Kind
	Key    string // the path; for renames, the new path
	From   string // for renames, the old path
	Local  *LocalFile
	Remote *RemoteFile
	Base   *Base
}

// quiet steps only touch the record; no file changes.
func (a *Action) quiet() bool { return a.Kind == forget || a.Kind == refresh }

func (a *Action) deletes() bool { return a.Kind == TrashLocal || a.Kind == TrashRemote }

// LargeFile is a file above the size limit, waiting for the user.
type LargeFile struct {
	Key  string
	Size int64
	On   Side
}

// Rules are the settings that shape a plan.
type Rules struct {
	// AskAbove holds deletions for the user when one cycle has more than this.
	AskAbove int
	// OnlyWholeFolder asks only when every file would go. For Ardia, which
	// deletes merged log files as routine.
	OnlyWholeFolder bool
	// LargeAbove asks before transferring a bigger file. 0 means no limit.
	LargeAbove int64
	// Racy is how close a file's mtime may be to its hash time before the
	// size-and-time shortcut is not trusted.
	Racy time.Duration
}

// Plan is what a cycle will do, and what it holds back.
type Plan struct {
	Actions []*Action
	Parked  []Deletion
	Large   []LargeFile
}

type planInput struct {
	state     *State
	local     *LocalScan
	remote    *RemoteScan
	rules     Rules
	confirmed map[string]bool
	nowMS     int64
}

func needsHash(l *LocalFile, b *Base, racy time.Duration) bool {
	return b == nil || l.Stamp != b.Stamp || b.HashedAt-b.Mtime < int64(racy)
}

func localChanged(l *LocalFile, b *Base, racy time.Duration) bool {
	if !needsHash(l, b, racy) {
		return false
	}
	if l.Hash == "" {
		panic(fmt.Sprintf("planner needs a hash for %q", l.Key)) // guessing could lose data
	}
	return l.Hash != b.Hash
}

func remoteChanged(r *RemoteFile, b *Base) bool {
	if r.Etag != "" && b.Etag != "" {
		return r.Etag != b.Etag
	}
	return r.DocID != b.DocID || r.Size != b.Size
}

// unique maps a value to the one item that has it; nil when several do.
func unique[T any](items []*T, by func(*T) string) map[string]*T {
	m := map[string]*T{}
	for _, it := range items {
		k := by(it)
		if k == "" {
			continue
		}
		if _, seen := m[k]; seen {
			m[k] = nil
		} else {
			m[k] = it
		}
	}
	return m
}

// makePlan decides every path. L and R are the two files, B the last sync:
//
//	L R B   here changed?  iCloud changed?
//	x x x   no             no               nothing
//	x x x   yes            no               upload
//	x x x   no             yes              download
//	x x x   yes            yes              conflict: keep both
//	x x .   sizes differ                    conflict: keep both
//	x x .   sizes equal                     compare, then record or conflict
//	x . x   no                              trash here
//	x . x   yes                             upload (edited here: kept)
//	. x x                  no               trash on iCloud
//	. x x                  yes              download (edited there: kept)
//	x . .                                   upload
//	. x .                                   download
//	. . x                                   forget
//
// Renames are recognised first, so a renamed folder is not a mass deletion.
// Deletions pass the guard, and nothing is ever lost to a conflict.
func makePlan(in planInput) *Plan {
	base, local, remote, racy := in.state.Base, in.local.Files, in.remote.Files, in.rules.Racy
	p := &Plan{}
	done := map[string]bool{}
	// Refused paths look deleted, but acting on that would destroy a file.
	for _, s := range append(slices.Clone(in.local.Skipped), in.remote.Skipped...) {
		done[s.Key] = true
	}
	under := func(key string) bool { // also inside a refused folder
		for k := key; k != ""; k = Parent(k) {
			if done[k] {
				return true
			}
		}
		return false
	}
	baseKeys := slices.Sorted(maps.Keys(base))
	for _, k := range baseKeys {
		if Ignores(k) {
			done[k] = true
		}
	}

	// Renamed on iCloud: the document id survives.
	var goneThere []*Base
	for _, k := range baseKeys {
		if !under(k) && remote[k] == nil {
			goneThere = append(goneThere, base[k])
		}
	}
	byDoc := unique(goneThere, func(b *Base) string { return b.DocID })
	remoteKeys := slices.Sorted(maps.Keys(remote))
	for _, k := range remoteKeys {
		if under(k) || base[k] != nil || local[k] != nil {
			continue
		}
		b := byDoc[remote[k].DocID]
		if b == nil || done[b.Key] {
			continue
		}
		l := local[b.Key]
		if l == nil || localChanged(l, b, racy) {
			continue // only a clean rename
		}
		p.Actions = append(p.Actions, &Action{Kind: RenameLocal, Key: k, From: b.Key, Local: l, Remote: remote[k], Base: b})
		done[b.Key], done[k] = true, true
	}

	// Renamed here: recognised by unique content. Empty files are too alike.
	var fresh []*LocalFile
	localKeys := slices.Sorted(maps.Keys(local))
	for _, k := range localKeys {
		if l := local[k]; !under(k) && base[k] == nil && remote[k] == nil && l.Size > 0 {
			fresh = append(fresh, l)
		}
	}
	var goneHere []*Base
	for _, k := range baseKeys {
		if !under(k) && local[k] == nil && base[k].Size > 0 {
			goneHere = append(goneHere, base[k])
		}
	}
	byHash := unique(goneHere, func(b *Base) string { return b.Hash })
	newByHash := unique(fresh, func(l *LocalFile) string { return l.Hash })
	for _, l := range fresh {
		b := byHash[l.Hash]
		if b == nil || newByHash[l.Hash] == nil || done[b.Key] {
			continue
		}
		r := remote[b.Key]
		if r == nil || remoteChanged(r, b) {
			continue
		}
		p.Actions = append(p.Actions, &Action{Kind: MoveRemote, Key: l.Key, From: b.Key, Local: l, Remote: r, Base: b})
		done[b.Key], done[l.Key] = true, true
	}

	keys := map[string]bool{}
	for _, ks := range [][]string{baseKeys, localKeys, remoteKeys} {
		for _, k := range ks {
			keys[k] = true
		}
	}
	var deletions []*Action
	for _, k := range slices.Sorted(maps.Keys(keys)) {
		if under(k) || Ignores(k) {
			continue
		}
		a := &Action{Key: k, Local: local[k], Remote: remote[k], Base: base[k]}
		l, r, b := a.Local != nil, a.Remote != nil, a.Base != nil
		switch {
		case l && r && b:
			lc, rc := localChanged(a.Local, a.Base, racy), remoteChanged(a.Remote, a.Base)
			switch {
			case lc && rc:
				a.Kind = Conflict
			case lc:
				a.Kind = Upload
			case rc:
				a.Kind = Download
			case needsHash(a.Local, a.Base, racy):
				a.Kind = refresh
			}
		case l && r && a.Local.Size != a.Remote.Size:
			a.Kind = Conflict
		case l && r:
			a.Kind = Compare
		case l && b && !localChanged(a.Local, a.Base, racy):
			a.Kind = TrashLocal
		case r && b && !remoteChanged(a.Remote, a.Base):
			a.Kind = TrashRemote
		case l:
			a.Kind = Upload
		case r:
			a.Kind = Download
		case b:
			a.Kind = forget
		}
		switch {
		case a.Kind == "":
		case a.deletes():
			deletions = append(deletions, a)
		default:
			if big := in.tooLarge(a); big != nil {
				p.Large = append(p.Large, *big)
			} else {
				p.Actions = append(p.Actions, a)
			}
		}
	}
	// A large file already declined is held silently.
	p.Large = slices.DeleteFunc(p.Large, func(f LargeFile) bool { return in.state.Large[f.Key] == Deny })

	in.guard(p, deletions)
	return p
}

func (in *planInput) tooLarge(a *Action) *LargeFile {
	limit := in.rules.LargeAbove
	if limit <= 0 || a.quiet() || in.state.Large[a.Key] == Allow {
		return nil
	}
	if a.Remote != nil && a.Kind != Upload && a.Remote.Size > limit {
		return &LargeFile{a.Key, a.Remote.Size, ICloud}
	}
	if a.Local != nil && a.Kind != Download && a.Local.Size > limit {
		return &LargeFile{a.Key, a.Local.Size, Here}
	}
	return nil
}

// guard decides which deletions wait for the user. A question already open
// absorbs new deletions, so a set that shrinks below the limit is still asked
// about. A side that became completely empty always asks: that is usually a
// fault, such as an unmounted disk.
func (in *planInput) guard(p *Plan, deletions []*Action) {
	open, pending := 0, false
	for _, d := range deletions {
		if !in.confirmed[d.Key] {
			open++
			_, was := in.state.Pending[d.Key]
			pending = pending || was
		}
	}
	emptied := len(in.local.Files) == 0 || len(in.remote.Files) == 0
	hold := pending || emptied || !in.rules.OnlyWholeFolder && open > in.rules.AskAbove
	for _, d := range deletions {
		if in.confirmed[d.Key] || !hold {
			p.Actions = append(p.Actions, d)
			continue
		}
		q := Deletion{Key: d.Key, From: Here, Since: in.nowMS}
		if d.Kind == TrashLocal {
			q.From = ICloud
		}
		if old, ok := in.state.Pending[d.Key]; ok {
			q.Since = old.Since
		}
		p.Parked = append(p.Parked, q)
	}
}
