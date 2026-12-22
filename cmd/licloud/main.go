// Command licloud keeps chosen iCloud Drive folders in sync with this computer
// and shows its status in the tray.
package main

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"runtime/debug"
	"sync"
	"syscall"

	"github.com/biomassa/licloud/internal/apple"
	"github.com/biomassa/licloud/internal/config"
	"github.com/biomassa/licloud/internal/daemon"
	"github.com/biomassa/licloud/internal/ipc"
	"github.com/biomassa/licloud/internal/secret"
	"github.com/biomassa/licloud/internal/state"
	"github.com/biomassa/licloud/internal/tray"
)

// openAuth is replaced in builds with the "fake" tag.
var openAuth = func(id string) (*apple.Auth, error) { return apple.Open(id, secret.Store{AppleID: id}) }

func main() {
	if err := run(); err != nil {
		fmt.Fprintln(os.Stderr, "licloud:", err)
		os.Exit(1)
	}
}

// window starts the settings window, a separate program so that its memory is
// only used while it is open.
type window struct {
	mu  sync.Mutex
	cmd *exec.Cmd
}

func (w *window) open(page string) {
	w.mu.Lock()
	defer w.mu.Unlock()
	self, err := os.Executable()
	if err != nil {
		return
	}
	// A second start hands over to the window that is already open.
	c := exec.Command(filepath.Join(filepath.Dir(self), "licloud-window"), page)
	c.Stderr = os.Stderr
	if err := c.Start(); err != nil {
		fmt.Fprintln(os.Stderr, "licloud: could not open the window:", err)
		return
	}
	go c.Wait()
}

func run() error {
	debug.SetGCPercent(50) // a little more CPU during a sync for a smaller heap

	l, err := ipc.Listen(config.Socket())
	if err != nil {
		return err
	}
	defer l.Close()
	db, err := state.Open(config.StatePath())
	if err != nil {
		return err
	}
	defer db.Close()

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	w := &window{}
	var d *daemon.Daemon
	t := tray.New(tray.Actions{
		SyncNow: func() { d.SyncNow() },
		Pause:   func(p bool) { d.SetPaused(p) },
		Window:  w.open,
		Quit:    stop,
	})
	if d, err = daemon.New(config.Path(), db, openAuth, t.Update); err != nil {
		return err
	}
	go ipc.Serve(l, d, w.open)
	done := make(chan struct{})
	go func() {
		t.Update(d.Status())
		if d.Status().AppleID == "" {
			w.open("") // first start: the guided steps
		}
		d.Run(ctx)
		close(done)
		t.Stop()
	}()
	t.Run()
	stop()
	<-done
	return nil
}
