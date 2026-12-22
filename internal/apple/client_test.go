//go:build fake

package apple

import (
	"bytes"
	"context"
	"errors"
	"net/url"
	"strings"
	"testing"
)

var bg = context.Background()

func newFake(t *testing.T) *Fake {
	f := NewFake(t.Errorf)
	t.Cleanup(f.srv.Close)
	return f
}

func (f *Fake) open(s SessionStore) *Auth {
	a, err := f.Open("user@example.com", s)
	if err != nil {
		panic(err)
	}
	return a
}

func signedIn(t *testing.T) (*Fake, *Drive) {
	f := newFake(t)
	f.already = true
	a := f.open(&MemStore{})
	if err := a.SignIn(bg, "pw"); err != nil {
		t.Fatal(err)
	}
	d, err := a.Drive(bg)
	if err != nil {
		t.Fatal(err)
	}
	return f, d
}

func TestSMSSignInAndResume(t *testing.T) {
	f, st := newFake(t), &MemStore{}
	a := f.open(st)
	if err := a.SignIn(bg, "pw"); !errors.Is(err, ErrTwoFactor) {
		t.Fatal(err)
	}
	if f.count("/verify/") != 0 {
		t.Fatal("a code was requested without being asked for")
	}
	how, hint, err := a.RequestCode(bg, false)
	if err != nil || how != DeliverySMS || hint != "•••• 42" {
		t.Fatal(how, hint, err)
	}
	if ok, err := a.SubmitCode(bg, "111111"); ok || err != nil {
		t.Fatal("wrong code", ok, err)
	}
	if ok, err := a.SubmitCode(bg, "123 456"); !ok || err != nil {
		t.Fatal("right code", ok, err)
	}
	if !strings.Contains(string(st.b), "trust-1") || !strings.Contains(string(st.b), "session-2") {
		t.Fatal("the session was not saved")
	}
	if strings.Contains(string(st.b), `"pw"`) {
		t.Fatal("the password was saved")
	}

	before := f.count("signin")
	b := f.open(st)
	if ok, err := b.Resume(bg); !ok || err != nil {
		t.Fatal(ok, err)
	}
	f.valid = false // the session ended, but the trust token still works
	if ok, err := f.open(st).Resume(bg); !ok || err != nil {
		t.Fatal("renewal from the trust token", ok, err)
	}
	if f.count("signin") != before {
		t.Fatal("resume used the password path")
	}
	f.offline = true
	if ok, err := f.open(st).Resume(bg); ok || err == nil {
		t.Fatal("a server fault must not read as signed out")
	}
}

func TestTrustedDeviceSignIn(t *testing.T) {
	f := newFake(t)
	f.bridge = true
	a := f.open(&MemStore{})
	if err := a.SignIn(bg, "pw"); !errors.Is(err, ErrTwoFactor) {
		t.Fatal(err)
	}
	for _, c := range []struct {
		code string
		ok   bool
	}{{"000000", false}, {"123456", true}} {
		how, _, err := a.RequestCode(bg, false)
		if err != nil || how != DeliveryDevice {
			t.Fatal(how, err)
		}
		sock := f.sock
		ok, err := a.SubmitCode(bg, c.code)
		if ok != c.ok || err != nil {
			t.Fatal(c.code, ok, err)
		}
		if !sock.closed {
			t.Error("the push connection stayed open")
		}
	}
	if f.count("/verify/phone") != 0 {
		t.Error("an SMS was sent as well")
	}
}

func TestWrongPasswordIsNotRetried(t *testing.T) {
	f := newFake(t)
	f.wrongPW = true
	if err := f.open(&MemStore{}).SignIn(bg, "pw"); !errors.Is(err, ErrLogin) {
		t.Fatal(err)
	}
	if n := f.count("/signin/complete"); n != 1 {
		t.Fatalf("%d attempts", n)
	}
}

func TestOnlyAppleHosts(t *testing.T) {
	for u, want := range map[string]bool{
		"https://idmsa.apple.com/x": true, "https://p1-drivews.icloud.com:443/": true, "https://cvws.icloud-content.com/B": true,
		"http://idmsa.apple.com/": false, "https://evilapple.com/": false, "https://apple.com.evil.net/": false,
		"https://user@icloud.com/": false, "https://127.0.0.1/": false,
	} {
		p, _ := url.Parse(u)
		if allowApple(p) != want {
			t.Errorf("%s: want %v", u, want)
		}
	}
}

func TestDrive(t *testing.T) {
	f, d := signedIn(t)
	root, err := d.Root(bg)
	if err != nil {
		t.Fatal(err)
	}
	dir, err := d.Mkdir(bg, root, "Ardia Sync")
	if err != nil {
		t.Fatal(err)
	}
	put := func(name, s string, old *Item) Item {
		t.Helper()
		it, err := d.Put(bg, dir, name, strings.NewReader(s), int64(len(s)), 1_700_000_000_123, old)
		if err != nil {
			t.Fatal(err)
		}
		return it
	}
	get := func(it Item) string {
		t.Helper()
		var b bytes.Buffer
		if err := d.Download(bg, it, &b); err != nil {
			t.Fatal(err)
		}
		return b.String()
	}
	f.locked = 2 // a zone lock clears by itself
	a := put(`we"ird é.txt`, `{"error":"not an error"}`, nil)
	if got := get(a); got != `{"error":"not an error"}` {
		t.Fatal(got)
	}
	b := put(a.Name, "second", &a)
	if b.DocID != a.DocID || b.Etag == a.Etag || get(b) != "second" {
		t.Fatal("replace in place", a, b)
	}
	if _, err := d.Put(bg, dir, a.Name, strings.NewReader("x"), 1, 0, nil); err == nil {
		t.Fatal("a taken name was accepted")
	}
	put("empty", "", nil)
	kids, err := d.List(bg, dir, root)
	if err != nil || len(kids) != 2 || len(kids[0]) != 2 || len(kids[1]) != 1 || kids[0][0].Name != a.Name {
		t.Fatal(kids, err)
	}
	if n := f.count("retrieveItem"); n != 2 {
		t.Errorf("%d list requests, want the two folders in one", n)
	}
	if ok, err := d.Trash(bg, a); ok || err != nil {
		t.Fatal("a stale etag must report that nothing moved", ok, err)
	}
	r, err := d.Rename(bg, b, "plain.txt")
	if err != nil {
		t.Fatal(err)
	}
	if r, err = d.Move(bg, r, root); err != nil {
		t.Fatal(err)
	}
	if ok, err := d.Trash(bg, r); !ok || err != nil {
		t.Fatal(ok, err)
	}

	c := put("deck.key", "zip", nil)
	f.bundle[c.DocID] = true
	if err := d.Download(bg, c, &bytes.Buffer{}); !errors.Is(err, ErrBundle) {
		t.Fatal(err)
	}
	f.short[dir.ID] = true
	if _, err := d.List(bg, dir); !errors.Is(err, ErrIncomplete) {
		t.Fatal("a short listing was accepted", err)
	}
	if _, err := d.List(bg, root, Item{ID: "FOLDER::gone", Name: "gone"}); !errors.Is(err, ErrIncomplete) {
		t.Fatal("a missing folder was accepted", err)
	}
}
