package apple

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"mime"
	"net"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"sync"
	"time"
)

// SessionStore keeps the session tokens and cookies between runs. They are
// credentials: whoever holds them can use the account without the password.
type SessionStore interface {
	Load() ([]byte, error) // nil, nil when there is none
	Save([]byte) error
	Clear() error
}

const userAgent = "Mozilla/5.0 (Macintosh; Intel Mac OS X 10_15_7) " +
	"AppleWebKit/605.1.15 (KHTML, like Gecko) Version/18.3.1 Safari/605.1.15"

// Response headers in which Apple hands back session state.
var headerData = map[string]string{
	"X-Apple-Id-Account-Country":   "account_country",
	"X-Apple-Id-Session-Id":        "session_id",
	"X-Apple-Auth-Attributes":      "auth_attributes",
	"X-Apple-Session-Token":        "session_token",
	"X-Apple-Twosv-Trust-Token":    "trust_token",
	"X-Apple-Twosv-Trust-Eligible": "trust_eligible",
	"X-Apple-Oauth-Grant-Code":     "grant_code",
	"X-Apple-I-Rscd":               "apple_rscd",
	"X-Apple-I-Ercd":               "apple_ercd",
	"Scnt":                         "scnt",
}

const (
	stallTimeout = 60 * time.Second // one silent stretch, not a whole transfer
	maxBody      = 64 << 20         // API answers only; file content is streamed
)

type persisted struct {
	Version int               `json:"version"`
	Account string            `json:"accountName"`
	Data    map[string]string `json:"data"`
	Cookies []cookie          `json:"cookies"`
}

type session struct {
	account string
	home    string
	http    *http.Client
	store   SessionStore
	allow   func(*url.URL) bool

	mu    sync.Mutex
	data  map[string]string
	jar   cookieJar
	saved []byte
}

// allowApple limits every request, including redirects and URLs taken from
// Apple's answers, to Apple's own hosts over TLS.
func allowApple(u *url.URL) bool {
	if u.Scheme != "https" || u.User != nil {
		return false
	}
	h := strings.TrimSuffix(strings.ToLower(u.Hostname()), ".cn")
	for _, d := range []string{"apple.com", "icloud.com", "icloud-content.com"} {
		if domainMatch(h, d) {
			return true
		}
	}
	return false
}

func newHTTP() *http.Client {
	d := &net.Dialer{Timeout: 10 * time.Second, KeepAlive: 30 * time.Second}
	return &http.Client{
		Transport: &http.Transport{
			Proxy:                 http.ProxyFromEnvironment,
			DialContext:           d.DialContext,
			TLSHandshakeTimeout:   10 * time.Second,
			ResponseHeaderTimeout: stallTimeout,
			MaxIdleConnsPerHost:   8,                // as many as are listed at once
			IdleConnTimeout:       30 * time.Second, // drop connections between checks
			// HTTP/1.1 only, like the client Apple is known to accept.
			Protocols: func() *http.Protocols { p := new(http.Protocols); p.SetHTTP1(true); return p }(),
		},
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
}

func openSession(account, home string, store SessionStore) (*session, error) {
	s := &session{account: account, home: home, http: newHTTP(), store: store, allow: allowApple, data: map[string]string{}}
	s.jar.now = time.Now
	raw, err := store.Load()
	if err != nil {
		return nil, fmt.Errorf("could not read the saved session: %w", err)
	}
	var p persisted
	if raw != nil && json.Unmarshal(raw, &p) == nil && p.Version == 1 && p.Account == account {
		if p.Data != nil {
			s.data = p.Data
		}
		s.jar.cookies = p.Cookies
		s.saved = raw
	}
	return s, nil
}

// flush saves the session if it changed.
func (s *session) flush() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	raw, err := json.Marshal(persisted{1, s.account, s.data, s.jar.cookies})
	if err != nil || bytes.Equal(raw, s.saved) {
		return err
	}
	if err := s.store.Save(raw); err != nil {
		return fmt.Errorf("could not save the session: %w", err)
	}
	s.saved = raw
	return nil
}

func (s *session) clear() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.data, s.jar.cookies, s.saved = map[string]string{}, nil, nil
	return s.store.Clear()
}

func (s *session) get(key string) string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.data[key]
}

func (s *session) set(key, v string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.data[key] = v
}

func (s *session) cookie(name string) string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.jar.get(name)
}

type request struct {
	params  map[string]string
	headers map[string]string
	json    any
	body    io.Reader // streamed; sent once, so never redirected or retried
	size    int64
}

type response struct {
	status int
	header http.Header
	body   []byte
}

func (r *response) isJSON() bool {
	t, _, _ := mime.ParseMediaType(r.header.Get("Content-Type"))
	return t == "application/json" || t == "text/json"
}

func (r *response) dict() dict {
	var d dict
	if decodeJSON(r.body, &d) != nil {
		return nil
	}
	return d
}

// stallGuard cancels a request whose body makes no progress for stallTimeout.
type stallGuard struct {
	io.Reader
	t *time.Timer
}

func (g *stallGuard) Read(p []byte) (int, error) {
	n, err := g.Reader.Read(p)
	g.t.Reset(stallTimeout)
	return n, err
}

type closer struct {
	io.Reader
	close func()
}

func (c *closer) Close() error { c.close(); return nil }

// open sends a request and returns the response with its body unread.
func (s *session) open(ctx context.Context, method, rawURL string, r request) (*http.Response, error) {
	u, err := url.Parse(rawURL)
	if err != nil {
		return nil, err
	}
	if len(r.params) > 0 {
		q := u.Query()
		for k, v := range r.params {
			q.Set(k, v)
		}
		u.RawQuery = q.Encode()
	}
	var payload []byte
	headers := map[string]string{
		"User-Agent": userAgent, "Accept": "*/*", "Origin": s.home, "Referer": s.home + "/",
	}
	if r.json != nil {
		if payload, err = pythonJSON(r.json); err != nil {
			return nil, err
		}
		headers["Content-Type"] = "application/json"
	}
	maps.Copy(headers, r.headers)
	if headers["Content-Type"] == "" {
		delete(headers, "Content-Type")
	}

	for hop := 0; ; hop++ {
		if !s.allow(u) {
			return nil, fmt.Errorf("refused to contact %s: not an Apple address", u.Host)
		}
		hctx, cancel := context.WithCancel(ctx)
		var body io.Reader
		size := int64(0)
		var guard *time.Timer
		if payload != nil {
			body, size = bytes.NewReader(payload), int64(len(payload))
		} else if r.body != nil {
			guard = time.AfterFunc(stallTimeout, cancel)
			body, size = &stallGuard{r.body, guard}, r.size
		}
		req, err := http.NewRequestWithContext(hctx, method, u.String(), body)
		if err != nil {
			cancel()
			return nil, err
		}
		req.ContentLength = size
		if size == 0 {
			req.Body = http.NoBody
		}
		for k, v := range headers {
			req.Header[k] = []string{v} // Apple's exact spelling, not Go's canonical one
		}
		s.mu.Lock()
		c := s.jar.header(u)
		s.mu.Unlock()
		if c != "" {
			req.Header.Set("Cookie", c)
		}
		res, err := s.http.Do(req)
		if guard != nil {
			guard.Stop()
		}
		if err != nil {
			cancel()
			var ue *url.Error
			if errors.As(err, &ue) { // its text would carry the URL, with tokens in it
				err = ue.Err
			}
			return nil, fmt.Errorf("request to %s failed: %w", u.Hostname(), err)
		}
		s.absorb(u, res)
		inner := res.Body
		t := time.AfterFunc(stallTimeout, cancel)
		res.Body = &closer{&stallGuard{inner, t}, func() { t.Stop(); inner.Close(); cancel() }}

		loc := res.Header.Get("Location")
		if loc == "" || !slices.Contains([]int{301, 302, 303, 307, 308}, res.StatusCode) {
			return res, nil
		}
		res.Body.Close()
		if hop >= 5 || r.body != nil {
			return nil, fmt.Errorf("unexpected redirect from %s", u.Hostname())
		}
		if u, err = u.Parse(loc); err != nil {
			return nil, err
		}
		if res.StatusCode <= 303 && method != "GET" {
			method, payload = "GET", nil
			delete(headers, "Content-Type")
		}
	}
}

func (s *session) absorb(u *url.URL, res *http.Response) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.jar.set(u, res.Cookies())
	for h, key := range headerData {
		if v := res.Header.Get(h); v != "" {
			s.data[key] = v
		}
	}
}

// raw is a request with no status handling.
func (s *session) raw(ctx context.Context, method, u string, r request) (*response, error) {
	res, err := s.open(ctx, method, u, r)
	if err != nil {
		return nil, err
	}
	defer res.Body.Close()
	body, err := io.ReadAll(io.LimitReader(res.Body, maxBody+1))
	if err != nil {
		return nil, fmt.Errorf("reading the answer from iCloud failed: %w", err)
	}
	if len(body) > maxBody {
		return nil, errors.New("the answer from iCloud is too large")
	}
	return &response{res.StatusCode, res.Header, body}, nil
}

// do is a request whose failures, including error payloads in a 200, are errors.
func (s *session) do(ctx context.Context, method, u string, r request) (*response, error) {
	res, err := s.raw(ctx, method, u, r)
	if err != nil {
		return nil, err
	}
	return res, statusError(res)
}

func statusError(res *response) error {
	var d dict
	if res.isJSON() {
		d = res.dict()
	}
	if res.status == 409 && str(d, "authType") == "hsa2" {
		return ErrTwoFactor
	}
	if res.status == 421 || res.status == 450 {
		return fmt.Errorf("%w (HTTP %d)", ErrAuthRequired, res.status)
	}
	reason, code := errorReason(d)
	if res.status >= 200 && res.status < 300 {
		if reason == "" {
			return nil
		}
	} else if reason == "" {
		reason = http.StatusText(res.status)
	}
	switch code {
	case "ZONE_NOT_FOUND", "AUTHENTICATION_FAILED":
		reason = "iCloud Drive is not set up for this account; sign in at icloud.com once"
	case "ACCESS_DENIED":
		reason += "; iCloud may be limiting requests, so wait a few minutes"
	}
	return &APIError{res.status, code, reason}
}

func errorReason(d dict) (reason, code string) {
	// idmsa reports serviceErrors: [{code, message}].
	if se := list(d, "serviceErrors"); len(se) > 0 && (str(se[0], "message") != "" || str(se[0], "code") != "") {
		reason = str(se[0], "message")
		if reason == "" {
			reason = "Apple reported an error"
		}
		return reason, str(se[0], "code")
	}
	for _, k := range []string{"errorMessage", "reason", "errorReason", "error"} {
		switch v := d[k].(type) {
		case nil:
			continue
		case string:
			if v == "" {
				continue
			}
			reason = v
		case bool:
			if !v {
				continue
			}
			reason = "unknown reason"
		case json.Number:
			if v == "0" {
				continue
			}
			reason = "unknown reason"
		default:
			reason = "unknown reason"
		}
		code = str(d, "errorCode")
		if code == "" {
			code = str(d, "serverErrorCode")
		}
		return reason, code
	}
	return "", ""
}
