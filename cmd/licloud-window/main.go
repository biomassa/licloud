// Command licloud-window is the window of licloud. It is a separate program, so
// its memory is used only while it is open. It holds no state: everything it
// shows comes from the background program.
package main

import (
	"context"
	"errors"
	"os"
	"sync"
	"time"

	"codeberg.org/puregotk/puregotk/v4/adw"
	"codeberg.org/puregotk/puregotk/v4/gio"
	"codeberg.org/puregotk/puregotk/v4/glib"
	"codeberg.org/puregotk/puregotk/v4/gtk"

	"github.com/biomassa/licloud/internal/config"
	"github.com/biomassa/licloud/internal/daemon"
	"github.com/biomassa/licloud/internal/ipc"
)

const appID = "io.github.biomassa.licloud"

// GTK may only be used from its own thread. post runs fn there.
var (
	postMu sync.Mutex
	posted []func()
	drain  glib.SourceFunc = func(uintptr) bool {
		postMu.Lock()
		todo := posted
		posted = nil
		postMu.Unlock()
		for _, fn := range todo {
			fn()
		}
		return false
	}
)

func post(fn func()) {
	postMu.Lock()
	posted = append(posted, fn)
	first := len(posted) == 1
	postMu.Unlock()
	if first {
		glib.IdleAdd(&drain, 0)
	}
}

type ui struct {
	app    *adw.Application
	client *ipc.Client
	win    *adw.ApplicationWindow
	toasts *adw.ToastOverlay
	root   *gtk.Stack
	main   *mainView
	st     daemon.Status
	setup  bool // the guided steps are showing
}

// call runs a request in the background and then done on the GTK thread.
func (u *ui) call(name string, a ipc.Args, out any, done func(error)) {
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
		defer cancel()
		err := u.client.Call(ctx, name, a, out)
		post(func() {
			if done != nil {
				done(err)
			} else if err != nil {
				u.toast(err.Error())
			}
		})
	}()
}

func (u *ui) toast(s string) {
	t := adw.NewToast("")
	t.SetUseMarkup(false)
	t.SetTitle(s)
	u.toasts.AddToast(t)
}

func main() {
	u := &ui{client: ipc.Dial(config.Socket())}
	// GTK's partial redraws leave rows of stale pixels where text used to be.
	// This window is small and mostly still, so it can redraw as a whole.
	if os.Getenv("GSK_DEBUG") == "" {
		glib.Setenv("GSK_DEBUG", "full-redraw", true)
	}
	u.app = adw.NewApplication(appID, gio.GApplicationFlagsNoneValue)
	activate := func(gio.Application) {
		if u.win == nil {
			u.build()
		} else {
			u.showPage()
		}
		u.win.Present()
		post(func() { glib.Unsetenv("GSK_DEBUG") }) // read by now; not for programs opened from here
	}
	u.app.ConnectActivate(&activate)
	os.Exit(int(u.app.Run(1, os.Args[:1])))
}

func (u *ui) build() {
	colours()
	u.win = adw.NewApplicationWindow(&u.app.Application)
	u.win.SetTitle("licloud")
	u.win.SetDefaultSize(720, 560)
	u.toasts = adw.NewToastOverlay()
	u.root = gtk.NewStack()
	u.root.SetTransitionType(gtk.StackTransitionTypeCrossfadeValue)
	u.toasts.SetChild(&u.root.Widget)
	u.win.SetContent(&u.toasts.Widget)

	// The first status decides between the guided steps and the normal window.
	first := true
	go func() {
		rev := -1
		for {
			var s daemon.Status
			err := u.client.Call(context.Background(), "status", ipc.Args{Rev: rev}, &s)
			if errors.Is(err, ipc.ErrNotRunning) {
				post(u.app.Quit) // licloud was quit from the tray
				return
			}
			if err != nil {
				time.Sleep(time.Second)
				continue
			}
			rev = s.Rev
			post(func() {
				u.st = s
				if first {
					first = false
					u.start()
				} else if u.main != nil {
					u.main.apply()
				}
			})
			time.Sleep(100 * time.Millisecond) // a sync reports often
		}
	}()
}

func (u *ui) start() {
	if u.st.AppleID == "" {
		u.setup = true
		u.root.AddNamed(u.setupView(), "setup")
		u.root.SetVisibleChildName("setup")
		return
	}
	u.showMain()
}

func (u *ui) showMain() {
	if u.main == nil {
		u.main = newMain(u)
		u.root.AddNamed(u.main.widget, "main")
	}
	u.setup = false
	u.root.SetVisibleChildName("main")
	u.main.apply()
	u.showPage()
}

// showPage opens the page the tray asked for, if any.
func (u *ui) showPage() {
	if u.main == nil {
		return
	}
	var page string
	u.call("page", ipc.Args{}, &page, func(err error) {
		if err == nil && page != "" {
			u.main.show(page)
		}
	})
}
