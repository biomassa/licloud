package apple

import (
	"context"
	"errors"
	"fmt"
	"io"
	"math/rand/v2"
	"path"
	"regexp"
	"strings"
	"time"
)

const (
	docsZone = "com.apple.CloudDocs"
	rootID   = "FOLDER::" + docsZone + "::root"
	// listBatch folders are asked for in one request. Apple's endpoint takes a
	// list; one request for a whole small tree is what keeps polling cheap.
	listBatch = 25
)

// Item is a file or folder in iCloud Drive.
type Item struct {
	ID       string // drivewsid
	DocID    string // docwsid: survives renames and moves
	Zone     string
	Etag     string
	Name     string // with extension
	Type     string // "file", "folder", "app_library", ...
	Size     int64
	Modified int64 // unix ms, 0 when unknown
	Created  int64
	Total    int64 // for a folder: the size of everything in it, 0 when unknown
	share    any
}

// IsFolder reports whether the item can hold others.
func (i Item) IsFolder() bool { return i.Type == "folder" || i.Type == "app_library" }

func parseTime(s string) int64 {
	t, err := time.Parse(time.RFC3339, s)
	if err != nil {
		return 0
	}
	return t.UnixMilli()
}

func toItem(d dict) Item {
	it := Item{ID: str(d, "drivewsid"), DocID: str(d, "docwsid"), Zone: str(d, "zone"), Etag: str(d, "etag"),
		Name: str(d, "name"), Type: strings.ToLower(str(d, "type")), Modified: parseTime(str(d, "dateModified")),
		Created: parseTime(str(d, "dateCreated")), share: d["shareID"]}
	if it.Zone == "" {
		it.Zone = docsZone
	}
	if ext := str(d, "extension"); ext != "" {
		it.Name += "." + ext
	}
	it.Size, _ = num(d, "size")
	it.Total, _ = num(d, "assetQuota")
	return it
}

// Drive is iCloud Drive over the web API. It caches nothing.
type Drive struct{ a *Auth }

// Drive opens iCloud Drive for a signed-in session.
func (a *Auth) Drive(ctx context.Context) (*Drive, error) {
	if err := a.driveAccess(ctx); err != nil {
		return nil, err
	}
	return &Drive{a}, nil
}

func (d *Drive) post(ctx context.Context, service, p string, body any, plain bool) (*response, error) {
	base, err := d.a.service(service)
	if err != nil {
		return nil, err
	}
	r := request{params: d.a.query(), json: body}
	if plain { // what Apple's web client sends for these calls
		r.headers = map[string]string{"Content-Type": "plain/text"}
	}
	return d.a.s.do(ctx, "POST", base+p, r)
}

func (d *Drive) details(ctx context.Context, folders []Item) ([]dict, error) {
	ask := make([]any, len(folders))
	for i, f := range folders {
		o := obj{{"drivewsid", f.ID}, {"partialData", false}}
		if f.share != nil {
			o = append(o, kv{"shareID", f.share})
		}
		ask[i] = o
	}
	res, err := d.post(ctx, "drivews", "/retrieveItemDetailsInFolders", ask, false)
	if err != nil {
		return nil, err
	}
	var got []dict
	if err := decodeJSON(res.body, &got); err != nil {
		return nil, fmt.Errorf("%w: unreadable answer", ErrIncomplete)
	}
	// Match by id, never by position.
	byID := make(map[string]dict, len(got))
	for _, g := range got {
		byID[str(g, "drivewsid")] = g
	}
	out := make([]dict, len(folders))
	for i, f := range folders {
		if out[i] = byID[f.ID]; out[i] == nil {
			return nil, fmt.Errorf("%w: no answer for %q", ErrIncomplete, f.Name)
		}
	}
	return out, nil
}

// Root returns the top of iCloud Drive.
func (d *Drive) Root(ctx context.Context) (Item, error) {
	got, err := d.details(ctx, []Item{{ID: rootID, Name: "iCloud Drive"}})
	if err != nil {
		return Item{}, err
	}
	it := toItem(got[0])
	it.Type = "folder"
	return it, nil
}

func children(folder Item, d dict) ([]Item, error) {
	raw, ok := d["items"].([]any)
	if !ok {
		return nil, fmt.Errorf("%w: no items for %q (status %s)", ErrIncomplete, folder.Name, str(d, "status"))
	}
	// A short listing looks exactly like deleted files, so it is an error.
	if want, ok := num(d, "numberOfItems"); ok && want != int64(len(raw)) {
		return nil, fmt.Errorf("%w: %q returned %d of %d items", ErrIncomplete, folder.Name, len(raw), want)
	}
	out := make([]Item, 0, len(raw))
	for _, r := range raw {
		m, ok := r.(dict)
		if !ok {
			return nil, fmt.Errorf("%w: unreadable item in %q", ErrIncomplete, folder.Name)
		}
		it := toItem(m)
		if it.ID == "" || it.Name == "" {
			return nil, fmt.Errorf("%w: unnamed item in %q", ErrIncomplete, folder.Name)
		}
		out = append(out, it)
	}
	return out, nil
}

// List returns the children of each folder, always fresh. It fails rather
// than return a short list.
func (d *Drive) List(ctx context.Context, folders ...Item) ([][]Item, error) {
	out := make([][]Item, 0, len(folders))
	for len(folders) > 0 {
		n := min(listBatch, len(folders))
		batch := folders[:n]
		folders = folders[n:]
		got, err := d.details(ctx, batch)
		if errors.Is(err, ErrIncomplete) && n > 1 { // one bad folder must not hide which one it is
			got = make([]dict, n)
			for i := range batch {
				one, err := d.details(ctx, batch[i:i+1])
				if err != nil {
					return nil, err
				}
				got[i] = one[0]
			}
		} else if err != nil {
			return nil, err
		}
		for i, g := range got {
			c, err := children(batch[i], g)
			if err != nil {
				return nil, err
			}
			out = append(out, c)
		}
	}
	return out, nil
}

// Download streams a file's content to w. The caller must discard what was
// written when it fails.
func (d *Drive) Download(ctx context.Context, f Item, w io.Writer) error {
	if f.Size == 0 {
		return nil // Apple answers 400 for an empty document
	}
	base, err := d.a.service("docws")
	if err != nil {
		return err
	}
	q := d.a.query()
	q["document_id"] = f.DocID
	res, err := d.a.s.do(ctx, "GET", base+"/ws/"+f.Zone+"/download/by_id", request{params: q})
	if err != nil {
		return err
	}
	m := res.dict()
	link := str(sub(m, "data_token"), "url")
	if link == "" {
		if str(sub(m, "package_token"), "url") != "" {
			return ErrBundle
		}
		return &APIError{res.status, "", "no download address for " + f.Name}
	}
	body, err := d.a.s.open(ctx, "GET", link, request{params: d.a.query()})
	if err != nil {
		return err
	}
	defer body.Body.Close()
	if body.StatusCode == 421 || body.StatusCode == 450 {
		return ErrAuthRequired
	}
	if body.StatusCode != 200 {
		return &APIError{body.StatusCode, "", "the download was refused"}
	}
	if _, err := io.Copy(w, body.Body); err != nil {
		return fmt.Errorf("the download was cut off: %w", err)
	}
	return nil
}

var tokenRe = regexp.MustCompile(`\bt=([^:"]+)`)

var contentTypes = map[string]string{
	".md": "text/markdown", ".txt": "text/plain", ".json": "application/json", ".css": "text/css",
	".js": "text/javascript", ".png": "image/png", ".jpg": "image/jpeg", ".jpeg": "image/jpeg",
	".gif": "image/gif", ".webp": "image/webp", ".svg": "image/svg+xml", ".pdf": "application/pdf",
}

var quoteEsc = strings.NewReplacer("\r", "%0D", "\n", "%0A", `"`, "%22")

// stage uploads bytes to a content slot, returning the new document id and the
// signature that attaches the content to a document.
func (d *Drive) stage(ctx context.Context, zone, name string, r io.Reader, size int64) (string, obj, error) {
	m := tokenRe.FindStringSubmatch(d.a.s.cookie("X-APPLE-WEBAUTH-VALIDATE"))
	if m == nil {
		return "", nil, fmt.Errorf("%w: no upload token", ErrAuthRequired)
	}
	base, err := d.a.service("docws")
	if err != nil {
		return "", nil, err
	}
	q := d.a.query()
	q["token"] = m[1]
	ctype := contentTypes[strings.ToLower(path.Ext(name))]
	res, err := d.a.s.do(ctx, "POST", base+"/ws/"+zone+"/upload/web", request{params: q,
		headers: map[string]string{"Content-Type": "plain/text"},
		json:    obj{{"filename", name}, {"type", "FILE"}, {"content_type", ctype}, {"size", size}}})
	if err != nil {
		return "", nil, err
	}
	var slots []dict
	if decodeJSON(res.body, &slots) != nil || len(slots) == 0 || str(slots[0], "url") == "" || str(slots[0], "document_id") == "" {
		return "", nil, &APIError{res.status, "", "the upload was not accepted"}
	}
	if ctype == "" {
		ctype = "application/octet-stream"
	}
	boundary := fmt.Sprintf("----licloud%016x%016x", rand.Uint64(), rand.Uint64())
	esc := quoteEsc.Replace(name)
	head := fmt.Sprintf("--%s\r\nContent-Disposition: form-data; name=\"%s\"; filename=\"%s\"\r\nContent-Type: %s\r\n\r\n", boundary, esc, esc, ctype)
	tail := "\r\n--" + boundary + "--\r\n"
	put, err := d.a.s.do(ctx, "POST", str(slots[0], "url"), request{
		headers: map[string]string{"Content-Type": "multipart/form-data; boundary=" + boundary},
		body:    io.MultiReader(strings.NewReader(head), r, strings.NewReader(tail)),
		size:    int64(len(head)) + size + int64(len(tail))})
	if err != nil {
		return "", nil, err
	}
	one := sub(put.dict(), "singleFile")
	if one == nil {
		return "", nil, &APIError{put.status, "", "the uploaded content was not stored"}
	}
	sig := obj{{"signature", one["fileChecksum"]}, {"wrapping_key", one["wrappingKey"]},
		{"reference_signature", one["referenceChecksum"]}, {"size", one["size"]}}
	if one["receipt"] != nil { // absent for empty files
		sig = append(sig, kv{"receipt", one["receipt"]})
	}
	return str(slots[0], "document_id"), sig, nil
}

// zoneLocked: Apple rejects a write that races another in the same zone. The
// rejected write did not apply, so repeating it is safe.
func zoneLocked(err error) bool {
	var api *APIError
	return errors.As(err, &api) && (strings.Contains(api.Reason, "CAS Op-Lock") ||
		strings.Contains(strings.ToLower(api.Reason), "concurrent write") || api.Code == "ZONE_BUSY")
}

func retryLocked(ctx context.Context, fn func() (*response, error)) (*response, error) {
	for i := 1; ; i++ {
		res, err := fn()
		if err == nil || !zoneLocked(err) || i == 5 {
			return res, err
		}
		pause := time.Duration(float64(250*time.Millisecond) * float64(int(1)<<i) * (0.5 + rand.Float64()))
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(pause):
		}
	}
}

// Put uploads a file into parent. With existing it replaces that document in
// place: same id, no moment without a copy. Apple applies a replace
// unconditionally, so the caller must check the etag just before. Without
// existing, a name that is already taken is refused.
func (d *Drive) Put(ctx context.Context, parent Item, name string, r io.Reader, size, mtimeMS int64, existing *Item) (Item, error) {
	docID, sig, err := d.stage(ctx, parent.Zone, name, r, size)
	if err != nil {
		return Item{}, err
	}
	created := mtimeMS
	if existing != nil {
		docID, name = existing.DocID, existing.Name
		if existing.Created > 0 {
			created = existing.Created
		}
	}
	body := obj{{"data", sig}, {"command", "add_file"}, {"create_short_guid", true}, {"document_id", docID},
		{"path", obj{{"starting_document_id", parent.DocID}, {"path", name}}}, {"allow_conflict", false},
		{"file_flags", obj{{"is_writable", true}, {"is_executable", false}, {"is_hidden", false}}},
		{"mtime", mtimeMS}, {"btime", created}}
	res, err := retryLocked(ctx, func() (*response, error) {
		return d.post(ctx, "docws", "/ws/"+parent.Zone+"/update/documents", body, true)
	})
	if err != nil {
		return Item{}, err
	}
	var result dict
	if l := list(res.dict(), "results"); len(l) > 0 {
		result = l[0]
	}
	doc, st := sub(result, "document"), sub(result, "status")
	if code, ok := num(st, "status_code"); str(doc, "document_id") == "" || ok && code != 0 {
		return Item{}, &APIError{res.status, str(st, "status_code"), "the upload was not confirmed: " + str(st, "error_message")}
	}
	return Item{ID: "FILE::" + parent.Zone + "::" + str(doc, "document_id"), DocID: str(doc, "document_id"), Zone: parent.Zone,
		Etag: str(doc, "etag"), Name: name, Type: "file", Size: size, Modified: mtimeMS / 1000 * 1000, Created: created}, nil
}

// Mkdir creates a folder.
func (d *Drive) Mkdir(ctx context.Context, parent Item, name string) (Item, error) {
	res, err := retryLocked(ctx, func() (*response, error) {
		return d.post(ctx, "drivews", "/createFolders", obj{{"destinationDrivewsId", parent.ID},
			{"folders", []any{obj{{"clientId", "FOLDER::UNKNOWN_ZONE::TempId-" + newUUID()}, {"name", name}}}}}, true)
	})
	if err != nil {
		return Item{}, err
	}
	if l := list(res.dict(), "folders"); len(l) > 0 && str(l[0], "drivewsid") != "" {
		it := toItem(l[0])
		it.Type = "folder"
		if str(l[0], "zone") == "" {
			it.Zone = parent.Zone
		}
		if it.DocID != "" && it.Name != "" {
			return it, nil
		}
	}
	kids, err := d.List(ctx, parent)
	if err != nil {
		return Item{}, err
	}
	for _, k := range kids[0] {
		if k.IsFolder() && k.Name == name {
			return k, nil
		}
	}
	return Item{}, &APIError{res.status, "", "the folder was not created"}
}

func (d *Drive) change(ctx context.Context, p string, body obj) (dict, error) {
	res, err := retryLocked(ctx, func() (*response, error) { return d.post(ctx, "drivews", p, body, false) })
	if err != nil {
		return nil, err
	}
	if l := list(res.dict(), "items"); len(l) > 0 {
		return l[0], nil
	}
	return nil, &APIError{res.status, "", "the change was not confirmed"}
}

func ref(it Item) obj { return obj{{"drivewsid", it.ID}, {"etag", it.Etag}, {"clientId", it.ID}} }

// Trash moves an item to Recently Deleted. False means nothing happened: with
// a stale etag Apple answers 200 and leaves the item where it was.
func (d *Drive) Trash(ctx context.Context, it Item) (bool, error) {
	r, err := d.change(ctx, "/moveItemsToTrash", obj{{"items", []any{ref(it)}}})
	return str(r, "parentId") == "TRASH_ROOT", err
}

// Move puts an item into another folder and returns it as it now is.
func (d *Drive) Move(ctx context.Context, it, dest Item) (Item, error) {
	r, err := d.change(ctx, "/moveItems", obj{{"destinationDrivewsId", dest.ID}, {"items", []any{ref(it)}}})
	return moved(it, r, err)
}

// Rename changes an item's name and returns it as it now is.
func (d *Drive) Rename(ctx context.Context, it Item, name string) (Item, error) {
	r, err := d.change(ctx, "/renameItems", obj{{"items", []any{obj{{"drivewsid", it.ID}, {"etag", it.Etag}, {"name", name}}}}})
	it.Name = name
	return moved(it, r, err)
}

func moved(it Item, r dict, err error) (Item, error) {
	if err != nil {
		return it, err
	}
	if str(r, "etag") == "" || str(r, "status") != "" && str(r, "status") != "OK" {
		return it, &APIError{200, str(r, "status"), "the change was not confirmed"}
	}
	it.Etag = str(r, "etag")
	return it, nil
}
