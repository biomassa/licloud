package state

import (
	"math"
	"os"
	"path/filepath"
	"reflect"
	"testing"

	"github.com/biomassa/licloud/internal/engine"
)

func TestRoundTrip(t *testing.T) {
	path := filepath.Join(t.TempDir(), "s", "state.db")
	d, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	p, other := d.Pair("a"), d.Pair("b")
	want := engine.NewState()
	b := &engine.Base{Key: "é/x'y", Hash: "h", HashedAt: 5, Etag: "e", DocID: "d", Stamp: engine.Stamp{Size: 1, Mtime: 2, Ctime: 3, Ino: math.MaxUint64}}
	want.Base[b.Key], want.Dirs["é"] = b, true
	want.Pending["p"] = engine.Deletion{Key: "p", From: engine.ICloud, Since: 9}
	want.Large["big"] = engine.Deny
	for _, err := range []error{p.PutBase(b), p.PutDir("é"), p.SetPending(want.Pending), p.SetLarge("big", engine.Deny),
		p.PutDir("gone"), p.DeleteDir("gone"), other.PutBase(b), other.DeleteBase(b.Key), d.Log(make([]Event, 1500)...)} {
		if err != nil {
			t.Fatal(err)
		}
	}
	d.Close()
	if i, _ := os.Stat(path); i.Mode().Perm() != 0o600 {
		t.Error(i.Mode())
	}
	if d, err = Open(path); err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	got, err := d.Pair("a").Load()
	if err != nil || !reflect.DeepEqual(got, want) {
		t.Fatalf("%+v %v", got, err)
	}
	if got, _ := d.Pair("b").Load(); len(got.Base) != 0 {
		t.Fatal("folders share records")
	}
	if ev, err := d.Recent(5000); err != nil || len(ev) != 1000 {
		t.Fatal(len(ev), err)
	}
	if err := d.Drop("a"); err != nil {
		t.Fatal(err)
	}
	if got, _ := d.Pair("a").Load(); !reflect.DeepEqual(got, engine.NewState()) {
		t.Fatal(got)
	}
}
