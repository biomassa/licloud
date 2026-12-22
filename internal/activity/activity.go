// Package activity prepares the log of synced files for reading.
package activity

import (
	"time"

	"github.com/biomassa/licloud/internal/engine"
	"github.com/biomassa/licloud/internal/state"
)

// Quiet is how long a folder must be still before its next transfer starts a
// new line.
const Quiet = time.Hour

// Line is one line of the list: an event, or, when Up or Down is set, that
// many transfers of one folder, of which the event is the latest.
type Line struct {
	state.Event
	Up, Down int
}

// Lines turns events, newest first, into lines. In the folders in joined,
// transfers that follow each other on the same day become one line.
func Lines(events []state.Event, joined map[string]bool) []Line {
	var out []Line
	var last time.Time // the oldest transfer in the line being joined
	open := false
	for _, e := range events {
		up, down := e.Kind == string(engine.Upload), e.Kind == string(engine.Download)
		if !joined[e.Pair] || !up && !down {
			out = append(out, Line{Event: e})
			open = false
			continue
		}
		at := time.UnixMilli(e.At)
		if !open || out[len(out)-1].Pair != e.Pair || last.Sub(at) >= Quiet || last.Format(time.DateOnly) != at.Format(time.DateOnly) {
			out = append(out, Line{Event: e})
		}
		l := &out[len(out)-1]
		if up {
			l.Up++
		} else {
			l.Down++
		}
		last, open = at, true
	}
	return out
}
