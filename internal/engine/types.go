// Package engine decides and carries out what a sync must do. It sees both
// sides through interfaces, so every rule is tested without disk or network.
//
// Paths are keys: POSIX, relative to the synced folder, Unicode NFC.
package engine

import (
	"context"
	"errors"
	"io"
)

// ErrChanged: a file is no longer as the scan saw it. Not a failure: the step
// is skipped and the next cycle decides again.
var ErrChanged = errors.New("changed since the scan")

// ErrAuth stops a cycle at once: every further request would fail too.
var ErrAuth = errors.New("sign-in needed")

// ErrUnsupported marks a remote file that cannot be synced (a Mac bundle). It
// is left alone on both sides and reported.
var ErrUnsupported = errors.New("cannot be synced")

// ErrNotExist: a local file is gone.
var ErrNotExist = errors.New("file does not exist")

// Stamp is a cheap fingerprint of a local file. Size and mtime alone are not
// enough: a different file renamed over the path can keep both, so ctime and
// inode count too, as in git.
type Stamp struct {
	Size  int64
	Mtime int64 // unix ns
	Ctime int64
	Ino   uint64
}

// LocalFile is a scanned file. Hash is filled in before planning where needed.
type LocalFile struct {
	Key string
	Stamp
	Hash     string
	HashedAt int64 // unix ns
}

// RemoteFile is a file on iCloud.
type RemoteFile struct {
	Key      string
	Size     int64
	Modified int64 // unix ms
	Etag     string
	DocID    string // survives renames and moves
	Handle   any
}

// Base is what both sides looked like when a path was last in sync.
type Base struct {
	Key string
	Stamp
	Hash     string
	HashedAt int64 // when Hash was computed; guards against same-tick edits
	Etag     string
	DocID    string
}

// Skipped is a path the scan refused, and why.
type Skipped struct{ Key, Reason string }

// LocalScan is the local tree.
type LocalScan struct {
	Files   map[string]*LocalFile
	Dirs    map[string]bool
	Skipped []Skipped
}

// RemoteScan is the iCloud tree.
type RemoteScan struct {
	Files   map[string]*RemoteFile
	Dirs    map[string]bool
	Skipped []Skipped
}

// Staged is a finished download waiting to be put in place.
type Staged interface {
	io.Writer
	// Finish closes the file and reports its content.
	Finish() (hash string, size int64, err error)
	// Discard removes it. Harmless after Commit.
	Discard()
}

// Local is the folder on this computer.
type Local interface {
	// Scan returns every file that is not ignored. It must fail, never return a
	// short list, when something is unreadable. Tracked keys win collisions.
	Scan(ctx context.Context, tracked func(key string) bool) (*LocalScan, error)
	Open(key string) (io.ReadCloser, error) // ErrNotExist when gone
	Stat(key string) (Stamp, error)         // ErrNotExist when gone
	Stage() (Staged, error)
	// Commit puts a staged file at key atomically, with mtime in unix ms (0: now).
	// It refuses to replace a file unless replace is set.
	Commit(s Staged, key string, mtimeMS int64, replace bool) (Stamp, error)
	Rename(from, to string) error // never overwrites
	Trash(key string) error       // recoverable, never a permanent delete
	Mkdir(key string) error
	Rmdir(key string) error // removes only an empty folder
}

// Remote is the folder on iCloud.
type Remote interface {
	Scan(ctx context.Context) (*RemoteScan, error) // fails on any short listing
	Download(ctx context.Context, f *RemoteFile, w io.Writer) error
	// Upload creates key, or replaces old in place if it is still as scanned.
	Upload(ctx context.Context, key string, r io.Reader, size, mtimeMS int64, old *RemoteFile) (*RemoteFile, error)
	Move(ctx context.Context, f *RemoteFile, to string) (*RemoteFile, error)
	Trash(ctx context.Context, f *RemoteFile) error
	Mkdir(ctx context.Context, key string) error
	// Rmdir moves a folder to the trash if it is empty; false if it is not.
	Rmdir(ctx context.Context, key string) (bool, error)
}

// Side names one of the two copies.
type Side string

const (
	Here   Side = "here"
	ICloud Side = "icloud"
)

// Deletion is a deletion waiting for the user.
type Deletion struct {
	Key   string
	From  Side  // the side the file vanished from
	Since int64 // unix ms
}

// Answer is the user's decision about one large file.
type Answer string

const (
	Allow Answer = "sync"
	Deny  Answer = "skip"
)

// State is the sync record of one folder.
type State struct {
	Base    map[string]*Base
	Dirs    map[string]bool
	Pending map[string]Deletion
	Large   map[string]Answer
}

// NewState returns an empty record.
func NewState() *State {
	return &State{map[string]*Base{}, map[string]bool{}, map[string]Deletion{}, map[string]Answer{}}
}

// Store persists a State. Each call is durable on its own, so a crash between
// two steps loses at most the record of one of them.
type Store interface {
	Load() (*State, error)
	PutBase(*Base) error
	DeleteBase(key string) error
	PutDir(key string) error
	DeleteDir(key string) error
	SetPending(map[string]Deletion) error
	SetLarge(key string, a Answer) error // "" forgets
}
