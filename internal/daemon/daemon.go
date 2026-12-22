// Package daemon runs the syncs in the background and answers the window.
package daemon

import (
	"context"
	"errors"
	"fmt"
	"log"
	"math/rand/v2"
	"net"
	"os"
	"path/filepath"
	"runtime/debug"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/biomassa/licloud/internal/apple"
	"github.com/biomassa/licloud/internal/config"
	"github.com/biomassa/licloud/internal/engine"
	"github.com/biomassa/licloud/internal/localfs"
	"github.com/biomassa/licloud/internal/remote"
	"github.com/biomassa/licloud/internal/state"
)

// Mode is the overall condition, in order of what the user should see first.
type Mode string

const (
	SignedOut Mode = "signed-out"
	Paused    Mode = "paused"
	Question  Mode = "question"
	Syncing   Mode = "syncing"
	Offline   Mode = "offline"
	Problem   Mode = "problem"
	Idle      Mode = "idle"
)

// FolderStatus is one folder as the window shows it.
type FolderStatus struct {
	config.Folder
	Mode        Mode               `json:"mode"`
	Done        int                `json:"done"`
	Total       int                `json:"total"`
	Checked     int64              `json:"checked"` // unix ms of the last full check
	Error       string             `json:"error,omitempty"`
	Failed      []Failure          `json:"failed,omitempty"`
	Unsupported []string           `json:"unsupported,omitempty"`
	Refused     []engine.Skipped   `json:"refused,omitempty"`
	Deletions   []engine.Deletion  `json:"deletions,omitempty"`
	Large       []engine.LargeFile `json:"large,omitempty"`
}

// Failure is a file that did not sync.
type Failure struct {
	Path  string `json:"path"`
	Error string `json:"error"`
}

// Limits are the numbers the user can change.
type Limits struct {
	CheckSeconds  int   `json:"check_seconds"`
	ArdiaSeconds  int   `json:"ardia_check_seconds"`
	AskDeletions  int   `json:"ask_above_deletions"`
	AskLargeBytes int64 `json:"ask_above_bytes"`
}

// Status is everything the window and the tray show.
type Status struct {
	Rev     int            `json:"rev"`
	Mode    Mode           `json:"mode"`
	Paused  bool           `json:"paused"`
	Ended   bool           `json:"ended"` // Apple ended the session, not the user
	AppleID string         `json:"apple_id"`
	Checked int64          `json:"checked"`
	Base    string         `json:"base"`
	Limits  Limits         `json:"limits"`
	Folders []FolderStatus `json:"folders"`
}

// remoteDrive is what the daemon needs from a signed-in session.
type remoteDrive = *apple.Drive

type folder struct {
	cfg    config.Folder
	st     FolderStatus
	fs     *localfs.FS
	eng    *engine.Engine
	watch  *watcher
	due    time.Time // next full check
	dirty  time.Time // when the last local change settles; zero if none
	last   time.Time // last run for a local change
	faults int
	shaky  int                          // cycles in a row with passing server errors on single files
	todo   []func(*engine.Engine) error // answers, applied between cycles
	stale  bool                         // reopen before the next cycle
	busy   bool                         // a cycle is running; only it may touch fs, eng and watch
	cancel context.CancelFunc           // stops that cycle
	scan   time.Duration                // how long the last listing of iCloud took
}

// Daemon owns the session, the folders and the loop.
type Daemon struct {
	path string
	db   *state.DB
	open func(appleID string) (*apple.Auth, error)
	log  *log.Logger

	wake   chan struct{}
	notify func(Status) // called without the lock, on every change

	signMu sync.Mutex // one sign-in step at a time

	mu      sync.Mutex
	cfg     config.Config
	auth    *apple.Auth
	drive   remoteDrive
	signed  bool
	ended   bool
	checked bool // whether the saved session was tried
	folders []*folder
	rev     int
	changed chan struct{}
	removed []*folder // to be closed by the loop
	jobs    []*job    // while there are any, no cycle starts
}

// job is work that must not meet a running cycle.
type job struct {
	fn   func() error
	done chan error
}

// Settings of the loop.
const (
	quiet     = 3 * time.Second  // a local change waits for silence
	minLocal  = 15 * time.Second // between two runs for local changes
	shakyMax  = 3
	shakyWait = 10 * time.Second // times the number of tries
	maxWait   = 30 * time.Minute // longest pause after repeated server faults
	atOnce    = 2                // folders synced at the same time
	restTimes = 10               // a slow folder rests this many times as long as its listing took
)

// slowScan makes a folder a slow one. Only one slow folder runs at a time, so
// that the others go on syncing meanwhile.
var slowScan = 10 * time.Second

// New prepares a daemon. notify is called whenever the status changes.
func New(cfgPath string, db *state.DB, open func(string) (*apple.Auth, error), notify func(Status)) (*Daemon, error) {
	cfg, err := config.Load(cfgPath)
	if err != nil {
		return nil, fmt.Errorf("could not read %s: %w", cfgPath, err)
	}
	d := &Daemon{path: cfgPath, db: db, open: open, log: log.New(os.Stderr, "", 0), wake: make(chan struct{}, 1),
		notify: notify, cfg: cfg, changed: make(chan struct{})}
	for _, f := range cfg.Folders {
		d.folders = append(d.folders, newFolder(f))
	}
	return d, nil
}

func newFolder(f config.Folder) *folder {
	return &folder{cfg: f, st: FolderStatus{Folder: f, Mode: Idle}}
}

func (d *Daemon) poke() {
	select {
	case d.wake <- struct{}{}:
	default:
	}
}

// update changes state under the lock and tells everyone.
func (d *Daemon) update(fn func()) {
	d.mu.Lock()
	fn()
	d.rev++
	close(d.changed)
	d.changed = make(chan struct{})
	s := d.statusLocked()
	d.mu.Unlock()
	if d.notify != nil {
		d.notify(s)
	}
}

func (d *Daemon) statusLocked() Status {
	s := Status{Rev: d.rev, Mode: Idle, Paused: d.cfg.Paused, Ended: d.ended, AppleID: d.cfg.AppleID, Base: d.cfg.Base,
		Limits: Limits{d.cfg.CheckSeconds, d.cfg.ArdiaSeconds, d.cfg.AskDeletions, d.cfg.AskLargeBytes}, Folders: []FolderStatus{}}
	order := []Mode{Idle, Problem, Offline, Syncing, Question}
	for _, f := range d.folders {
		s.Folders = append(s.Folders, f.st)
		if slices.Index(order, f.st.Mode) > slices.Index(order, s.Mode) {
			s.Mode = f.st.Mode
		}
		if s.Checked == 0 || f.st.Checked < s.Checked {
			s.Checked = f.st.Checked
		}
	}
	switch {
	case !d.signed && d.checked || d.cfg.AppleID == "":
		s.Mode = SignedOut
	case d.cfg.Paused:
		s.Mode = Paused
	}
	return s
}

// Status returns the current status.
func (d *Daemon) Status() Status {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.statusLocked()
}

// Wait returns the status once it is newer than rev.
func (d *Daemon) Wait(ctx context.Context, rev int) Status {
	for {
		d.mu.Lock()
		s, ch := d.statusLocked(), d.changed
		d.mu.Unlock()
		if s.Rev != rev {
			return s
		}
		select {
		case <-ch:
		case <-ctx.Done():
			return s
		}
	}
}

// Run is the loop. It does nothing at all between two events.
func (d *Daemon) Run(ctx context.Context) {
	var cycles sync.WaitGroup
	defer func() {
		cycles.Wait()
		d.mu.Lock()
		defer d.mu.Unlock()
		for _, f := range append(slices.Clone(d.folders), d.removed...) {
			f.close()
		}
		for _, j := range d.jobs {
			j.done <- context.Canceled
		}
		d.jobs = nil
	}()
	for ctx.Err() == nil {
		d.between()
		f, full, wait := d.next(time.Now())
		if f != nil {
			c, cancel := context.WithCancel(ctx)
			d.mu.Lock()
			f.busy, f.cancel, f.dirty = true, cancel, time.Time{}
			if !full {
				f.last = time.Now()
			}
			d.mu.Unlock()
			cycles.Go(func() {
				defer cancel()
				d.cycle(c, f, full)
				d.poke()
			})
			continue
		}
		t := time.NewTimer(wait)
		select {
		case <-ctx.Done():
		case <-d.wake:
		case <-t.C:
		}
		t.Stop()
	}
}

// between closes removed folders, and runs the waiting jobs once no cycle runs.
func (d *Daemon) between() {
	d.mu.Lock()
	var dead []*folder
	d.removed = slices.DeleteFunc(d.removed, func(f *folder) bool {
		if !f.busy {
			dead = append(dead, f)
		}
		return !f.busy
	})
	var jobs []*job
	if !slices.ContainsFunc(append(slices.Clone(d.folders), d.removed...), func(f *folder) bool { return f.busy }) {
		jobs, d.jobs = d.jobs, nil
	}
	d.mu.Unlock()
	for _, f := range dead {
		f.close()
		if err := d.db.Drop(f.cfg.ID); err != nil { // again: its last cycle may have written more
			d.log.Printf("%s: %v", f.cfg.Path, err)
		}
	}
	for _, j := range jobs {
		j.done <- j.fn()
	}
}

// next picks a folder to sync now, or how long to sleep. The folder that has
// waited longest goes first: in a fixed order, a slow folder and the ones before
// it could keep the last one waiting forever.
func (d *Daemon) next(now time.Time) (*folder, bool, time.Duration) {
	d.mu.Lock()
	defer d.mu.Unlock()
	const long = 24 * time.Hour
	if d.cfg.Paused || d.cfg.AppleID == "" || d.checked && !d.signed || len(d.jobs) > 0 {
		return nil, false, long
	}
	running, slow := 0, false
	for _, f := range append(slices.Clone(d.folders), d.removed...) {
		if f.busy {
			running++
			slow = slow || f.scan > slowScan
		}
	}
	if running >= atOnce {
		return nil, false, long // the end of a cycle wakes the loop
	}
	var first *folder
	at := now.Add(long)
	for _, f := range d.folders {
		if f.busy || slow && f.scan > slowScan {
			continue
		}
		if slices.ContainsFunc(d.removed, func(o *folder) bool { return o.cfg.Overlaps(f.cfg) }) {
			continue // removed and added again: the old one must be closed first
		}
		ready := f.due
		if !f.dirty.IsZero() && f.faults == 0 {
			local := f.dirty
			if e := f.last.Add(minLocal); e.After(local) {
				local = e
			}
			if local.Before(ready) {
				ready = local
			}
		}
		if ready.Before(at) {
			first, at = f, ready
		}
	}
	if first == nil || at.After(now) {
		return nil, false, at.Sub(now)
	}
	return first, !first.due.After(now), 0
}

// ardiaRunning checks the process that holds Ardia's lock file.
func ardiaRunning() bool {
	b, err := os.ReadFile(filepath.Join(filepath.Dir(config.Dir("XDG_DATA_HOME", ".local/share")), "ardia-gpui", "ardia.lock"))
	if err != nil {
		return false
	}
	pid, err := strconv.Atoi(strings.TrimSpace(string(b)))
	if err != nil || pid <= 0 {
		return false
	}
	comm, err := os.ReadFile(fmt.Sprintf("/proc/%d/comm", pid))
	return err == nil && strings.HasPrefix(string(comm), "ardia")
}

func (d *Daemon) interval(f *folder) time.Duration {
	s := d.cfg.CheckSeconds
	if f.cfg.IsArdia() && d.cfg.ArdiaSeconds < s && ardiaRunning() {
		s = d.cfg.ArdiaSeconds
	}
	return time.Duration(s) * time.Second
}

// rest is the pause between two checks. Listing a slow folder costs Apple and
// this computer much more, so it rests longer.
func (d *Daemon) rest(f *folder) time.Duration {
	if f.scan > slowScan {
		return max(d.interval(f), restTimes*f.scan)
	}
	return d.interval(f)
}

// connect returns the drive, resuming the saved session if needed. It never
// uses a password.
func (d *Daemon) connect(ctx context.Context) (remoteDrive, error) {
	d.signMu.Lock()
	defer d.signMu.Unlock()
	d.mu.Lock()
	drive, auth, id := d.drive, d.auth, d.cfg.AppleID
	d.mu.Unlock()
	if drive != nil {
		return drive, nil
	}
	if auth == nil {
		a, err := d.open(id)
		if err != nil {
			return nil, err
		}
		auth = a
	}
	ok, err := auth.Resume(ctx)
	if err == nil && ok {
		drive, err = auth.Drive(ctx)
	}
	if err != nil {
		return nil, err
	}
	d.update(func() { d.auth, d.drive, d.signed, d.checked, d.ended = auth, drive, ok, true, !ok })
	if !ok {
		return nil, engine.ErrAuth
	}
	return drive, nil
}

func (f *folder) close() {
	if f.watch != nil {
		f.watch.close()
	}
	if f.fs != nil {
		f.fs.Close()
	}
	f.watch, f.fs, f.eng = nil, nil, nil
}

// prepare opens the local folder and its watcher.
func (d *Daemon) prepare(f *folder, drive remoteDrive) error {
	if f.eng != nil {
		return nil
	}
	l, err := localfs.Open(f.cfg.Local)
	if err != nil {
		return fmt.Errorf("the folder %s is not available: %w", f.cfg.Local, err)
	}
	l.CleanUp()
	w, err := watch(f.cfg.Local, func(after time.Duration) {
		d.mu.Lock()
		if at := time.Now().Add(after); after == quiet || f.dirty.IsZero() {
			f.dirty = at // a user's change restarts the wait, an echo does not
		}
		d.mu.Unlock()
		d.poke()
	})
	if err != nil { // still synced by the regular check
		d.log.Printf("%s: changes are not watched: %v", f.cfg.Path, err)
		w = nil
	}
	d.mu.Lock()
	rules := engine.Rules{AskAbove: d.cfg.AskDeletions, OnlyWholeFolder: f.cfg.IsArdia(), LargeAbove: d.cfg.AskLargeBytes}
	d.mu.Unlock()
	opt := engine.Options{Rules: rules}
	if w != nil {
		opt.Wrote = w.wrote
	}
	f.fs, f.watch = l, w
	f.eng = engine.New(l, remote.New(drive, f.cfg.RemoteID, f.cfg.ParentID), d.db.Pair(f.cfg.ID), opt)
	return nil
}

func (d *Daemon) cycle(ctx context.Context, f *folder, full bool) {
	d.mu.Lock()
	first := full && f.st.Checked == 0
	d.mu.Unlock()
	res, err := d.sync(ctx, f, full)
	d.finish(ctx, f, full, res, err)
	if res != nil && (len(res.Done) > 0 || first) {
		debug.FreeOSMemory() // hand a busy cycle's memory back
	}
}

func (d *Daemon) sync(ctx context.Context, f *folder, full bool) (*engine.Result, error) {
	renewed := false
	for try := 0; ; try++ {
		drive, err := d.connect(ctx)
		if err != nil {
			return nil, err
		}
		d.mu.Lock()
		stale := f.stale
		f.stale = false
		d.mu.Unlock()
		if stale {
			f.close()
		}
		if err := d.prepare(f, drive); err != nil {
			return nil, err
		}
		d.mu.Lock()
		todo := f.todo
		f.todo = nil
		d.mu.Unlock()
		for _, answer := range todo {
			if err := answer(f.eng); err != nil {
				return nil, err
			}
		}
		c := engine.Cycle{Progress: func(done, total int, _ string) {
			d.update(func() { f.st.Mode, f.st.Done, f.st.Total = Syncing, done, total })
		}}
		if !full {
			d.mu.Lock()
			c.ReuseWithin = d.rest(f)
			d.mu.Unlock()
		}
		res := f.eng.Run(ctx, c)
		if errors.Is(res.Err, engine.ErrAuth) && d.renew(f, drive, &renewed) && try < 5 {
			continue
		}
		return res, res.Err
	}
}

// renew prepares another try after the session was refused: the trust token
// usually renews it silently. It reports false when the session that this cycle
// renewed was refused as well. A session that another folder's cycle renewed
// meanwhile does not count.
func (d *Daemon) renew(f *folder, used remoteDrive, renewed *bool) bool {
	d.mu.Lock()
	defer d.mu.Unlock()
	f.stale = true
	if d.drive != used {
		return true
	}
	if *renewed {
		return false
	}
	*renewed = true
	d.drive = nil
	for _, o := range d.folders {
		o.stale = true
	}
	return true
}

func transient(err error) bool {
	var api *apple.APIError
	if errors.As(err, &api) {
		return api.Temporary()
	}
	var ne net.Error
	var op *net.OpError
	var dns *net.DNSError
	return errors.As(err, &ne) || errors.As(err, &op) || errors.As(err, &dns)
}

func (d *Daemon) finish(ctx context.Context, f *folder, full bool, res *engine.Result, err error) {
	now := time.Now()
	stopped := ctx.Err() != nil
	if err != nil && !stopped {
		d.log.Printf("%s: %v", f.cfg.Path, err)
	}
	var events []state.Event
	if res != nil {
		for _, x := range res.Done {
			detail := x.Aside
			if x.From != "" {
				detail = x.From
			}
			events = append(events, state.Event{At: now.UnixMilli(), Pair: f.cfg.ID, Kind: string(x.Kind), Key: x.Key, Detail: detail})
		}
		for _, p := range res.Failed {
			d.log.Printf("%s: %s: %v", f.cfg.Path, p.Key, p.Err)
		}
	}
	if lerr := d.db.Log(events...); lerr != nil {
		d.log.Printf("activity: %v", lerr)
	}
	d.mu.Lock()
	auth := d.auth
	d.mu.Unlock()
	if auth != nil {
		if serr := auth.Flush(); serr != nil {
			d.log.Print(serr)
		}
	}
	d.update(func() {
		f.busy, f.cancel = false, nil
		if res != nil && res.Listed > 0 {
			f.scan = res.Listed
		}
		st := &f.st
		passing := false
		st.Done, st.Total, st.Error, st.Failed = 0, 0, "", nil
		if res != nil && err == nil {
			st.Deletions, st.Large, st.Unsupported, st.Refused = res.Parked, res.Large, res.Unsupported, res.Refused
			for _, p := range res.Failed {
				if transient(p.Err) {
					passing = true
				}
				st.Failed = append(st.Failed, Failure{p.Key, p.Err.Error()})
			}
			if passing {
				f.shaky++
			} else {
				f.shaky = 0
			}
		}
		if full || err != nil {
			f.due = now.Add(d.rest(f))
		}
		switch {
		case stopped:
			st.Mode = Idle
			f.due = now
			return
		case errors.Is(err, engine.ErrAuth):
			st.Mode = Idle
			d.signed, d.checked, d.ended, d.drive = false, true, true, nil
			f.due = now
			return
		case err != nil && transient(err):
			st.Mode = Offline
			f.faults++
		case err != nil:
			st.Mode, st.Error = Problem, err.Error()
			f.faults++
			f.close() // reopen everything next time
		default:
			f.faults = 0
			if full {
				st.Checked = now.UnixMilli()
			}
			st.Mode = Idle
			if len(st.Failed) > 0 {
				st.Mode = Problem
			}
			if len(st.Deletions) > 0 || len(st.Large) > 0 {
				st.Mode = Question
			}
			if passing && f.shaky <= shakyMax {
				// Apple often stores a file and still answers with an error. Look
				// again soon, and only call it a failure if it goes on.
				st.Failed = slices.DeleteFunc(st.Failed, func(x Failure) bool {
					return slices.ContainsFunc(res.Failed, func(p engine.Problem) bool { return p.Key == x.Path && transient(p.Err) })
				})
				f.due = now.Add(time.Duration(f.shaky) * shakyWait)
				if st.Mode == Idle || st.Mode == Problem && len(st.Failed) == 0 {
					st.Mode = Syncing
				}
			}
			if len(res.Retry) > 0 && f.dirty.IsZero() {
				f.dirty = now.Add(quiet) // decide again soon
			}
		}
		if f.faults > 1 { // back off, with some spread
			wait := min(d.interval(f)<<min(f.faults-1, 6), maxWait)
			f.due = now.Add(wait*3/4 + rand.N(wait/4+1))
		}
	})
}
