// Package tray shows the status icon and its menu.
package tray

import (
	"fmt"
	"os/exec"
	"sync"
	"time"

	"fyne.io/systray"
	"github.com/godbus/dbus/v5"

	"github.com/biomassa/licloud/internal/daemon"
)

// Actions are what the menu can do.
type Actions struct {
	SyncNow func()
	Pause   func(bool)
	Window  func(page string)
	Quit    func()
}

// Tray is the icon. Create it with New and run it with Run.
type Tray struct {
	act Actions

	mu     sync.Mutex
	ready  bool
	dark   bool
	status daemon.Status
	shown  struct {
		mode daemon.Mode
		dark bool
		line string
		ok   bool
	}
	line, pause *systray.MenuItem
	asked       map[string]bool // questions already announced
	out         bool            // the sign-in notice was shown
	bus         *dbus.Conn
}

// New returns a tray that is not visible yet.
func New(a Actions) *Tray { return &Tray{act: a, dark: true, asked: map[string]bool{}} }

// Line is the first menu entry: the status in words.
func Line(s daemon.Status, now time.Time) string {
	switch s.Mode {
	case daemon.SignedOut:
		return "Signed out"
	case daemon.Paused:
		return "Paused"
	case daemon.Question:
		return "Needs your answer"
	case daemon.Offline:
		return "Offline"
	case daemon.Problem:
		return "Some files did not sync"
	case daemon.Syncing:
		done, total := 0, 0
		for _, f := range s.Folders {
			done, total = done+f.Done, total+f.Total
		}
		if total > 0 {
			return fmt.Sprintf("Syncing %d of %d", min(done+1, total), total)
		}
		return "Syncing"
	}
	if s.Checked == 0 {
		return "Up to date"
	}
	switch m := int(now.Sub(time.UnixMilli(s.Checked)).Minutes()); {
	case m < 1:
		return "Up to date, checked just now"
	default:
		return fmt.Sprintf("Up to date, checked %d min ago", m)
	}
}

// Run shows the icon and blocks until stop.
func (t *Tray) Run() {
	systray.Run(t.build, nil)
}

// Stop removes the icon and ends Run.
func (t *Tray) Stop() { systray.Quit() }

func click(m *systray.MenuItem, fn func()) {
	go func() {
		for range m.ClickedCh {
			fn()
		}
	}()
}

func (t *Tray) build() {
	t.bus, _ = dbus.SessionBus()
	t.watchTheme()
	systray.SetTitle("licloud")
	systray.SetOnTapped(func() { t.act.Window("") })
	t.line = systray.AddMenuItem("", "")
	t.line.Disable()
	systray.AddSeparator()
	click(systray.AddMenuItem("Sync now", ""), t.act.SyncNow)
	t.pause = systray.AddMenuItem("Pause", "")
	click(t.pause, func() {
		t.mu.Lock()
		p := t.status.Paused
		t.mu.Unlock()
		t.act.Pause(!p)
	})
	click(systray.AddMenuItem("Open iCloud folder", ""), func() {
		t.mu.Lock()
		base := t.status.Base
		t.mu.Unlock()
		if c := exec.Command("xdg-open", base); c.Start() == nil {
			go c.Wait()
		}
	})
	click(systray.AddMenuItem("Settings", ""), func() { t.act.Window("settings") })
	systray.AddSeparator()
	click(systray.AddMenuItem("Quit", ""), t.act.Quit)
	t.mu.Lock()
	t.ready = true
	t.draw()
	t.mu.Unlock()
	go func() { // "checked 1 min ago" must be true when the menu is read
		for range systray.TrayOpenedCh {
			t.mu.Lock()
			t.draw()
			t.mu.Unlock()
		}
	}()
}

// Update shows a new status. It redraws only what changed.
func (t *Tray) Update(s daemon.Status) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.status = s
	t.draw()
	t.announce(s)
}

func (t *Tray) draw() {
	if !t.ready {
		return
	}
	s := t.status
	sh := &t.shown
	line := Line(s, time.Now())
	if !sh.ok || sh.mode != s.Mode || sh.dark != t.dark {
		systray.SetIcon(Icon(s.Mode, t.dark))
		if s.Paused {
			t.pause.SetTitle("Resume")
		} else {
			t.pause.SetTitle("Pause")
		}
	}
	if !sh.ok || sh.line != line {
		t.line.SetTitle(line)
		systray.SetTooltip("licloud: " + line)
	}
	sh.mode, sh.dark, sh.line, sh.ok = s.Mode, t.dark, line, true
}

// watchTheme follows the desktop's light or dark setting.
func (t *Tray) watchTheme() {
	if t.bus == nil {
		return
	}
	const iface, space, key = "org.freedesktop.portal.Settings", "org.freedesktop.appearance", "color-scheme"
	var v dbus.Variant
	if t.bus.Object("org.freedesktop.portal.Desktop", "/org/freedesktop/portal/desktop").Call(iface+".ReadOne", 0, space, key).Store(&v) == nil {
		n, _ := v.Value().(uint32)
		t.dark = n != 2 // 2 prefers light
	}
	if t.bus.AddMatchSignal(dbus.WithMatchInterface(iface), dbus.WithMatchMember("SettingChanged")) != nil {
		return
	}
	ch := make(chan *dbus.Signal, 8)
	t.bus.Signal(ch)
	go func() {
		for sig := range ch {
			if sig.Name == iface+".SettingChanged" && len(sig.Body) == 3 && sig.Body[0] == space && sig.Body[1] == key {
				if v, ok := sig.Body[2].(dbus.Variant); ok {
					n, _ := v.Value().(uint32)
					t.mu.Lock()
					t.dark = n != 2
					t.draw()
					t.mu.Unlock()
				}
			}
		}
	}()
}

// announce sends one notification for each thing that needs the user.
func (t *Tray) announce(s daemon.Status) {
	if s.Mode == daemon.SignedOut && s.AppleID != "" {
		if !t.out {
			t.out = true
			t.send("Sign in to iCloud again", "Apple ended the session. Syncing waits until you sign in.")
		}
	} else {
		t.out = false
	}
	open := map[string]bool{}
	for _, f := range s.Folders {
		if n := len(f.Deletions); n > 0 {
			k := "del/" + f.ID
			if open[k] = true; !t.asked[k] {
				where := "on iCloud"
				if f.Deletions[0].From == "here" {
					where = "on this computer"
				}
				t.send(fmt.Sprintf("%d files were deleted %s", n, where), f.Path+". Nothing else is deleted until you answer.")
			}
		}
		for _, l := range f.Large {
			k := "large/" + f.ID + "/" + l.Key
			if open[k] = true; !t.asked[k] {
				t.send(fmt.Sprintf("Sync a %d MB file?", l.Size>>20), f.Path+"/"+l.Key)
			}
		}
	}
	t.asked = open
}

func (t *Tray) send(title, body string) {
	if t.bus == nil {
		return
	}
	t.bus.Object("org.freedesktop.Notifications", "/org/freedesktop/Notifications").Go("org.freedesktop.Notifications.Notify", 0, nil,
		"licloud", uint32(0), "folder-cloud", title, body, []string{}, map[string]dbus.Variant{}, int32(-1))
}
