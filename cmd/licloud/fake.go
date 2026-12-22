//go:build fake

package main

import (
	"fmt"
	"os"
	"strings"

	"github.com/biomassa/licloud/internal/apple"
)

// In a "fake" build the whole app runs against a simulated Apple with sample
// files. The verification code is 123456.
func init() {
	f := apple.NewFake(func(s string, a ...any) { fmt.Fprintf(os.Stderr, "fake: "+s+"\n", a...) })
	f.Seed(os.Getenv("FAKE_CODE"), "Ardia Sync", "Documents", "Photos export")
	for i := range 40 {
		f.PutFile("Ardia Sync/chain/scope", fmt.Sprintf("%026d.nns", i), strings.Repeat("sealed", 200))
		f.PutFile("Documents/Work", fmt.Sprintf("report %d.txt", i), "sample")
	}
	f.PutFile("Documents/Scans", "scan.pdf", strings.Repeat("%PDF", 1000))
	store := &apple.MemStore{}
	openAuth = func(id string) (*apple.Auth, error) { return f.Open(id, store) }
}
