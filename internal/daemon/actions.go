package daemon

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"time"

	"github.com/biomassa/licloud/internal/apple"
	"github.com/biomassa/licloud/internal/config"
	"github.com/biomassa/licloud/internal/engine"
	"github.com/biomassa/licloud/internal/state"
)

// SyncNow checks every folder at once.
func (d *Daemon) SyncNow() {
	d.mu.Lock()
	for _, f := range d.folders {
		f.due, f.faults = time.Time{}, 0
	}
	d.mu.Unlock()
	d.poke()
}

// SetPaused stops or resumes syncing. A transfer in progress is dropped; it
// starts again on resume.
func (d *Daemon) SetPaused(p bool) error {
	var err error
	d.update(func() {
		d.cfg.Paused = p // kept across restarts
		err = d.cfg.Save(d.path)
		if p {
			d.stopLocked()
		}
	})
	if !p {
		d.SyncNow()
	}
	return err
}

// SignIn sends the password once. It is not kept. True means a code is needed.
func (d *Daemon) SignIn(ctx context.Context, appleID, password string) (bool, error) {
	appleID = strings.TrimSpace(appleID)
	if appleID == "" || password == "" {
		return false, errors.New("enter your Apple ID and password")
	}
	d.signMu.Lock()
	defer d.signMu.Unlock()
	d.mu.Lock()
	auth, same, hasFolders := d.auth, d.cfg.AppleID == appleID, len(d.folders) > 0
	d.mu.Unlock()
	if !same && hasFolders {
		return false, errors.New("remove the synced folders before you use another Apple ID")
	}
	if auth == nil || !same {
		a, err := d.open(appleID)
		if err != nil {
			return false, err
		}
		auth = a
	}
	d.mu.Lock()
	d.auth = auth
	d.cfg.AppleID = appleID
	err := d.cfg.Save(d.path)
	d.mu.Unlock()
	if err != nil {
		return false, err
	}
	err = auth.SignIn(ctx, password)
	if errors.Is(err, apple.ErrTwoFactor) {
		return true, nil
	}
	if err != nil {
		return false, err
	}
	return false, d.signedIn(ctx, auth)
}

func (d *Daemon) current() (*apple.Auth, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.auth == nil {
		return nil, errors.New("sign in first")
	}
	return d.auth, nil
}

// RequestCode asks Apple for a code, on a trusted device or by SMS.
func (d *Daemon) RequestCode(ctx context.Context, sms bool) (apple.Delivery, string, error) {
	d.signMu.Lock()
	defer d.signMu.Unlock()
	a, err := d.current()
	if err != nil {
		return "", "", err
	}
	return a.RequestCode(ctx, sms)
}

// SubmitCode checks the code. False means it was wrong.
func (d *Daemon) SubmitCode(ctx context.Context, code string) (bool, error) {
	d.signMu.Lock()
	defer d.signMu.Unlock()
	a, err := d.current()
	if err != nil {
		return false, err
	}
	ok, err := a.SubmitCode(ctx, code)
	if err != nil || !ok {
		return false, err
	}
	return true, d.signedIn(ctx, a)
}

func (d *Daemon) signedIn(ctx context.Context, a *apple.Auth) error {
	drive, err := a.Drive(ctx)
	if err != nil {
		return err
	}
	if err := a.Flush(); err != nil {
		return err
	}
	d.update(func() {
		d.auth, d.drive, d.signed, d.checked, d.ended = a, drive, true, true, false
		for _, f := range d.folders { // engines hold the previous session
			f.due, f.faults, f.stale = time.Time{}, 0, true
		}
	})
	d.poke()
	return nil
}

// SignOut forgets the session. Folders and files stay.
func (d *Daemon) SignOut() error {
	d.stop()
	d.signMu.Lock()
	defer d.signMu.Unlock()
	d.mu.Lock()
	a := d.auth
	d.mu.Unlock()
	var err error
	if a != nil {
		err = a.SignOut()
	}
	d.update(func() {
		d.auth, d.drive, d.signed, d.checked, d.ended = nil, nil, false, true, false
		for _, f := range d.folders {
			f.st.Mode, f.st.Error, f.stale = Idle, "", true
		}
	})
	return err
}

// stop ends the running cycles.
func (d *Daemon) stop() {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.stopLocked()
}

func (d *Daemon) stopLocked() {
	for _, f := range d.folders {
		if f.busy {
			f.cancel()
		}
	}
}

// Entry is one folder in the picker.
type Entry struct {
	ID     string `json:"id"`
	Parent string `json:"parent"`
	Name   string `json:"name"`
	Size   int64  `json:"size"`
	App    bool   `json:"app"` // an app's own folder; not offered in this version
}

// Browse lists the folders inside one iCloud folder; "" is the top.
func (d *Daemon) Browse(ctx context.Context, id string) ([]Entry, error) {
	drive, err := d.connect(ctx)
	if err != nil {
		return nil, err
	}
	at := apple.Item{ID: id, Name: "folder"}
	if id == "" {
		if at, err = drive.Root(ctx); err != nil {
			return nil, err
		}
	}
	kids, err := drive.List(ctx, at)
	if err != nil {
		return nil, err
	}
	out := []Entry{}
	for _, k := range kids[0] {
		if k.IsFolder() && !engine.Ignores(k.Name) {
			out = append(out, Entry{k.ID, at.ID, k.Name, k.Total, k.Type == "app_library"})
		}
	}
	slices.SortFunc(out, func(a, b Entry) int { return strings.Compare(strings.ToLower(a.Name), strings.ToLower(b.Name)) })
	return out, nil
}

// AddFolder starts syncing an iCloud folder with a local one.
func (d *Daemon) AddFolder(f config.Folder) error {
	if f.RemoteID == "" || f.ParentID == "" || f.Path == "" {
		return errors.New("choose an iCloud folder")
	}
	if !filepath.IsAbs(f.Local) {
		return errors.New("choose a folder on this computer")
	}
	f.Local = tidy(f.Local)
	home, _ := os.UserHomeDir()
	if f.Local == "/" || f.Local == home {
		return fmt.Errorf("%s cannot be synced as a whole; choose a folder inside it", f.Local)
	}
	f.ID = fmt.Sprintf("%s-%d", strings.ToLower(filepath.Base(f.Local)), time.Now().UnixNano())
	d.mu.Lock()
	for _, o := range d.folders {
		if f.Overlaps(o.cfg) {
			d.mu.Unlock()
			return fmt.Errorf("this overlaps with %s, which already syncs with %s", o.cfg.Path, o.cfg.Local)
		}
	}
	d.mu.Unlock()
	if err := os.MkdirAll(f.Local, 0o755); err != nil {
		return err
	}
	var err error
	d.update(func() {
		next := d.cfg.Clone()
		next.Folders = append(next.Folders, f)
		if err = next.Save(d.path); err == nil {
			d.cfg = next
			d.folders = append(d.folders, newFolder(f))
		}
	})
	d.poke()
	return err
}

// RemoveFolder stops syncing a folder. The files stay on both sides.
func (d *Daemon) RemoveFolder(id string) error {
	var err error
	d.update(func() {
		next := d.cfg.Clone()
		next.Folders = slices.DeleteFunc(next.Folders, func(f config.Folder) bool { return f.ID == id })
		if err = next.Save(d.path); err != nil {
			return
		}
		d.cfg = next
		d.folders = slices.DeleteFunc(d.folders, func(f *folder) bool {
			if f.cfg.ID == id {
				d.removed = append(d.removed, f)
				if f.busy {
					f.cancel()
				}
			}
			return f.cfg.ID == id
		})
	})
	d.poke()
	if err != nil {
		return err
	}
	return d.db.Drop(id)
}

// answer queues a decision; the loop applies it before the next cycle, so it
// never meets a running one.
func (d *Daemon) answer(id string, fn func(*folder) func(*engine.Engine) error) error {
	err := errors.New("this folder is no longer synced")
	d.update(func() {
		for _, f := range d.folders {
			if f.cfg.ID == id {
				f.todo = append(f.todo, fn(f))
				f.due, f.faults, err = time.Time{}, 0, nil
			}
		}
	})
	d.poke()
	return err
}

// AnswerDeletions carries out the held deletions of a folder, or copies the
// files back.
func (d *Daemon) AnswerDeletions(id string, remove bool) error {
	return d.answer(id, func(f *folder) func(*engine.Engine) error {
		var keys []string
		for _, x := range f.st.Deletions {
			keys = append(keys, x.Key)
		}
		f.st.Deletions = nil
		return func(e *engine.Engine) error {
			if remove {
				e.Confirm(keys)
				return nil
			}
			return e.Restore(keys)
		}
	})
}

// AnswerLarge decides about one large file.
func (d *Daemon) AnswerLarge(id, key string, sync bool) error {
	return d.answer(id, func(f *folder) func(*engine.Engine) error {
		f.st.Large = slices.DeleteFunc(slices.Clone(f.st.Large), func(l engine.LargeFile) bool { return l.Key == key })
		a := engine.Deny
		if sync {
			a = engine.Allow
		}
		return func(e *engine.Engine) error { return e.AnswerLarge(key, a) }
	})
}

// alone runs fn in the loop, while no cycle runs.
func (d *Daemon) alone(ctx context.Context, fn func() error) error {
	j := &job{fn, make(chan error, 1)}
	d.mu.Lock()
	d.jobs = append(d.jobs, j) // no cycle starts from here on
	d.stopLocked()
	d.mu.Unlock()
	d.poke()
	select {
	case err := <-j.done:
		return err
	case <-ctx.Done():
	}
	d.mu.Lock()
	i := slices.Index(d.jobs, j)
	if i >= 0 {
		d.jobs = slices.Delete(d.jobs, i, i+1)
	}
	d.mu.Unlock()
	d.poke()
	if i >= 0 {
		return ctx.Err()
	}
	return <-j.done // already running
}

// MoveFolder moves a synced folder to another place on this computer and goes
// on syncing it there. Nothing is transferred again.
func (d *Daemon) MoveFolder(ctx context.Context, id, to string) error {
	if !filepath.IsAbs(to) {
		return errors.New("choose a folder on this computer")
	}
	to = tidy(to)
	return d.alone(ctx, func() error { return d.move(id, to) })
}

func (d *Daemon) move(id, to string) error {
	d.mu.Lock()
	i := slices.IndexFunc(d.folders, func(f *folder) bool { return f.cfg.ID == id })
	if i < 0 {
		d.mu.Unlock()
		return errors.New("this folder is no longer synced")
	}
	f := d.folders[i]
	next := f.cfg
	next.Local = to
	for j, o := range d.folders {
		if j != i && next.Overlaps(o.cfg) {
			d.mu.Unlock()
			return fmt.Errorf("this overlaps with %s, which already syncs with %s", o.cfg.Path, o.cfg.Local)
		}
	}
	d.mu.Unlock()
	from := f.cfg.Local
	if from == to {
		return nil
	}
	if strings.HasPrefix(to, from+"/") {
		return errors.New("a folder cannot be moved into itself")
	}
	if exists(to) {
		return fmt.Errorf("%s already exists; nothing was moved", to)
	}
	if err := os.MkdirAll(filepath.Dir(to), 0o755); err != nil {
		return err
	}
	f.close()
	if err := os.Rename(from, to); err != nil {
		if errors.Is(err, syscall.EXDEV) {
			return fmt.Errorf("%s is on another disk; move the folder there yourself, then add it again", to)
		}
		return err
	}
	var err error
	d.update(func() {
		cfg := d.cfg.Clone()
		cfg.Folders[slices.IndexFunc(cfg.Folders, func(c config.Folder) bool { return c.ID == id })].Local = to
		if err = cfg.Save(d.path); err == nil {
			d.cfg = cfg
			f.cfg, f.st.Folder, f.due = next, next, time.Time{}
		}
	})
	if err != nil { // keep the settings true
		os.Rename(to, from)
	}
	return err
}

// checkBase refuses a base that cannot work before anything is changed.
func (d *Daemon) checkBase(base string, move bool) error {
	d.mu.Lock()
	defer d.mu.Unlock()
	for _, f := range d.cfg.Folders {
		if base == f.Local || strings.HasPrefix(base, f.Local+"/") {
			return fmt.Errorf("%s is inside a synced folder; choose another place", base)
		}
		rel, err := filepath.Rel(d.cfg.Base, f.Local)
		if move && base != d.cfg.Base && err == nil && !strings.HasPrefix(rel, "..") {
			if to := filepath.Join(base, rel); exists(to) {
				return fmt.Errorf("%s already exists; nothing was moved", to)
			}
		}
	}
	return nil
}

func exists(p string) bool {
	_, err := os.Lstat(p)
	return err == nil
}

// SetBase changes where new folders go. With move, the folders in the old base
// move along.
func (d *Daemon) SetBase(ctx context.Context, base string, move bool) error {
	if !filepath.IsAbs(base) {
		return errors.New("choose a folder on this computer")
	}
	base = tidy(base)
	return d.alone(ctx, func() error {
		if err := d.checkBase(base, move); err != nil {
			return err
		}
		var err error
		var old string
		var inside []config.Folder
		d.update(func() {
			old = d.cfg.Base
			for _, f := range d.cfg.Folders {
				if rel, rerr := filepath.Rel(old, f.Local); rerr == nil && !strings.HasPrefix(rel, "..") {
					inside = append(inside, f)
				}
			}
			next := d.cfg.Clone()
			next.Base = base
			if err = next.Save(d.path); err == nil {
				d.cfg = next
			}
		})
		if err != nil || !move || old == base {
			return err
		}
		var errs []error
		for _, f := range inside {
			rel, _ := filepath.Rel(old, f.Local)
			errs = append(errs, d.move(f.ID, filepath.Join(base, rel)))
		}
		return errors.Join(errs...)
	})
}

// Recent returns the latest activity.
func (d *Daemon) Recent(n int) ([]state.Event, error) { return d.db.Recent(n) }

// SetLimits changes the check intervals and the limits above which licloud asks.
func (d *Daemon) SetLimits(l Limits) error {
	var err error
	d.update(func() {
		next := d.cfg.Clone()
		next.CheckSeconds, next.ArdiaSeconds, next.AskDeletions, next.AskLargeBytes = l.CheckSeconds, l.ArdiaSeconds, l.AskDeletions, l.AskLargeBytes
		next.Clamp()
		if err = next.Save(d.path); err != nil {
			return
		}
		d.cfg = next
		now := time.Now()
		for _, f := range d.folders {
			f.stale = true // engines are built with the limits
			if at := now.Add(d.rest(f)); f.faults == 0 && f.due.After(at) {
				f.due = at
			}
		}
	})
	d.poke()
	return err
}

const unit = "licloud.service"

// Autostart reports whether licloud starts at login.
func Autostart() bool {
	return exec.Command("systemctl", "--user", "--quiet", "is-enabled", unit).Run() == nil
}

// SetAutostart turns starting at login on or off, through a systemd user
// service. It does not start or stop anything now.
func SetAutostart(on bool) error {
	verb := "disable"
	if on {
		verb = "enable"
	}
	if out, err := exec.Command("systemctl", "--user", "--quiet", verb, unit).CombinedOutput(); err != nil {
		return fmt.Errorf("could not change the start at login: %s", strings.TrimSpace(string(out)))
	}
	return nil
}
