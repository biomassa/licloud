package daemon

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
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
func (d *Daemon) SetPaused(p bool) {
	d.update(func() {
		d.paused = p
		if p && d.cancel != nil {
			d.cancel()
		}
	})
	if !p {
		d.SyncNow()
	}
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
		d.auth, d.drive, d.signed, d.checked = a, drive, true, true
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
		d.auth, d.drive, d.signed, d.checked = nil, nil, false, true
		for _, f := range d.folders {
			f.st.Mode, f.st.Error, f.stale = Idle, "", true
		}
	})
	return err
}

func (d *Daemon) stop() {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.cancel != nil {
		d.cancel()
	}
}

// Entry is one folder in the picker.
type Entry struct {
	ID     string `json:"id"`
	Parent string `json:"parent"`
	Name   string `json:"name"`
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
			out = append(out, Entry{k.ID, at.ID, k.Name, k.Type == "app_library"})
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
	d.stop()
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
			}
			return f.cfg.ID == id
		})
	})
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

// Recent returns the latest activity.
func (d *Daemon) Recent(n int) ([]state.Event, error) { return d.db.Recent(n) }
