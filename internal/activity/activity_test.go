package activity

import (
	"fmt"
	"testing"
	"time"

	"github.com/biomassa/licloud/internal/state"
)

func TestLines(t *testing.T) {
	noon := time.Date(2026, 12, 22, 12, 0, 0, 0, time.Local)
	ev := func(before time.Duration, pair, kind string) state.Event {
		return state.Event{At: noon.Add(-before).UnixMilli(), Pair: pair, Kind: kind}
	}
	m := time.Minute
	for name, c := range map[string]struct {
		in   []state.Event
		want string
	}{
		"empty":           {nil, ""},
		"joined":          {[]state.Event{ev(0, "a", "upload"), ev(m, "a", "download"), ev(2*m, "a", "upload")}, "a+2-1@0 "},
		"other folders":   {[]state.Event{ev(0, "b", "upload"), ev(m, "b", "upload")}, "b+0-0@0 b+0-0@1 "},
		"split by folder": {[]state.Event{ev(0, "a", "upload"), ev(m, "b", "upload"), ev(2*m, "a", "upload")}, "a+1-0@0 b+0-0@1 a+1-0@2 "},
		"two joined":      {[]state.Event{ev(0, "a", "upload"), ev(m, "c", "upload")}, "a+1-0@0 c+1-0@1 "},
		"split by event":  {[]state.Event{ev(0, "a", "upload"), ev(m, "a", "conflict"), ev(2*m, "a", "upload")}, "a+1-0@0 a+0-0@1 a+1-0@2 "},
		"quiet hour":      {[]state.Event{ev(0, "a", "upload"), ev(59*m, "a", "upload"), ev(119*m, "a", "upload")}, "a+2-0@0 a+1-0@119 "},
		"long burst":      {[]state.Event{ev(0, "a", "upload"), ev(50*m, "a", "upload"), ev(100*m, "a", "upload")}, "a+3-0@0 "},
		"new day":         {[]state.Event{ev(719*m, "a", "upload"), ev(721*m, "a", "upload")}, "a+1-0@719 a+1-0@721 "},
	} {
		got := ""
		for _, l := range Lines(c.in, map[string]bool{"a": true, "c": true}) {
			got += fmt.Sprintf("%s+%d-%d@%d ", l.Pair, l.Up, l.Down, noon.Sub(time.UnixMilli(l.At))/m)
		}
		if got != c.want {
			t.Errorf("%s: got %q, want %q", name, got, c.want)
		}
	}
}
