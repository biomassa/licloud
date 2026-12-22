// Package ipc connects the window to the background program over a socket that
// only this user can open.
package ipc

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"time"

	"github.com/biomassa/licloud/internal/apple"
	"github.com/biomassa/licloud/internal/config"
	"github.com/biomassa/licloud/internal/daemon"
	"github.com/biomassa/licloud/internal/state"
)

// Listen opens the control socket. It fails if another licloud is running.
func Listen(path string) (net.Listener, error) {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return nil, err
	}
	if c, err := net.DialTimeout("unix", path, time.Second); err == nil {
		c.Close()
		return nil, ErrRunning
	}
	os.Remove(path)
	l, err := net.Listen("unix", path)
	if err != nil {
		return nil, err
	}
	if err := os.Chmod(path, 0o600); err != nil {
		l.Close()
		return nil, err
	}
	return l, nil
}

// Args carries the parameters of every call; each uses the few it needs.
type Args struct {
	Rev      int           `json:"rev,omitempty"`
	AppleID  string        `json:"apple_id,omitempty"`
	Password string        `json:"password,omitempty"`
	Code     string        `json:"code,omitempty"`
	SMS      bool          `json:"sms,omitempty"`
	ID       string        `json:"id,omitempty"`
	Key      string        `json:"key,omitempty"`
	Yes      bool          `json:"yes,omitempty"`
	Path     string        `json:"path,omitempty"`
	Folder   config.Folder `json:"folder"`
	Limits   daemon.Limits `json:"limits"`
}

// Code is the answer to a request for a verification code.
type Code struct {
	Needed bool   `json:"needed"`
	OK     bool   `json:"ok"`
	How    string `json:"how"`
	Hint   string `json:"hint"`
}

// Serve answers calls until the listener closes.
func Serve(l net.Listener, d *daemon.Daemon, window func(page string), page func() string) error {
	mux := http.NewServeMux()
	on := func(name string, fn func(ctx context.Context, a Args) (any, error)) {
		mux.HandleFunc("POST /"+name, func(w http.ResponseWriter, r *http.Request) {
			var a Args
			if err := json.NewDecoder(io.LimitReader(r.Body, 1<<20)).Decode(&a); err != nil {
				http.Error(w, "bad request", 400)
				return
			}
			out, err := fn(r.Context(), a)
			if err != nil {
				http.Error(w, err.Error(), 422)
				return
			}
			json.NewEncoder(w).Encode(out)
		})
	}
	on("status", func(ctx context.Context, a Args) (any, error) { return d.Wait(ctx, a.Rev), nil })
	on("sync", func(context.Context, Args) (any, error) { d.SyncNow(); return nil, nil })
	on("pause", func(_ context.Context, a Args) (any, error) { return nil, d.SetPaused(a.Yes) })
	on("signin", func(ctx context.Context, a Args) (any, error) {
		need, err := d.SignIn(ctx, a.AppleID, a.Password)
		if errors.Is(err, apple.ErrLogin) {
			fmt.Fprintln(os.Stderr, "licloud:", err)
			err = errors.New("Apple rejected the Apple ID or password. Check them at icloud.com first: several wrong attempts lock the account.")
		}
		return Code{Needed: need, OK: !need}, err
	})
	on("code", func(ctx context.Context, a Args) (any, error) {
		how, hint, err := d.RequestCode(ctx, a.SMS)
		return Code{How: string(how), Hint: hint}, err
	})
	on("submit", func(ctx context.Context, a Args) (any, error) {
		ok, err := d.SubmitCode(ctx, a.Code)
		return Code{OK: ok}, err
	})
	on("signout", func(context.Context, Args) (any, error) { return nil, d.SignOut() })
	on("browse", func(ctx context.Context, a Args) (any, error) { return d.Browse(ctx, a.ID) })
	on("add", func(_ context.Context, a Args) (any, error) { return nil, d.AddFolder(a.Folder) })
	on("remove", func(_ context.Context, a Args) (any, error) { return nil, d.RemoveFolder(a.ID) })
	on("move", func(ctx context.Context, a Args) (any, error) { return nil, d.MoveFolder(ctx, a.ID, a.Path) })
	on("base", func(ctx context.Context, a Args) (any, error) { return nil, d.SetBase(ctx, a.Path, a.Yes) })
	on("deletions", func(_ context.Context, a Args) (any, error) { return nil, d.AnswerDeletions(a.ID, a.Yes) })
	on("large", func(_ context.Context, a Args) (any, error) { return nil, d.AnswerLarge(a.ID, a.Key, a.Yes) })
	on("recent", func(context.Context, Args) (any, error) { return d.Recent(state.KeepEvents) })
	on("limits", func(_ context.Context, a Args) (any, error) { return nil, d.SetLimits(a.Limits) })
	on("autostart", func(_ context.Context, a Args) (any, error) { return daemon.Autostart(), nil })
	on("set-autostart", func(_ context.Context, a Args) (any, error) { return nil, daemon.SetAutostart(a.Yes) })
	on("page", func(context.Context, Args) (any, error) { return page(), nil })
	on("window", func(_ context.Context, a Args) (any, error) { window(a.Path); return nil, nil })
	err := (&http.Server{Handler: mux, ReadHeaderTimeout: 5 * time.Second}).Serve(l)
	if errors.Is(err, net.ErrClosed) {
		return nil
	}
	return err
}

// Client calls the background program.
type Client struct{ http http.Client }

// Dial returns a client for the socket. It connects on the first call.
func Dial(path string) *Client {
	return &Client{http.Client{Transport: &http.Transport{DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
		return new(net.Dialer).DialContext(ctx, "unix", path)
	}}}}
}

// ErrRunning: another licloud holds the socket.
var ErrRunning = errors.New("licloud is already running")

// ErrNotRunning: nothing answers on the socket.
var ErrNotRunning = errors.New("licloud is not running")

// Call sends one request. out may be nil.
func (c *Client) Call(ctx context.Context, name string, a Args, out any) error {
	b, err := json.Marshal(a)
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, "POST", "http://licloud/"+name, bytes.NewReader(b))
	if err != nil {
		return err
	}
	res, err := c.http.Do(req)
	if err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return ErrNotRunning
	}
	defer res.Body.Close()
	body, err := io.ReadAll(res.Body)
	if err != nil {
		return err
	}
	if res.StatusCode != 200 {
		return fmt.Errorf("%s", bytes.TrimSpace(body))
	}
	if out == nil {
		return nil
	}
	return json.Unmarshal(body, out)
}
