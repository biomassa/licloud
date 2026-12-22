// Package remote is the engine's view of a folder in iCloud Drive.
package remote

import (
	"context"
	"errors"
	"fmt"
	"io"
	"slices"
	"strings"
	"sync"

	"github.com/biomassa/licloud/internal/apple"
	"github.com/biomassa/licloud/internal/engine"
)

// ErrMissing: the synced folder is no longer where it was on iCloud.
var ErrMissing = errors.New("the folder was moved or deleted on iCloud")

// drive is the part of apple.Drive used here.
type drive interface {
	List(ctx context.Context, folders ...apple.Item) ([][]apple.Item, error)
	Download(ctx context.Context, f apple.Item, w io.Writer) error
	Put(ctx context.Context, parent apple.Item, name string, r io.Reader, size, mtimeMS int64, existing *apple.Item) (apple.Item, error)
	Mkdir(ctx context.Context, parent apple.Item, name string) (apple.Item, error)
	Trash(ctx context.Context, it apple.Item) (bool, error)
	Move(ctx context.Context, it, dest apple.Item) (apple.Item, error)
	Rename(ctx context.Context, it apple.Item, name string) (apple.Item, error)
}

// Folder is one synced folder. ID and ParentID identify it, so it may be
// renamed on another device; being moved or deleted is an error, not an empty
// folder.
type Folder struct {
	d            drive
	id, parentID string

	mu      sync.Mutex
	folders map[string]apple.Item // key -> folder, "" is the top
	make    sync.Mutex            // one folder creation at a time
}

// New returns the folder with the given iCloud ids.
func New(d drive, id, parentID string) *Folder { return &Folder{d: d, id: id, parentID: parentID} }

func convert(err error) error {
	switch {
	case errors.Is(err, apple.ErrAuthRequired):
		return fmt.Errorf("%w: %w", engine.ErrAuth, err)
	case errors.Is(err, apple.ErrBundle):
		return fmt.Errorf("%w: %w", engine.ErrUnsupported, err)
	}
	return err
}

func file(key string, it apple.Item) *engine.RemoteFile {
	return &engine.RemoteFile{Key: key, Size: it.Size, Modified: it.Modified, Etag: it.Etag, DocID: it.DocID, Handle: it}
}

func join(dir, name string) string {
	if dir == "" {
		return engine.Key(name)
	}
	return engine.Key(dir + "/" + name)
}

func badName(n string) bool {
	return n == "." || n == ".." || len(n) > 255 || strings.ContainsAny(n, "/\x00")
}

// Apple needs about as long for each folder in a request as for a request of its
// own, so a wide tree is listed by several small requests at once.
const (
	parallelLists = 8
	listSize      = 10 // folders in one request, at most
)

// Scan implements engine.Remote.
func (f *Folder) Scan(ctx context.Context) (*engine.RemoteScan, error) {
	top := apple.Item{ID: f.id, Name: "the synced folder", Type: "folder"}
	first, err := f.d.List(ctx, apple.Item{ID: f.parentID, Name: "its parent folder"}, top)
	if errors.Is(err, apple.ErrIncomplete) {
		return nil, fmt.Errorf("%w (%v)", ErrMissing, err)
	}
	if err != nil {
		return nil, convert(err)
	}
	i := slices.IndexFunc(first[0], func(it apple.Item) bool { return it.ID == f.id })
	if i < 0 {
		return nil, ErrMissing
	}
	top = first[0][i]

	s := &engine.RemoteScan{Files: map[string]*engine.RemoteFile{}, Dirs: map[string]bool{}}
	folders := map[string]apple.Item{"": top}
	seen := map[string]bool{}
	type dir struct {
		key string
		it  apple.Item
	}
	var next []dir
	add := func(parent string, kids []apple.Item) {
		for _, c := range kids {
			key := join(parent, strings.ReplaceAll(c.Name, "/", ":"))
			if engine.Ignores(key) {
				continue
			}
			why := ""
			switch {
			case badName(c.Name):
				why = "a name that Linux cannot store"
			case seen[key]:
				why = "two names on iCloud differ only in how accents are stored"
				delete(s.Files, key)
			case !c.IsFolder() && c.Type != "file":
				why = "not a regular file on iCloud (" + c.Type + ")"
			}
			if why != "" {
				s.Skipped = append(s.Skipped, engine.Skipped{Key: key, Reason: why})
				continue
			}
			seen[key] = true
			if c.IsFolder() {
				folders[key] = c
				s.Dirs[key] = true
				next = append(next, dir{key, c})
			} else {
				s.Files[key] = file(key, c)
			}
		}
	}
	add("", first[1])
	for len(next) > 0 {
		level := next
		next = nil
		size := min((len(level)+parallelLists-1)/parallelLists, listSize)
		chunks := slices.Collect(slices.Chunk(level, size))
		got := make([][][]apple.Item, len(chunks))
		errs := make([]error, len(chunks))
		sem := make(chan struct{}, parallelLists)
		var wg sync.WaitGroup
		for i, c := range chunks {
			wg.Go(func() {
				sem <- struct{}{}
				defer func() { <-sem }()
				items := make([]apple.Item, len(c))
				for j, d := range c {
					items[j] = d.it
				}
				got[i], errs[i] = f.d.List(ctx, items...)
			})
		}
		wg.Wait()
		// One failed listing fails the scan: a missing subtree must never look
		// like deleted files.
		if err := errors.Join(errs...); err != nil {
			return nil, convert(err)
		}
		for i, c := range chunks {
			for j, d := range c {
				add(d.key, got[i][j])
			}
		}
	}
	f.mu.Lock()
	f.folders = folders
	f.mu.Unlock()
	return s, nil
}

// Download implements engine.Remote.
func (f *Folder) Download(ctx context.Context, r *engine.RemoteFile, w io.Writer) error {
	return convert(f.d.Download(ctx, r.Handle.(apple.Item), w))
}

func (f *Folder) known(key string) (apple.Item, bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	it, ok := f.folders[key]
	return it, ok
}

// folder returns the folder at key, creating it and its parents if needed.
func (f *Folder) folder(ctx context.Context, key string) (apple.Item, error) {
	if it, ok := f.known(key); ok {
		return it, nil
	}
	f.make.Lock()
	defer f.make.Unlock()
	return f.create(ctx, key)
}

func (f *Folder) create(ctx context.Context, key string) (apple.Item, error) {
	if it, ok := f.known(key); ok {
		return it, nil
	}
	if key == "" {
		return apple.Item{}, errors.New("the iCloud folder was not scanned yet")
	}
	parent, err := f.create(ctx, engine.Parent(key))
	if err != nil {
		return apple.Item{}, err
	}
	kids, err := f.d.List(ctx, parent) // another device may have made it meanwhile
	if err != nil {
		return apple.Item{}, convert(err)
	}
	name := key[strings.LastIndexByte(key, '/')+1:]
	i := slices.IndexFunc(kids[0], func(it apple.Item) bool { return it.IsFolder() && engine.Key(it.Name) == name })
	var it apple.Item
	if i >= 0 {
		it = kids[0][i]
	} else if it, err = f.d.Mkdir(ctx, parent, name); err != nil {
		return it, convert(err)
	}
	f.mu.Lock()
	f.folders[key] = it
	f.mu.Unlock()
	return it, nil
}

// current re-reads an item and fails if it is not as scanned. Apple applies
// writes without checking the etag, so this is what protects another device's
// edit; about a second between check and write stays unguarded.
func (f *Folder) current(ctx context.Context, r *engine.RemoteFile) (apple.Item, error) {
	parent, err := f.folder(ctx, engine.Parent(r.Key))
	if err != nil {
		return apple.Item{}, err
	}
	kids, err := f.d.List(ctx, parent)
	if err != nil {
		return apple.Item{}, convert(err)
	}
	for _, it := range kids[0] {
		if it.DocID == r.DocID {
			if it.Etag != r.Etag {
				return it, fmt.Errorf("%s was edited on iCloud: %w", r.Key, engine.ErrChanged)
			}
			return it, nil
		}
	}
	return apple.Item{}, fmt.Errorf("%s was moved or deleted on iCloud: %w", r.Key, engine.ErrChanged)
}

// Upload implements engine.Remote.
func (f *Folder) Upload(ctx context.Context, key string, r io.Reader, size, mtimeMS int64, old *engine.RemoteFile) (*engine.RemoteFile, error) {
	parent, err := f.folder(ctx, engine.Parent(key))
	if err != nil {
		return nil, err
	}
	var existing *apple.Item
	if old != nil {
		it, err := f.current(ctx, old)
		if err != nil {
			return nil, err
		}
		existing = &it
	}
	it, err := f.d.Put(ctx, parent, key[strings.LastIndexByte(key, '/')+1:], r, size, mtimeMS, existing)
	if err != nil {
		return nil, convert(err)
	}
	return file(key, it), nil
}

// Move implements engine.Remote.
func (f *Folder) Move(ctx context.Context, r *engine.RemoteFile, to string) (*engine.RemoteFile, error) {
	it, err := f.current(ctx, r)
	if err != nil {
		return nil, err
	}
	if engine.Parent(r.Key) != engine.Parent(to) {
		dest, err := f.folder(ctx, engine.Parent(to))
		if err != nil {
			return nil, err
		}
		if it, err = f.d.Move(ctx, it, dest); err != nil {
			return nil, convert(err)
		}
	}
	if name := to[strings.LastIndexByte(to, '/')+1:]; engine.Key(it.Name) != name {
		if it, err = f.d.Rename(ctx, it, name); err != nil {
			return nil, convert(err)
		}
	}
	return file(to, it), nil
}

// Trash implements engine.Remote.
func (f *Folder) Trash(ctx context.Context, r *engine.RemoteFile) error {
	ok, err := f.d.Trash(ctx, r.Handle.(apple.Item))
	if err != nil {
		return convert(err)
	}
	if !ok { // Apple answers 200 for a stale etag and does nothing
		return fmt.Errorf("%s changed on iCloud, so it was not deleted: %w", r.Key, engine.ErrChanged)
	}
	return nil
}

// Mkdir implements engine.Remote.
func (f *Folder) Mkdir(ctx context.Context, key string) error {
	_, err := f.folder(ctx, key)
	return err
}

// Rmdir implements engine.Remote.
func (f *Folder) Rmdir(ctx context.Context, key string) (bool, error) {
	it, ok := f.known(key)
	if !ok || key == "" {
		return false, nil
	}
	kids, err := f.d.List(ctx, it)
	if err != nil {
		return false, convert(err)
	}
	for _, k := range kids[0] {
		if !engine.Ignores(engine.Key(k.Name)) {
			return false, nil
		}
	}
	ok, err = f.d.Trash(ctx, it)
	if ok {
		f.mu.Lock()
		delete(f.folders, key)
		f.mu.Unlock()
	}
	return ok, convert(err)
}
