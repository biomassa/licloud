//go:build fake

package apple

import (
	"context"
	"crypto/rand"
	"crypto/sha1"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"math/big"
	"mime"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"time"

	"filippo.io/nistec"
)

// MemStore keeps a session in memory.
type MemStore struct{ b []byte }

func (m *MemStore) Load() ([]byte, error) { return m.b, nil }
func (m *MemStore) Save(b []byte) error   { m.b = append([]byte{}, b...); return nil }
func (m *MemStore) Clear() error          { m.b = nil; return nil }

// verifier is Apple's side of SPAKE2.
type verifier struct {
	w0, y  *big.Int
	l, msg *nistec.P256Point
	secret *spakeSecret
}

func newVerifier(code, salt string) *verifier {
	w0, w1, _ := computeW0W1(code, salt)
	y, _ := randomScalar()
	l, _ := mulBase(w1)
	yg, _ := mulBase(y)
	wn, _ := mulPoint(mustPoint(spakeN), w0)
	return &verifier{w0: w0, y: y, l: l, msg: addPoint(yg, wn)}
}

func (v *verifier) step(client []byte) []byte {
	cp, err := nistec.NewP256Point().SetBytes(client)
	if err != nil {
		panic(err)
	}
	wm, _ := mulPoint(mustPoint(spakeM), new(big.Int).Sub(p256Order, new(big.Int).Mod(v.w0, p256Order)))
	adj := addPoint(cp, wm)
	z, _ := mulPoint(adj, v.y)
	vv, _ := mulPoint(v.l, v.y)
	v.secret = newSpakeSecret(cp, v.msg, z, vv, v.w0)
	return hmac256(v.secret.confirmServer, client)
}

func sealCode(key []byte, code string) string {
	aead, _ := bridgeAEAD(key)
	iv := make([]byte, 12)
	rand.Read(iv)
	ct := aead.Seal(nil, iv, []byte(code), []byte{0})
	n := len(ct) - 16
	out := append([]byte{0}, iv...)
	out = append(append(out, ct[n:]...), ct[:n]...)
	return base64.StdEncoding.EncodeToString(out)
}

type fakeSock struct {
	in     chan []byte
	mu     sync.Mutex
	sent   [][]byte
	closed bool
}

func (f *fakeSock) send(b []byte) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.sent = append(f.sent, b)
	return nil
}
func (f *fakeSock) read(d time.Duration) ([]byte, error) {
	select {
	case b := <-f.in:
		return b, nil
	case <-time.After(min(d, 2*time.Second)):
		return nil, fmt.Errorf("timeout")
	}
}
func (f *fakeSock) close() { f.mu.Lock(); f.closed = true; f.mu.Unlock() }

const fakeSalt = "BQUFBQUFBQUFBQUFBQUFBQ=="

// Fake scripts Apple's sign-in and Drive endpoints on a local TLS server.
type Fake struct {
	fail   func(string, ...any)
	srv    *httptest.Server
	mu     sync.Mutex
	calls  []string
	bodies map[string]string

	code, finalCode          string
	bridge, already, wrongPW bool
	trusted, valid, offline  bool
	shaky                    int  // uploads that are stored but answered with 502
	expired                  bool // Drive answers 421 until the next login
	locked                   int
	v                        *verifier
	sock                     *fakeSock
	uuid                     string

	folders map[string][]dict // folder id -> children
	content map[string][]byte // doc id -> bytes
	bundle  map[string]bool
	short   map[string]bool
	seq     int

	slow sync.Map // folder id -> how long listing it takes
}

// NewFake starts a simulated Apple. It exists only in builds with the "fake"
// tag, for tests and for trying the app without an account.
func NewFake(fail func(string, ...any)) *Fake {
	f := &Fake{fail: fail, code: "123456", finalCode: "987654", bodies: map[string]string{}, folders: map[string][]dict{rootID: {}},
		content: map[string][]byte{}, bundle: map[string]bool{}, short: map[string]bool{}}
	f.srv = httptest.NewTLSServer(http.HandlerFunc(f.serve))
	return f
}

// Open is apple.Open against the simulated servers.
func (f *Fake) Open(id string, store SessionStore) (*Auth, error) {
	a, err := Open(id, store)
	if err != nil {
		return nil, err
	}
	a.idmsa, a.setup = f.srv.URL, f.srv.URL+"/setup/ws/1"
	a.auth = a.idmsa + "/appleauth/auth"
	a.s.http = f.srv.Client()
	a.s.http.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	base, _ := url.Parse(f.srv.URL)
	a.s.allow = func(u *url.URL) bool { return u.Host == base.Host }
	a.dial = func(context.Context, string, string) (bridgeSocket, error) {
		f.sock = &fakeSock{in: make(chan []byte, 8)}
		f.sock.in <- pbBytes(1, append(pbBytes(1, []byte("AQID")), pbUint(2, 0)...))
		return f.sock, nil
	}
	return a, nil
}

func (f *Fake) count(part string) (n int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, c := range f.calls {
		if strings.Contains(c, part) {
			n++
		}
	}
	return
}

func (f *Fake) push(d dict) {
	b, _ := json.Marshal(d)
	h := sha1.Sum([]byte("com.apple.idmsauthwidget"))
	in := append(pbBytes(1, h[:]), pbUint(2, 7)...)
	f.sock.in <- pbBytes(2, append(in, pbBytes(4, append([]byte{1, 2}, b...))...))
}

func (f *Fake) nextEtag() string { f.seq++; return fmt.Sprintf("e%d", f.seq) }

func (f *Fake) find(id string) (parent string, i int) {
	for p, kids := range f.folders {
		for i, k := range kids {
			if k["drivewsid"] == id {
				return p, i
			}
		}
	}
	return "", -1
}

func (f *Fake) serve(w http.ResponseWriter, r *http.Request) {
	raw, _ := io.ReadAll(r.Body)
	if strings.HasSuffix(r.URL.Path, "/retrieveItemDetailsInFolders") {
		var ask []dict
		decodeJSON(raw, &ask)
		for _, a := range ask {
			if d, ok := f.slow.Load(str(a, "drivewsid")); ok {
				select {
				case <-time.After(d.(time.Duration)):
				case <-r.Context().Done():
				}
			}
		}
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls = append(f.calls, r.Method+" "+r.URL.Path)
	f.bodies[r.URL.Path] = string(raw)
	var body dict
	decodeJSON(raw, &body)
	reply := func(status int, v any) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		json.NewEncoder(w).Encode(v)
	}
	p := r.URL.Path
	if f.offline {
		reply(503, dict{})
		return
	}
	ends := func(s string) bool { return strings.HasSuffix(p, s) }
	account := func() dict {
		return dict{"dsInfo": dict{"dsid": "12345", "hsaVersion": 2}, "hsaTrustedBrowser": f.trusted,
			"webservices": dict{"drivews": dict{"url": f.srv.URL + "/drive"}, "docws": dict{"url": f.srv.URL + "/docs"}}}
	}
	if f.expired && (strings.HasPrefix(p, "/drive") || strings.HasPrefix(p, "/docs")) {
		reply(421, dict{"reason": "Invalid global session"})
		return
	}
	switch {
	case ends("/authorize/signin"):
		w.WriteHeader(200)
	case ends("/signin/init"):
		reply(200, dict{"salt": base64.StdEncoding.EncodeToString(make([]byte, 16)), "b": base64.StdEncoding.EncodeToString(append([]byte{9}, make([]byte, 200)...)), "c": "cc", "iteration": 1000, "protocol": "s2k"})
	case ends("/signin/complete"):
		if f.wrongPW {
			reply(401, dict{"serviceErrors": []any{dict{"code": "-20101", "message": "Your Apple ID or password was incorrect."}}})
			return
		}
		w.Header().Set("X-Apple-Session-Token", "session-1")
		w.Header().Set("scnt", "scnt-1")
		w.Header().Set("X-Apple-ID-Account-Country", "USA")
		if f.already {
			f.trusted = true
			reply(200, dict{})
			return
		}
		reply(409, dict{"authType": "hsa2"})
	case p == "/appleauth/auth":
		route := "auth/verify/phone"
		if f.bridge {
			route = "auth/bridge/step"
		}
		boot, _ := json.Marshal(dict{"direct": dict{"authInitialRoute": route, "hasTrustedDevices": f.bridge, "twoSV": dict{
			"sourceAppId": "1159", "bridgeInitiateData": dict{"apnsTopic": "com.apple.idmsauthwidget", "apnsEnvironment": "prod",
				"phoneNumberVerification": dict{"trustedPhoneNumber": dict{"id": 1, "pushMode": "sms", "obfuscatedNumber": "•••• 42"}}}}}})
		w.Header().Set("Content-Type", "text/html")
		fmt.Fprintf(w, `<html><script type="application/json" class="boot_args">%s</script></html>`, boot)
	case ends("/verify/phone"):
		reply(200, dict{})
	case ends("/securitycode"):
		if str(sub(body, "securityCode"), "code") == f.code {
			reply(200, dict{})
		} else {
			reply(400, dict{"errorMessage": "Incorrect code"})
		}
	case ends("/bridge/step/0"):
		f.uuid = str(body, "sessionUUID")
		f.v = newVerifier(f.code, fakeSalt)
		f.push(dict{"sessionUUID": f.uuid, "nextStep": 2, "salt": fakeSalt, "txnid": "t-1"})
		w.WriteHeader(200)
	case ends("/bridge/step/2"):
		m, _ := base64.StdEncoding.DecodeString(str(body, "data"))
		conf := f.v.step(m)
		enc := base64.StdEncoding.EncodeToString
		f.push(dict{"sessionUUID": f.uuid, "nextStep": 4, "data": enc([]byte(enc(f.v.msg.Bytes()) + "_" + enc(conf)))})
		w.WriteHeader(200)
	case ends("/bridge/step/4"):
		m, _ := base64.StdEncoding.DecodeString(str(body, "data"))
		if hex.EncodeToString(m) != hex.EncodeToString(hmac256(f.v.secret.confirmClient, f.v.msg.Bytes())) {
			f.fail("client confirmation is wrong")
		}
		f.push(dict{"sessionUUID": f.uuid, "nextStep": 6, "encryptedCode": sealCode(verifierKey(f.v.secret.sharedKey), f.finalCode)})
		w.WriteHeader(200)
	case ends("/bridge/code/validate"):
		if str(body, "code") != f.finalCode {
			w.WriteHeader(412)
		}
	case ends("/bridge/step/6"):
		w.WriteHeader(200)
	case ends("/2sv/trust"):
		f.trusted = true
		w.Header().Set("X-Apple-TwoSV-Trust-Token", "trust-1")
		w.Header().Set("X-Apple-Session-Token", "session-2")
		w.WriteHeader(204)
	case ends("/accountLogin"):
		f.valid, f.expired = true, false
		w.Header().Add("Set-Cookie", `X-APPLE-WEBAUTH-TOKEN="v=2:t=abc"; Path=/; Secure`)
		w.Header().Add("Set-Cookie", `X-APPLE-WEBAUTH-VALIDATE="v=1:t=UPLOADTOKEN"; Path=/; Secure`)
		reply(200, account())
	case ends("/validate"):
		if f.valid {
			reply(200, account())
		} else {
			reply(421, dict{"error": "Missing token"})
		}
	case ends("/requestWebAccessState"):
		reply(200, dict{"isICDRSDisabled": false})

	case ends("/retrieveItemDetailsInFolders"):
		var ask []dict
		decodeJSON(raw, &ask)
		out := []any{}
		for i := len(ask) - 1; i >= 0; i-- { // reversed: callers must match by id
			id := str(ask[i], "drivewsid")
			kids, ok := f.folders[id]
			if !ok {
				continue
			}
			n := len(kids)
			if f.short[id] {
				n++
			}
			out = append(out, dict{"drivewsid": id, "docwsid": strings.TrimPrefix(id, "FOLDER::"+docsZone+"::"), "items": kids, "numberOfItems": n, "etag": "x", "type": "FOLDER"})
		}
		reply(200, out)
	case ends("/createFolders"):
		folder := list(body, "folders")[0]
		f.seq++
		id := fmt.Sprintf("FOLDER::%s::d%d", docsZone, f.seq)
		n := dict{"drivewsid": id, "docwsid": fmt.Sprintf("d%d", f.seq), "zone": docsZone, "etag": f.nextEtag(), "name": str(folder, "name"), "type": "FOLDER"}
		parent := str(body, "destinationDrivewsId")
		f.folders[parent] = append(f.folders[parent], n)
		f.folders[id] = []dict{}
		reply(200, dict{"folders": []any{n}})
	case ends("/upload/web"):
		if r.URL.Query().Get("token") != "UPLOADTOKEN" {
			f.fail("missing upload token")
		}
		f.seq++
		reply(200, []any{dict{"url": fmt.Sprintf("%s/slot/%d", f.srv.URL, f.seq), "document_id": fmt.Sprintf("doc%d", f.seq)}})
	case strings.HasPrefix(p, "/slot/"):
		_, params, _ := mime.ParseMediaType(r.Header.Get("Content-Type"))
		part, err := multipart.NewReader(strings.NewReader(string(raw)), params["boundary"]).NextPart()
		if err != nil {
			f.fail("%v", err)
			return
		}
		data, _ := io.ReadAll(part)
		f.content["slot"+p[6:]] = data
		reply(200, dict{"singleFile": dict{"fileChecksum": "slot" + p[6:], "wrappingKey": "k", "referenceChecksum": "r", "size": len(data)}})
	case ends("/update/documents"):
		if f.locked > 0 {
			f.locked--
			reply(500, dict{"reason": "Sync zone CAS Op-Lock failed. There was a concurrent write"})
			return
		}
		doc := str(body, "document_id")
		at := sub(body, "path")
		parent, name := "FOLDER::"+docsZone+"::"+str(at, "starting_document_id"), str(at, "path")
		data := f.content[str(sub(body, "data"), "signature")]
		mt, _ := num(body, "mtime")
		n := dict{"drivewsid": "FILE::" + docsZone + "::" + doc, "docwsid": doc, "zone": docsZone, "etag": f.nextEtag(), "name": name, "type": "FILE",
			"size": len(data), "dateModified": time.UnixMilli(mt).UTC().Format(time.RFC3339)}
		at0 := -1
		for i, k := range f.folders[parent] {
			if k["docwsid"] == doc {
				at0 = i
			} else if k["name"] == name {
				reply(200, dict{"results": []any{dict{"status": dict{"status_code": 7, "error_message": "Uniqueness constraint violation"}}}})
				return
			}
		}
		if at0 >= 0 {
			f.folders[parent][at0] = n
		} else {
			f.folders[parent] = append(f.folders[parent], n)
		}
		f.content[doc] = data
		if f.shaky > 0 {
			f.shaky--
			reply(502, dict{})
			return
		}
		reply(200, dict{"results": []any{dict{"status": dict{"status_code": 0}, "document": dict{"document_id": doc, "etag": n["etag"]}}}})
	case ends("/download/by_id"):
		id := r.URL.Query().Get("document_id")
		kind := "data_token"
		if f.bundle[id] {
			kind = "package_token"
		}
		reply(200, dict{kind: dict{"url": f.srv.URL + "/blob/" + id}})
	case strings.HasPrefix(p, "/blob/"):
		w.Header().Set("Content-Type", "application/json") // content is data even when it looks like an error
		w.Write(f.content[p[6:]])
	case ends("/moveItemsToTrash"), ends("/moveItems"), ends("/renameItems"):
		it := list(body, "items")[0]
		parent, i := f.find(str(it, "drivewsid"))
		if i < 0 {
			reply(404, dict{"reason": "gone"})
			return
		}
		n := f.folders[parent][i]
		if n["etag"] != str(it, "etag") {
			reply(200, dict{"items": []any{n}})
			return
		}
		n["etag"] = f.nextEtag()
		if ends("/renameItems") {
			n["name"] = str(it, "name")
		} else {
			f.folders[parent] = append(f.folders[parent][:i:i], f.folders[parent][i+1:]...)
			if dest := str(body, "destinationDrivewsId"); dest != "" {
				f.folders[dest] = append(f.folders[dest], n)
			} else {
				reply(200, dict{"items": []any{dict{"drivewsid": n["drivewsid"], "parentId": "TRASH_ROOT", "status": "OK", "etag": n["etag"]}}})
				return
			}
		}
		reply(200, dict{"items": []any{dict{"drivewsid": n["drivewsid"], "etag": n["etag"], "status": "OK"}}})
	default:
		reply(404, dict{"error": "no route " + p})
	}
}

// Seed prepares an account that needs no code, with these top-level folders.
func (f *Fake) Seed(code string, names ...string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if code == "" {
		f.already = true
	} else {
		f.code = code
	}
	for _, n := range names {
		f.mkdir(rootID, n)
	}
}

func (f *Fake) mkdir(parent, name string) string {
	f.seq++
	id := fmt.Sprintf("FOLDER::%s::d%d", docsZone, f.seq)
	f.folders[parent] = append(f.folders[parent], dict{"drivewsid": id, "docwsid": fmt.Sprintf("d%d", f.seq), "zone": docsZone, "etag": f.nextEtag(), "name": name, "type": "FOLDER"})
	f.folders[id] = []dict{}
	return id
}

func (f *Fake) dir(path string) string {
	at := rootID
	for _, n := range strings.Split(path, "/") {
		next := ""
		for _, k := range f.folders[at] {
			if k["name"] == n && k["type"] == "FOLDER" {
				next = k["drivewsid"].(string)
			}
		}
		if next == "" {
			next = f.mkdir(at, n)
		}
		at = next
	}
	return at
}

// PutFile is another device writing dir/name.
func (f *Fake) PutFile(dir, name, data string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	at := f.dir(dir)
	f.seq++
	doc := fmt.Sprintf("doc%d", f.seq)
	f.content[doc] = []byte(data)
	f.folders[at] = append(f.folders[at], dict{"drivewsid": "FILE::" + docsZone + "::" + doc, "docwsid": doc, "zone": docsZone, "etag": f.nextEtag(),
		"name": name, "type": "FILE", "size": len(data), "dateModified": time.Now().UTC().Format(time.RFC3339)})
}

// DeleteFiles is another device deleting every file in dir whose name starts
// with prefix.
func (f *Fake) DeleteFiles(dir, prefix string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	at := f.dir(dir)
	var keep []dict
	for _, k := range f.folders[at] {
		if !strings.HasPrefix(k["name"].(string), prefix) {
			keep = append(keep, k)
		}
	}
	f.folders[at] = keep
}

// Files returns the content of every file in dir.
func (f *Fake) Files(dir string) map[string]string {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := map[string]string{}
	for _, k := range f.folders[f.dir(dir)] {
		if k["type"] == "FILE" {
			out[k["name"].(string)] = string(f.content[k["docwsid"].(string)])
		}
	}
	return out
}

// SetShaky makes the next n uploads succeed but report a gateway error.
func (f *Fake) SetShaky(n int) { f.mu.Lock(); f.shaky = n; f.mu.Unlock() }

// SetSlow makes listing a folder take a while.
func (f *Fake) SetSlow(path string, d time.Duration) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.slow.Store(f.dir(path), d)
}

// SetOffline makes every request fail with a server fault.
func (f *Fake) SetOffline(v bool) { f.mu.Lock(); f.offline = v; f.mu.Unlock() }

// Expire ends the session. With trust false the trust token is void too.
func (f *Fake) Expire(trust bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.valid, f.expired, f.trusted = false, true, trust
}

// Count returns how many requests had part in their path.
func (f *Fake) Count(part string) int { return f.count(part) }

// B returns the stored session.
func (m *MemStore) B() []byte { return m.b }
