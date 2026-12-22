package tray

import (
	"testing"
	"time"

	"github.com/biomassa/licloud/internal/daemon"
)

func TestLine(t *testing.T) {
	now := time.UnixMilli(10_000_000)
	for want, s := range map[string]daemon.Status{
		"Signed out":                    {Mode: daemon.SignedOut},
		"Paused":                        {Mode: daemon.Paused},
		"Needs your answer":             {Mode: daemon.Question},
		"Offline":                       {Mode: daemon.Offline},
		"Syncing 3 of 12":               {Mode: daemon.Syncing, Folders: []daemon.FolderStatus{{Done: 2, Total: 12}}},
		"Up to date, checked just now":  {Mode: daemon.Idle, Checked: now.UnixMilli() - 5000},
		"Up to date, checked 1 min ago": {Mode: daemon.Idle, Checked: now.UnixMilli() - 61_000},
	} {
		if got := Line(s, now); got != want {
			t.Errorf("got %q, want %q", got, want)
		}
	}
}
