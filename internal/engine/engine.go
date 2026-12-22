package engine

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"hash"
	"io"
	"maps"
	"path"
	"slices"
	"strings"
	"sync"
	"time"
)

// Options configure an Engine. Zero values are filled with defaults.
type Options struct {
	Rules   Rules
	Workers int // transfers at once; each mostly waits on the network
	Now     func() time.Time
	Log     func(format string, args ...any)
	// Wrote is called just before the engine changes a local path, so the
	// watcher can tell its own writes from the user's.
	Wrote func(key string)
}

// Engine syncs one folder. Run one cycle at a time.
type Engine struct {
	local  Local
	remote Remote
	store  Store
	opt    Options

	mu        sync.Mutex // guards everything below while workers run
	state     *State
	confirmed map[string]bool
	bundles   map[string]string // key -> etag of files known to be unsupported
	cache     *RemoteScan
	cacheAt   time.Time
}

// New returns an engine for one folder.
func New(l Local, r Remote, s Store, opt Options) *Engine {
	if opt.Workers < 1 {
		opt.Workers = 4
	}
	if opt.Now == nil {
		opt.Now = time.Now
	}
	if opt.Log == nil {
		opt.Log = func(string, ...any) {}
	}
	if opt.Wrote == nil {
		opt.Wrote = func(string) {}
	}
	if opt.Rules.Racy == 0 {
		opt.Rules.Racy = 2 * time.Second
	}
	return &Engine{local: l, remote: r, store: s, opt: opt, confirmed: map[string]bool{}, bundles: map[string]string{}}
}

// Done is a finished step that changed a file.
type Done struct {
	Kind      Kind
	Key, From string
	Size      int64
	Aside     string // for a conflict: where the other version went
}

// Problem is a path that did not sync, and why.
type Problem struct {
	Key string
	Err error
}

// Result is what one cycle did. Err is set when the cycle could not run to the
// end; nothing after that point was changed.
type Result struct {
	Err         error
	Done        []Done
	Retry       []Problem // changed mid-cycle; the next cycle decides again
	Failed      []Problem
	Unsupported []string  // Mac bundles, left alone
	Refused     []Skipped // names that cannot sync
	Parked      []Deletion
	Large       []LargeFile
	Cached      bool          // planned against the previous iCloud scan
	Listed      time.Duration // how long a new iCloud scan took
}

// Cycle options.
type Cycle struct {
	// ReuseWithin plans against the last iCloud scan if it is at most this old.
	// Safe for local edits: every write checks iCloud's etag again.
	ReuseWithin time.Duration
	Progress    func(done, total int, key string)
}

func (e *Engine) load() error {
	if e.state != nil {
		return nil
	}
	s, err := e.store.Load()
	if err != nil {
		return fmt.Errorf("could not read the sync record: %w", err)
	}
	e.state = s
	return nil
}

// Confirm lets these held deletions go ahead in the next cycle.
func (e *Engine) Confirm(keys []string) {
	e.mu.Lock()
	defer e.mu.Unlock()
	for _, k := range keys {
		e.confirmed[k] = true
	}
}

// Restore forgets these paths, so the next cycle copies each one back from the
// side that still has it.
func (e *Engine) Restore(keys []string) error {
	e.mu.Lock()
	defer e.mu.Unlock()
	if err := e.load(); err != nil {
		return err
	}
	for _, k := range keys {
		delete(e.state.Base, k)
		delete(e.state.Pending, k)
		delete(e.confirmed, k)
		if err := e.store.DeleteBase(k); err != nil {
			return err
		}
	}
	return e.store.SetPending(e.state.Pending)
}

// AnswerLarge records the decision about a file above the size limit.
func (e *Engine) AnswerLarge(key string, a Answer) error {
	e.mu.Lock()
	defer e.mu.Unlock()
	if err := e.load(); err != nil {
		return err
	}
	e.state.Large[key] = a
	return e.store.SetLarge(key, a)
}

// Release drops everything held in memory between cycles.
func (e *Engine) Release() {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.state, e.cache = nil, nil
}

// Run performs one cycle: scan both sides, plan, and carry the plan out.
func (e *Engine) Run(ctx context.Context, c Cycle) *Result {
	res := &Result{}
	e.mu.Lock()
	err := e.load()
	e.mu.Unlock()
	if err != nil {
		res.Err = err
		return res
	}
	local, err := e.local.Scan(ctx, func(k string) bool { return e.state.Base[k] != nil })
	if err != nil {
		res.Err = fmt.Errorf("could not read the folder on this computer: %w", err)
		return res
	}
	remote, err := e.scanRemote(ctx, c, res)
	if err != nil {
		res.Err = err
		return res
	}
	if err := e.hash(ctx, local); err != nil {
		res.Err = fmt.Errorf("could not read a file: %w", err)
		return res
	}
	clash(local, remote)
	res.Refused = append(slices.Clone(local.Skipped), remote.Skipped...)

	e.mu.Lock()
	confirmed := maps.Clone(e.confirmed)
	e.mu.Unlock()
	in := planInput{state: e.state, local: local, remote: remote, rules: e.opt.Rules, confirmed: confirmed, nowMS: e.opt.Now().UnixMilli()}
	plan := makePlan(in)
	e.dropStale(confirmed, plan)
	dirsBefore := maps.Clone(e.state.Dirs)
	res.Parked, res.Large = plan.Parked, plan.Large
	if err := e.setPending(plan.Parked); err != nil {
		res.Err = err
		return res
	}

	taken := &names{m: map[string]bool{}}
	for k := range local.Files {
		taken.m[Fold(k)] = true
	}
	for k := range remote.Files {
		taken.m[Fold(k)] = true
	}
	r := &run{e: e, res: res, taken: taken, progress: c.Progress}
	var first, last []*Action
	for _, a := range plan.Actions {
		if a.deletes() {
			last = append(last, a)
		} else {
			first = append(first, a)
		}
		if !a.quiet() {
			r.total++
		}
	}
	r.all(ctx, first)
	// Copies before deletions: a deletion often follows from a new file, and the
	// other devices must never see the first without the second.
	last = slices.DeleteFunc(last, func(a *Action) bool {
		return a.Kind == TrashRemote && r.badUp || a.Kind == TrashLocal && r.badDown
	})
	r.all(ctx, last)
	if r.fatal == nil && ctx.Err() == nil {
		r.dirs(ctx, local, remote, dirsBefore)
	}
	res.Err = r.fatal
	if res.Err == nil {
		res.Err = ctx.Err()
	}
	return res
}

func (e *Engine) scanRemote(ctx context.Context, c Cycle, res *Result) (*RemoteScan, error) {
	if e.cache == nil || c.ReuseWithin == 0 || e.opt.Now().Sub(e.cacheAt) > c.ReuseWithin {
		at := e.opt.Now()
		e.cache = nil
		s, err := e.remote.Scan(ctx)
		if err != nil {
			return nil, err
		}
		res.Listed = e.opt.Now().Sub(at)
		e.cache, e.cacheAt = s, at
	} else {
		res.Cached = true
	}
	return &RemoteScan{maps.Clone(e.cache.Files), maps.Clone(e.cache.Dirs), slices.Clone(e.cache.Skipped)}, nil
}

// clash refuses paths that are a file on one side and a folder on the other.
func clash(l *LocalScan, r *RemoteScan) {
	const why = "a file on one side and a folder on the other"
	for k := range l.Files {
		if r.Dirs[k] {
			l.Skipped = append(l.Skipped, Skipped{k, why})
		}
	}
	for k := range r.Files {
		if l.Dirs[k] {
			r.Skipped = append(r.Skipped, Skipped{k, why})
		}
	}
}

// dropStale forgets confirmations whose deletion is no longer planned (the file
// came back), so they cannot wave through a later, different deletion.
func (e *Engine) dropStale(confirmed map[string]bool, p *Plan) {
	for _, a := range p.Actions {
		if a.deletes() {
			delete(confirmed, a.Key)
		}
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	for k := range confirmed {
		delete(e.confirmed, k)
	}
}

func (e *Engine) setPending(parked []Deletion) error {
	next := make(map[string]Deletion, len(parked))
	for _, d := range parked {
		next[d.Key] = d
	}
	if maps.Equal(next, e.state.Pending) {
		return nil
	}
	e.state.Pending = next
	return e.store.SetPending(next)
}

// hash reads the files the planner cannot judge by stamp. A file that vanished
// meanwhile is dropped: it is genuinely gone. Any other failure aborts, because
// an unreadable file must never look deleted.
func (e *Engine) hash(ctx context.Context, s *LocalScan) error {
	for k, l := range s.Files {
		if !needsHash(l, e.state.Base[k], e.opt.Rules.Racy) {
			continue
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		l.HashedAt = e.opt.Now().UnixNano()
		h, err := e.hashFile(k)
		if errors.Is(err, ErrNotExist) {
			delete(s.Files, k)
			continue
		}
		if err != nil {
			return fmt.Errorf("%s: %w", k, err)
		}
		l.Hash = h
	}
	return nil
}

func (e *Engine) hashFile(key string) (string, error) {
	f, err := e.local.Open(key)
	if err != nil {
		return "", err
	}
	defer f.Close()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

type names struct {
	mu sync.Mutex
	m  map[string]bool
}

// aside claims a free name for the other version of a conflict:
// "Notes/idea.md" becomes "Notes/idea (conflict 2026-09-29 1430).md".
func (n *names) aside(key string, when time.Time) string {
	n.mu.Lock()
	defer n.mu.Unlock()
	dir, file := path.Split(key)
	ext := path.Ext(file)
	stem := strings.TrimSuffix(file, ext)
	if stem == "" { // ".profile" has no extension
		stem, ext = file, ""
	}
	for i := 1; ; i++ {
		extra := ""
		if i > 1 {
			extra = fmt.Sprintf(" %d", i)
		}
		c := fmt.Sprintf("%s%s (conflict %s%s)%s", dir, stem, when.Format("2006-01-02 1504"), extra, ext)
		if !n.m[Fold(c)] {
			n.m[Fold(c)] = true
			return c
		}
	}
}

// run is the execution of one plan.
type run struct {
	e        *Engine
	res      *Result
	taken    *names
	progress func(int, int, string)

	mu             sync.Mutex
	total, n       int
	fatal          error
	badUp, badDown bool
}

func (r *run) all(ctx context.Context, actions []*Action) {
	queue := make(chan *Action)
	var wg sync.WaitGroup
	for range min(r.e.opt.Workers, len(actions)) {
		wg.Go(func() {
			for a := range queue {
				if !r.stopped(ctx) {
					r.one(ctx, a)
				}
			}
		})
	}
	for _, a := range actions {
		if r.stopped(ctx) {
			break
		}
		queue <- a
	}
	close(queue)
	wg.Wait()
}

func (r *run) stopped(ctx context.Context) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.fatal != nil || ctx.Err() != nil
}

func (r *run) one(ctx context.Context, a *Action) {
	if r.progress != nil && !a.quiet() {
		r.mu.Lock()
		n := r.n
		r.mu.Unlock()
		r.progress(n, r.total, a.Key)
	}
	done, err := r.do(ctx, a)

	r.mu.Lock()
	defer r.mu.Unlock()
	if err != nil && !errors.Is(err, ErrUnsupported) {
		switch a.Kind {
		case Upload, MoveRemote:
			r.badUp = true
		case Download, RenameLocal:
			r.badDown = true
		case Compare, Conflict:
			r.badUp, r.badDown = true, true
		}
	}
	switch {
	case err == nil:
		if done != nil {
			r.res.Done = append(r.res.Done, *done)
		}
	case errors.Is(err, ErrAuth):
		r.fatal = err
	case ctx.Err() != nil:
	case errors.Is(err, ErrUnsupported):
		r.res.Unsupported = append(r.res.Unsupported, a.Key)
	case errors.Is(err, ErrChanged), errors.Is(err, ErrNotExist):
		r.e.mu.Lock()
		r.e.cache = nil // iCloud may have moved on; walk it next time
		r.e.mu.Unlock()
		r.res.Retry = append(r.res.Retry, Problem{a.Key, err})
	default:
		r.res.Failed = append(r.res.Failed, Problem{a.Key, err})
	}
	if !a.quiet() {
		r.n++
	}
}

// unchanged fails unless the local file is exactly as scanned.
func (e *Engine) unchanged(l *LocalFile) error {
	st, err := e.local.Stat(l.Key)
	if errors.Is(err, ErrNotExist) {
		return fmt.Errorf("the file on this computer disappeared: %w", ErrChanged)
	}
	if err != nil {
		return err
	}
	if st != l.Stamp {
		return fmt.Errorf("the file on this computer was edited: %w", ErrChanged)
	}
	if e.opt.Now().UnixNano()-st.Mtime < int64(e.opt.Rules.Racy) {
		// So recent that another edit could carry the same timestamp.
		if h, err := e.hashFile(l.Key); err != nil {
			return err
		} else if l.Hash == "" || h != l.Hash {
			return fmt.Errorf("the file on this computer was just edited: %w", ErrChanged)
		}
	}
	return nil
}

func (e *Engine) record(key, hash string, st Stamp, hashedAt int64, f *RemoteFile) error {
	b := &Base{Key: key, Stamp: st, Hash: hash, HashedAt: hashedAt, Etag: f.Etag, DocID: f.DocID}
	e.mu.Lock()
	defer e.mu.Unlock()
	e.state.Base[key] = b
	if err := e.store.PutBase(b); err != nil {
		return err
	}
	for d := Parent(key); d != "" && !e.state.Dirs[d]; d = Parent(d) {
		e.state.Dirs[d] = true
		if err := e.store.PutDir(d); err != nil {
			return err
		}
	}
	return nil
}

func (e *Engine) forget(key string) error {
	e.mu.Lock()
	defer e.mu.Unlock()
	delete(e.state.Base, key)
	return e.store.DeleteBase(key)
}

// note keeps the cached iCloud scan true after our own change there.
func (e *Engine) note(key string, f *RemoteFile) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.cache == nil {
		return
	}
	if f == nil {
		delete(e.cache.Files, key)
		return
	}
	e.cache.Files[key] = f
	for d := Parent(key); d != ""; d = Parent(d) {
		e.cache.Dirs[d] = true
	}
}

type hashReader struct {
	r io.Reader
	h hash.Hash
	n int64
}

func (h *hashReader) Read(p []byte) (int, error) {
	n, err := h.r.Read(p)
	h.h.Write(p[:n])
	h.n += int64(n)
	return n, err
}

// upload sends the local file at key and records it with the stamp taken
// before the read: an edit during the read changes the stamp, so the next cycle
// looks again rather than trusting this record.
func (e *Engine) upload(ctx context.Context, key string, st Stamp, old *RemoteFile) error {
	at := e.opt.Now().UnixNano()
	f, err := e.local.Open(key)
	if err != nil {
		return err
	}
	defer f.Close()
	hr := &hashReader{r: f, h: sha256.New()}
	up, err := e.remote.Upload(ctx, key, hr, st.Size, st.Mtime/1e6, old)
	if err != nil {
		if now, serr := e.local.Stat(key); serr == nil && now.Size != st.Size {
			return fmt.Errorf("the file was edited during the upload: %w", ErrChanged)
		}
		return err
	}
	e.note(key, up)
	if hr.n != st.Size {
		return fmt.Errorf("%s: sent %d of %d bytes: %w", key, hr.n, st.Size, ErrChanged)
	}
	return e.record(key, hex.EncodeToString(hr.h.Sum(nil)), st, at, up)
}

// staged is a finished download with its content known.
type staged struct {
	Staged
	hash string
	size int64
}

func (e *Engine) fetch(ctx context.Context, f *RemoteFile) (*staged, error) {
	s, err := e.local.Stage()
	if err != nil {
		return nil, err
	}
	if err := e.remote.Download(ctx, f, s); err != nil {
		s.Discard()
		return nil, err
	}
	h, n, err := s.Finish()
	if err != nil {
		s.Discard()
		return nil, err
	}
	return &staged{s, h, n}, nil
}

// place puts a finished download at key and records it as in sync with f.
func (e *Engine) place(s *staged, key string, f *RemoteFile, replace bool) error {
	e.opt.Wrote(key)
	st, err := e.local.Commit(s, key, f.Modified, replace)
	if err != nil {
		return err
	}
	return e.record(key, s.hash, st, e.opt.Now().UnixNano(), f)
}

func (r *run) do(ctx context.Context, a *Action) (*Done, error) {
	e := r.e
	done := &Done{Kind: a.Kind, Key: a.Key, From: a.From}
	switch a.Kind {
	case Upload:
		if err := e.unchanged(a.Local); err != nil {
			return nil, err
		}
		done.Size = a.Local.Size
		return done, e.upload(ctx, a.Key, a.Local.Stamp, a.Remote)

	case Download:
		if r.knownBundle(a.Remote) {
			return nil, ErrUnsupported
		}
		s, err := e.fetch(ctx, a.Remote)
		if err != nil {
			return nil, r.noteBundle(a.Remote, err)
		}
		defer s.Discard()
		// After the download, right before the write: an edit made while a slow
		// download ran must not be overwritten.
		if a.Local != nil {
			if err := e.unchanged(a.Local); err != nil {
				return nil, err
			}
		}
		done.Size = s.size
		return done, e.place(s, a.Key, a.Remote, a.Local != nil)

	case Compare, Conflict:
		return r.conflict(ctx, a)

	case TrashLocal:
		if err := e.unchanged(a.Local); err != nil {
			return nil, err
		}
		e.opt.Wrote(a.Key)
		if err := e.local.Trash(a.Key); err != nil {
			return nil, err
		}
		return done, r.gone(a.Key)

	case TrashRemote:
		if _, err := e.local.Stat(a.Key); err == nil {
			return nil, fmt.Errorf("the file is back on this computer: %w", ErrChanged)
		} else if !errors.Is(err, ErrNotExist) {
			return nil, err
		}
		if err := e.remote.Trash(ctx, a.Remote); err != nil {
			return nil, err
		}
		e.note(a.Key, nil)
		return done, r.gone(a.Key)

	case RenameLocal:
		// A move changes the etag, so it cannot tell a pure rename from a rename
		// plus an edit. Fetch and compare, or the edit would count as synced.
		var edited *staged
		if a.Remote.Etag != a.Base.Etag {
			s, err := e.fetch(ctx, a.Remote)
			if err != nil {
				return nil, err
			}
			defer s.Discard()
			if s.hash != a.Base.Hash {
				edited = s
			}
		}
		if err := e.unchanged(a.Local); err != nil {
			return nil, err
		}
		e.opt.Wrote(a.From)
		e.opt.Wrote(a.Key)
		if err := e.local.Rename(a.From, a.Key); err != nil {
			return nil, err
		}
		if err := e.forget(a.From); err != nil {
			return nil, err
		}
		if edited != nil {
			return done, e.place(edited, a.Key, a.Remote, true)
		}
		st, err := e.local.Stat(a.Key) // a rename changes ctime
		if err != nil {
			return nil, err
		}
		return done, e.record(a.Key, a.Base.Hash, st, a.Base.HashedAt, a.Remote)

	case MoveRemote:
		m, err := e.remote.Move(ctx, a.Remote, a.Key)
		if err != nil {
			return nil, err
		}
		e.note(a.From, nil)
		e.note(a.Key, m)
		if err := e.forget(a.From); err != nil {
			return nil, err
		}
		return done, e.record(a.Key, a.Local.Hash, a.Local.Stamp, a.Local.HashedAt, m)

	case forget:
		return nil, e.forget(a.Key)

	case refresh:
		return nil, e.record(a.Key, a.Base.Hash, a.Local.Stamp, a.Local.HashedAt, a.Remote)
	}
	return nil, fmt.Errorf("unknown step %q", a.Kind)
}

func (r *run) gone(key string) error {
	r.e.mu.Lock()
	delete(r.e.confirmed, key)
	r.e.mu.Unlock()
	return r.e.forget(key)
}

func (r *run) knownBundle(f *RemoteFile) bool {
	r.e.mu.Lock()
	defer r.e.mu.Unlock()
	return f.Etag != "" && r.e.bundles[f.Key] == f.Etag
}

func (r *run) noteBundle(f *RemoteFile, err error) error {
	if errors.Is(err, ErrUnsupported) {
		r.e.mu.Lock()
		r.e.bundles[f.Key] = f.Etag
		r.e.mu.Unlock()
	}
	return err
}

// conflict keeps both versions, unless their content turns out to be equal.
// The newer one keeps the name; the other goes aside, on both sides. Each step
// leaves both versions somewhere, so a failure in between loses nothing.
func (r *run) conflict(ctx context.Context, a *Action) (*Done, error) {
	e := r.e
	if r.knownBundle(a.Remote) {
		return nil, ErrUnsupported
	}
	s, err := e.fetch(ctx, a.Remote)
	if err != nil {
		return nil, r.noteBundle(a.Remote, err)
	}
	defer s.Discard()
	if s.hash == a.Local.Hash {
		return nil, e.record(a.Key, s.hash, a.Local.Stamp, a.Local.HashedAt, a.Remote)
	}
	if err := e.unchanged(a.Local); err != nil {
		return nil, err
	}
	aside := r.taken.aside(a.Key, e.opt.Now())
	done := &Done{Kind: Conflict, Key: a.Key, Aside: aside, Size: s.size}
	e.opt.Wrote(aside)

	if a.Local.Mtime/1e6 > a.Remote.Modified {
		// Ours is newer. iCloud's version first becomes a new file on both sides.
		st, err := e.local.Commit(s, aside, a.Remote.Modified, false)
		if err != nil {
			return nil, err
		}
		if err := e.upload(ctx, aside, st, nil); err != nil {
			return nil, err
		}
		return done, e.upload(ctx, a.Key, a.Local.Stamp, a.Remote)
	}
	e.opt.Wrote(a.Key)
	if err := e.local.Rename(a.Key, aside); err != nil {
		return nil, err
	}
	if err := e.place(s, a.Key, a.Remote, false); err != nil {
		return nil, err
	}
	// If this upload fails, the next cycle sees an ordinary new file.
	st, err := e.local.Stat(aside)
	if err != nil {
		return nil, err
	}
	return done, e.upload(ctx, aside, st, nil)
}

// dirs brings folders in line after the files: creates new ones, empty or not,
// and removes those deleted on the other side once nothing is left in them.
func (r *run) dirs(ctx context.Context, l *LocalScan, rs *RemoteScan, base map[string]bool) {
	e := r.e
	fail := func(k string, err error) {
		if errors.Is(err, ErrAuth) {
			r.fatal = err
		}
		r.res.Failed = append(r.res.Failed, Problem{k, err})
	}
	refused := map[string]bool{}
	for _, s := range r.res.Refused {
		refused[s.Key] = true
	}
	var gone []string
	all := map[string]bool{}
	for _, m := range []map[string]bool{l.Dirs, rs.Dirs, base} {
		maps.Copy(all, m)
	}
	put := func(k string) error {
		if e.state.Dirs[k] {
			return nil
		}
		e.state.Dirs[k] = true
		return e.store.PutDir(k)
	}
	for _, k := range slices.Sorted(maps.Keys(all)) {
		if r.fatal != nil || ctx.Err() != nil {
			return
		}
		here, there := l.Dirs[k], rs.Dirs[k]
		var err error
		switch {
		case refused[k] || Ignores(k):
		case here && there:
			err = put(k)
		case (here || there) && base[k]:
			gone = append(gone, k)
		case here:
			if err = e.remote.Mkdir(ctx, k); err == nil {
				if e.cache != nil {
					e.cache.Dirs[k] = true
				}
				err = put(k)
			}
		case there:
			e.opt.Wrote(k)
			if err = e.local.Mkdir(k); err == nil {
				err = put(k)
			}
		default: // gone from both
			delete(e.state.Dirs, k)
			err = e.store.DeleteDir(k)
		}
		if err != nil {
			fail(k, err)
		}
	}
	// While a deletion question is open the scan itself is in doubt.
	if len(r.res.Parked) > 0 || r.badUp || r.badDown {
		return
	}
	for _, k := range slices.Backward(gone) { // deepest first
		if r.fatal != nil || ctx.Err() != nil {
			return
		}
		removed := true
		if l.Dirs[k] {
			e.opt.Wrote(k)
			removed = e.local.Rmdir(k) == nil
		} else {
			ok, err := e.remote.Rmdir(ctx, k)
			if err != nil && !errors.Is(err, ErrChanged) {
				fail(k, err)
			}
			removed = ok && err == nil
			if removed && e.cache != nil {
				delete(e.cache.Dirs, k)
			}
		}
		if removed {
			delete(e.state.Dirs, k)
			if err := e.store.DeleteDir(k); err != nil {
				fail(k, err)
			}
		}
	}
}

// Unwrap gives a Local its own Staged back.
func (s *staged) Unwrap() Staged { return s.Staged }
