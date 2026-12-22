package apple

import (
	"net/http"
	"net/url"
	"sort"
	"strings"
	"time"
)

// cookie is the persisted form. net/http/cookiejar cannot be serialized.
type cookie struct {
	Name     string `json:"name"`
	Value    string `json:"value"`
	Domain   string `json:"domain"`
	HostOnly bool   `json:"hostOnly"`
	Path     string `json:"path"`
	Secure   bool   `json:"secure"`
	Expires  int64  `json:"expires"` // unix ms, 0 for a session cookie
}

type cookieJar struct {
	cookies []cookie
	now     func() time.Time
}

func domainMatch(host, domain string) bool {
	return host == domain || strings.HasSuffix(host, "."+domain)
}

func (j *cookieJar) set(u *url.URL, cs []*http.Cookie) {
	host := strings.ToLower(u.Hostname())
	now := j.now()
	for _, c := range cs {
		n := cookie{Name: c.Name, Value: c.Value, Domain: host, HostOnly: true, Path: c.Path, Secure: c.Secure}
		if c.Quoted {
			n.Value = `"` + c.Value + `"`
		}
		if d := strings.ToLower(strings.TrimPrefix(c.Domain, ".")); d != "" {
			if !domainMatch(host, d) || !strings.Contains(d, ".") {
				continue // a host may not set cookies for another
			}
			n.Domain, n.HostOnly = d, false
		}
		if !strings.HasPrefix(n.Path, "/") {
			n.Path = "/"
			if i := strings.LastIndex(u.Path, "/"); i > 0 {
				n.Path = u.Path[:i]
			}
		}
		expired := false
		switch {
		case c.MaxAge < 0:
			expired = true
		case c.MaxAge > 0:
			n.Expires = now.Add(time.Duration(c.MaxAge) * time.Second).UnixMilli()
		case !c.Expires.IsZero():
			n.Expires = c.Expires.UnixMilli()
			expired = !c.Expires.After(now)
		}
		kept := j.cookies[:0]
		for _, o := range j.cookies {
			if o.Name != n.Name || o.Domain != n.Domain || o.Path != n.Path {
				kept = append(kept, o)
			}
		}
		j.cookies = kept
		if !expired {
			j.cookies = append(j.cookies, n)
		}
	}
}

func (c cookie) live(now time.Time) bool { return c.Expires == 0 || c.Expires > now.UnixMilli() }

func (j *cookieJar) header(u *url.URL) string {
	host, path, now := strings.ToLower(u.Hostname()), u.Path, j.now()
	if path == "" {
		path = "/"
	}
	var match []cookie
	for _, c := range j.cookies {
		hostOK := host == c.Domain || !c.HostOnly && domainMatch(host, c.Domain)
		pathOK := path == c.Path || strings.HasPrefix(path, c.Path) &&
			(strings.HasSuffix(c.Path, "/") || path[len(c.Path)] == '/')
		if hostOK && pathOK && c.live(now) && (!c.Secure || u.Scheme == "https") {
			match = append(match, c)
		}
	}
	sort.SliceStable(match, func(a, b int) bool { return len(match[a].Path) > len(match[b].Path) })
	parts := make([]string, len(match))
	for i, c := range match {
		parts[i] = c.Name + "=" + c.Value
	}
	return strings.Join(parts, "; ")
}

func (j *cookieJar) get(name string) string {
	for _, c := range j.cookies {
		if c.Name == name && c.live(j.now()) {
			return c.Value
		}
	}
	return ""
}
