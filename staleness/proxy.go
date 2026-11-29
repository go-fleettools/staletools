package staleness

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

// DefaultTTL is how long a module's answer is reused from the on-disk cache:
// at most one proxy round trip per module per six hours.
const DefaultTTL = 6 * time.Hour

const (
	defaultConcurrency = 4
	maxBody            = 4 << 20 // a version list larger than this is not one
)

// ErrNotFound means the proxy does not know the module (404 or 410).
var ErrNotFound = errors.New("module unknown to the proxy")

// Proxy configures [Latest]. The zero value works: GOPROXY from the
// environment, no cache, four requests at a time, ten seconds each.
type Proxy struct {
	// Bases are the proxy base URLs, tried in order. Empty means GOPROXY, then
	// https://proxy.golang.org. Entries that are not http(s) URLs ("direct",
	// "off", file://) are skipped: this package never contacts a VCS host.
	Bases []string
	// Client defaults to one with a 10 s timeout.
	Client *http.Client
	// CacheDir, when set, holds one small file per module and base. Cache
	// failures are never fatal.
	CacheDir string
	// TTL defaults to [DefaultTTL].
	TTL time.Duration
	// Concurrency caps in-flight requests; default 4.
	Concurrency int
	// Now is the clock, for tests.
	Now func() time.Time
}

// ProxyFromEnv reads GOPROXY and puts the cache under os.UserCacheDir.
func ProxyFromEnv() Proxy {
	p := Proxy{Bases: envBases(os.Getenv("GOPROXY"))}
	if d, err := os.UserCacheDir(); err == nil {
		p.CacheDir = filepath.Join(d, "staletools")
	}
	return p
}

// envBases is the GOPROXY value as bases: unset means the default proxy; a
// value naming no http(s) proxy ("direct", "off") means none, which is "not
// measured" and never a fall-back to a host the user did not choose.
func envBases(env string) []string {
	if env == "" {
		return []string{"https://proxy.golang.org"}
	}
	return basesFromGOPROXY(env)
}

func basesFromGOPROXY(env string) []string {
	var out []string
	for _, e := range strings.FieldsFunc(env, func(r rune) bool { return r == ',' || r == '|' }) {
		if strings.HasPrefix(e, "http://") || strings.HasPrefix(e, "https://") {
			out = append(out, strings.TrimRight(e, "/"))
		}
	}
	return out
}

// Latest asks the Go module proxy for every module, concurrently up to the
// cap, and returns one Release per module (an unanswerable one carries Err;
// nothing is dropped). It speaks the GOPROXY protocol
// (https://go.dev/ref/mod#goproxy-protocol): `$base/$module/@v/list` for the
// versions and `$base/$module/@latest` for what `@latest` installs, which
// honours retractions.
func Latest(ctx context.Context, modules []string, p Proxy) map[string]Release {
	if len(p.Bases) == 0 {
		p.Bases = envBases(os.Getenv("GOPROXY"))
	}
	if p.Client == nil {
		p.Client = &http.Client{Timeout: 10 * time.Second}
	}
	if p.TTL <= 0 {
		p.TTL = DefaultTTL
	}
	if p.Concurrency <= 0 {
		p.Concurrency = defaultConcurrency
	}
	if p.Now == nil {
		p.Now = time.Now
	}
	out := make(map[string]Release, len(modules))
	var mu sync.Mutex
	sem := make(chan struct{}, max(p.Concurrency, 1)) // never 0: that would wait forever
	var wg sync.WaitGroup
	seen := map[string]bool{}
	for _, m := range modules {
		if seen[m] {
			continue
		}
		seen[m] = true
		wg.Add(1)
		go func() {
			defer wg.Done()
			sem <- struct{}{}
			defer func() { <-sem }()
			r := p.one(ctx, m)
			mu.Lock()
			out[m] = r
			mu.Unlock()
		}()
	}
	wg.Wait()
	return out
}

func (p Proxy) one(ctx context.Context, mod string) Release {
	if err := checkModulePath(mod); err != nil {
		return Release{Mod: mod, Err: err}
	}
	if len(p.Bases) == 0 {
		return Release{Mod: mod, Err: errors.New("no usable proxy: GOPROXY names no http(s) proxy")}
	}
	useCache := p.CacheDir != ""
	if useCache {
		if r, ok := p.cached(mod); ok {
			return r
		}
	}
	var lastErr error
	for _, base := range p.Bases {
		r, err := p.fetch(ctx, base, mod)
		if err == nil {
			if useCache {
				p.store(mod, r)
			}
			return r
		}
		lastErr = err
		// GOPROXY's comma means "next only on 404/410"; the pipe means any
		// error. Trying the next base on any error is the pipe's reading and
		// never wrong here: it only ever reads.
	}
	return Release{Mod: mod, Err: lastErr}
}

func (p Proxy) fetch(ctx context.Context, base, mod string) (Release, error) {
	esc := escapePath(mod)
	body, err := p.get(ctx, base+"/"+esc+"/@v/list")
	if err != nil {
		return Release{}, fmt.Errorf("cannot ask the proxy about %s: %w", mod, err)
	}
	r := Release{Mod: mod}
	for _, l := range strings.Fields(string(body)) {
		if _, ok := parseSemver(l); ok {
			r.Versions = append(r.Versions, l)
		}
	}
	sortVersions(r.Versions)
	if n := len(r.Versions); n > 0 {
		r.Latest = r.Versions[n-1]
		if lb, err := p.get(ctx, base+"/"+esc+"/@latest"); err == nil {
			var info struct{ Version string }
			if json.Unmarshal(lb, &info) == nil && r.Has(info.Version) >= 0 {
				r.Latest = info.Version
			}
		}
	}
	return r, nil
}

func (p Proxy) get(ctx context.Context, u string) ([]byte, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return nil, err
	}
	resp, err := p.Client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	switch {
	case resp.StatusCode == http.StatusNotFound || resp.StatusCode == http.StatusGone:
		return nil, ErrNotFound
	case resp.StatusCode != http.StatusOK:
		return nil, fmt.Errorf("proxy answered %s", resp.Status)
	}
	b, err := io.ReadAll(io.LimitReader(resp.Body, maxBody+1))
	if err != nil {
		return nil, err
	}
	if len(b) > maxBody {
		return nil, errors.New("proxy answer too large")
	}
	return b, nil
}

// checkModulePath refuses anything that could not be a module path: the name
// comes from a binary and ends up in a URL.
func checkModulePath(m string) error {
	if m == "" || m == "command-line-arguments" || len(m) > 512 {
		return errors.New("not a module path")
	}
	for _, seg := range strings.Split(m, "/") {
		if seg == "" || seg == "." || seg == ".." {
			return errors.New("not a module path: " + url.PathEscape(m))
		}
	}
	for _, r := range m {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9',
			r == '-', r == '.', r == '_', r == '~', r == '/':
		default:
			return errors.New("not a module path: " + url.PathEscape(m))
		}
	}
	return nil
}

// escapePath is the proxy protocol's case encoding: each upper-case letter
// becomes "!" and its lower-case form.
func escapePath(m string) string {
	var b strings.Builder
	for _, r := range m {
		if r >= 'A' && r <= 'Z' {
			b.WriteByte('!')
			r += 'a' - 'A'
		}
		b.WriteRune(r)
	}
	return b.String()
}

type cacheEntry struct {
	Fetched  time.Time
	Latest   string
	Versions []string
}

// cacheFile is only called with a CacheDir set (see one).
func (p Proxy) cacheFile(mod string) string {
	h := sha256.Sum256([]byte(strings.Join(p.Bases, ",") + "\x00" + mod))
	return filepath.Join(p.CacheDir, hex.EncodeToString(h[:16])+".json")
}

func (p Proxy) cached(mod string) (Release, bool) {
	b, err := os.ReadFile(p.cacheFile(mod))
	if err != nil || len(b) > maxBody {
		return Release{}, false
	}
	var e cacheEntry
	if json.Unmarshal(b, &e) != nil || p.Now().Sub(e.Fetched) >= p.TTL || e.Fetched.After(p.Now().Add(time.Minute)) {
		return Release{}, false
	}
	return Release{Mod: mod, Latest: e.Latest, Versions: e.Versions}, true
}

func (p Proxy) store(mod string, r Release) {
	// Marshal of this struct cannot fail: strings, a time and a slice of strings.
	b, _ := json.Marshal(cacheEntry{Fetched: p.Now(), Latest: r.Latest, Versions: r.Versions})
	var tmp *os.File
	err := os.MkdirAll(p.CacheDir, 0o700)
	if err == nil {
		tmp, err = os.CreateTemp(p.CacheDir, "tmp-*")
	}
	if err != nil {
		return
	}
	_, werr := tmp.Write(b)
	cerr := tmp.Close()
	if werr != nil || cerr != nil || os.Rename(tmp.Name(), p.cacheFile(mod)) != nil {
		os.Remove(tmp.Name())
	}
}
