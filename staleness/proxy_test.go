package staleness

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// fakeProxy serves the GOPROXY protocol from a map module -> versions.
// No network: httptest on the loopback.
type fakeProxy struct {
	mods    map[string][]string // escaped module path -> versions, unordered
	latest  map[string]string   // escaped module path -> @latest answer
	hits    atomic.Int64
	paths   sync.Map
	inflite atomic.Int64
	peak    atomic.Int64
	delay   time.Duration
}

func (f *fakeProxy) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.hits.Add(1)
	f.paths.Store(r.URL.Path, true)
	n := f.inflite.Add(1)
	defer f.inflite.Add(-1)
	for {
		p := f.peak.Load()
		if n <= p || f.peak.CompareAndSwap(p, n) {
			break
		}
	}
	if f.delay > 0 {
		select {
		case <-time.After(f.delay):
		case <-r.Context().Done():
			return
		}
	}
	p := strings.TrimPrefix(r.URL.Path, "/")
	switch {
	case strings.HasSuffix(p, "/@v/list"):
		m := strings.TrimSuffix(p, "/@v/list")
		v, ok := f.mods[m]
		if !ok {
			http.NotFound(w, r)
			return
		}
		w.Write([]byte(strings.Join(v, "\n") + "\n"))
	case strings.HasSuffix(p, "/@latest"):
		m := strings.TrimSuffix(p, "/@latest")
		if l, ok := f.latest[m]; ok {
			w.Write([]byte(`{"Version":"` + l + `","Time":"2026-01-01T00:00:00Z"}`))
			return
		}
		http.NotFound(w, r)
	default:
		http.Error(w, "gone", http.StatusGone)
	}
}

func newProxy(t *testing.T, f *fakeProxy) Proxy {
	t.Helper()
	s := httptest.NewServer(f)
	t.Cleanup(s.Close)
	return Proxy{Bases: []string{s.URL}, Client: s.Client()}
}

func TestLatestOrdersVersionsAndAnswersEveryModule(t *testing.T) {
	f := &fakeProxy{mods: map[string][]string{
		"example.com/a": {"v0.10.0", "v0.9.0", "v0.2.0"},
		"example.com/b": {"v1.0.0"},
	}}
	got := Latest(context.Background(), []string{"example.com/a", "example.com/b", "example.com/missing", "example.com/a"}, newProxy(t, f))
	if len(got) != 3 {
		t.Fatalf("%d answers, want one per distinct module: %v", len(got), got)
	}
	a := got["example.com/a"]
	if a.Latest != "v0.10.0" || strings.Join(a.Versions, " ") != "v0.2.0 v0.9.0 v0.10.0" || a.Err != nil {
		t.Errorf("a = %+v", a)
	}
	if m := got["example.com/missing"]; !errors.Is(m.Err, ErrNotFound) || m.Latest != "" {
		t.Errorf("an unknown module must be an error that says so, got %+v", m)
	}
	if j := Judge(Binary{ModVersion: "v0.9.0", Sum: "h1:x"}, got["example.com/missing"]); j.State != NotMeasured {
		t.Errorf("unknown module judged %v", j.State)
	}
}

func TestLatestHonoursTheProxysAtLatestAndIgnoresAnUnlistedOne(t *testing.T) {
	f := &fakeProxy{
		mods:   map[string][]string{"example.com/r": {"v1.0.0", "v1.1.0"}, "example.com/s": {"v1.0.0", "v1.1.0"}},
		latest: map[string]string{"example.com/r": "v1.0.0", "example.com/s": "v9.9.9"},
	}
	got := Latest(context.Background(), []string{"example.com/r", "example.com/s"}, newProxy(t, f))
	if got["example.com/r"].Latest != "v1.0.0" {
		t.Errorf("a retracted newest version must not be latest: %+v", got["example.com/r"])
	}
	if got["example.com/s"].Latest != "v1.1.0" {
		t.Errorf("an @latest outside the list must be ignored: %+v", got["example.com/s"])
	}
}

func TestUpperCaseModulesAreBangEscapedOnTheWire(t *testing.T) {
	f := &fakeProxy{mods: map[string][]string{"github.com/!burnt!sushi/toml": {"v1.0.0"}}}
	got := Latest(context.Background(), []string{"github.com/BurntSushi/toml"}, newProxy(t, f))
	if got["github.com/BurntSushi/toml"].Latest != "v1.0.0" {
		t.Errorf("%+v", got)
	}
	if escapePath("A/bC") != "!a/b!c" {
		t.Error("escapePath")
	}
}

func TestAHostileModulePathNeverReachesTheNetwork(t *testing.T) {
	f := &fakeProxy{}
	bad := []string{"", "command-line-arguments", "../etc/passwd", "a//b", "a/./b", "x y", "a?b=c", "a#b", "é", strings.Repeat("a", 600), "a/%2e%2e/b"}
	got := Latest(context.Background(), bad, newProxy(t, f))
	for _, m := range bad {
		if got[m].Err == nil {
			t.Errorf("%q was accepted", m)
		}
	}
	if f.hits.Load() != 0 {
		t.Errorf("%d request(s) for refused names", f.hits.Load())
	}
}

func TestConcurrencyIsCapped(t *testing.T) {
	f := &fakeProxy{mods: map[string][]string{}, delay: 20 * time.Millisecond}
	var mods []string
	for _, n := range "abcdefghijklmnop" {
		m := "example.com/" + string(n)
		f.mods[m] = []string{"v1.0.0"}
		mods = append(mods, m)
	}
	p := newProxy(t, f)
	p.Concurrency = 3
	got := Latest(context.Background(), mods, p)
	if len(got) != len(mods) {
		t.Fatalf("%d answers", len(got))
	}
	if peak := f.peak.Load(); peak > 3 || peak < 2 {
		t.Errorf("peak in flight = %d, want 2..3 (the cap is 3)", peak)
	}
}

func TestATimeoutIsAnErrorNotAnAbsence(t *testing.T) {
	f := &fakeProxy{mods: map[string][]string{"example.com/slow": {"v1.0.0"}}, delay: 2 * time.Second}
	p := newProxy(t, f)
	p.Client = &http.Client{Timeout: 50 * time.Millisecond}
	got := Latest(context.Background(), []string{"example.com/slow"}, p)
	r := got["example.com/slow"]
	if r.Err == nil || errors.Is(r.Err, ErrNotFound) {
		t.Fatalf("timeout reported as %v", r.Err)
	}
	if Judge(Binary{ModVersion: "v1.0.0", Sum: "h1:x"}, r).State != NotMeasured {
		t.Error("a timeout is not a verdict of current")
	}
}

func TestACancelledContextAnswersEveryModule(t *testing.T) {
	f := &fakeProxy{mods: map[string][]string{"example.com/x": {"v1.0.0"}}, delay: time.Second}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	got := Latest(ctx, []string{"example.com/x"}, newProxy(t, f))
	if got["example.com/x"].Err == nil {
		t.Error("cancelled but answered")
	}
}

func TestServerErrorIsNotNotFound(t *testing.T) {
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "boom", http.StatusInternalServerError)
	}))
	defer s.Close()
	r := Latest(context.Background(), []string{"example.com/x"}, Proxy{Bases: []string{s.URL}})["example.com/x"]
	if r.Err == nil || errors.Is(r.Err, ErrNotFound) || !strings.Contains(r.Err.Error(), "500") {
		t.Errorf("got %v", r.Err)
	}
}

func TestAnOversizedAnswerIsRefused(t *testing.T) {
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte(strings.Repeat("v1.0.0\n", maxBody/4)))
	}))
	defer s.Close()
	r := Latest(context.Background(), []string{"example.com/x"}, Proxy{Bases: []string{s.URL}})["example.com/x"]
	if r.Err == nil {
		t.Error("an answer over the bound was accepted")
	}
}

func TestTheNextProxyIsTriedAfterAFailure(t *testing.T) {
	dead := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { http.Error(w, "x", 502) }))
	defer dead.Close()
	f := &fakeProxy{mods: map[string][]string{"example.com/x": {"v1.2.3"}}}
	good := newProxy(t, f)
	r := Latest(context.Background(), []string{"example.com/x"}, Proxy{Bases: []string{dead.URL, good.Bases[0]}})["example.com/x"]
	if r.Latest != "v1.2.3" {
		t.Errorf("%+v", r)
	}
}

func TestOnDiskCacheSavesTheRoundTripUntilTheTTL(t *testing.T) {
	f := &fakeProxy{mods: map[string][]string{"example.com/c": {"v1.0.0", "v1.1.0"}}}
	p := newProxy(t, f)
	p.CacheDir = filepath.Join(t.TempDir(), "cache")
	now := time.Date(2026, 11, 29, 12, 0, 0, 0, time.UTC)
	p.Now = func() time.Time { return now }
	ask := func() Release { return Latest(context.Background(), []string{"example.com/c"}, p)["example.com/c"] }

	first := ask()
	n := f.hits.Load()
	if first.Latest != "v1.1.0" || n == 0 {
		t.Fatalf("first: %+v after %d hits", first, n)
	}
	now = now.Add(5*time.Hour + 59*time.Minute)
	if again := ask(); again.Latest != "v1.1.0" || f.hits.Load() != n {
		t.Errorf("inside the TTL the proxy was asked again (%d -> %d)", n, f.hits.Load())
	}
	now = now.Add(2 * time.Minute)
	ask()
	if f.hits.Load() == n {
		t.Error("past the TTL the cache was still used")
	}
	ents, _ := os.ReadDir(p.CacheDir)
	if len(ents) != 1 {
		t.Errorf("cache dir holds %d entries, want 1 (no temp litter)", len(ents))
	}
}

func TestFailuresAreNeverCachedAndACorruptCacheIsIgnored(t *testing.T) {
	f := &fakeProxy{mods: map[string][]string{}}
	p := newProxy(t, f)
	p.CacheDir = t.TempDir()
	if r := Latest(context.Background(), []string{"example.com/n"}, p)["example.com/n"]; r.Err == nil {
		t.Fatal("expected not found")
	}
	if ents, _ := os.ReadDir(p.CacheDir); len(ents) != 0 {
		t.Error("an error was cached")
	}
	f.mods["example.com/n"] = []string{"v1.0.0"}
	if err := os.WriteFile(p.cacheFile("example.com/n"), []byte("{not json"), 0o600); err != nil {
		t.Fatal(err)
	}
	if r := Latest(context.Background(), []string{"example.com/n"}, p)["example.com/n"]; r.Latest != "v1.0.0" {
		t.Errorf("a corrupt cache entry broke the answer: %+v", r)
	}
	// A cache entry dated in the future is not trusted either.
	p.Now = func() time.Time { return time.Now().Add(-48 * time.Hour) }
	p.store("example.com/n", Release{Latest: "v9.0.0", Versions: []string{"v9.0.0"}})
	p.Now = time.Now
	if r := Latest(context.Background(), []string{"example.com/n"}, p)["example.com/n"]; r.Latest != "v1.0.0" {
		t.Errorf("a future-dated cache entry was trusted: %+v", r)
	}
}

func TestGOPROXYParsing(t *testing.T) {
	got := basesFromGOPROXY("https://a.example/,direct|http://b.example,off,file:///x")
	if strings.Join(got, " ") != "https://a.example http://b.example" {
		t.Errorf("%v", got)
	}
	if len(basesFromGOPROXY("direct")) != 0 || len(basesFromGOPROXY("")) != 0 {
		t.Error("direct names no proxy")
	}
}

func TestEnvBases(t *testing.T) {
	if got := envBases(""); len(got) != 1 || got[0] != "https://proxy.golang.org" {
		t.Errorf("unset: %v", got)
	}
	for _, v := range []string{"direct", "off", "file:///x"} {
		if got := envBases(v); len(got) != 0 {
			t.Errorf("%q: %v", v, got)
		}
	}
	if got := envBases("https://p.example"); len(got) != 1 {
		t.Errorf("%v", got)
	}
}

func TestADuplicatedModuleIsAskedOnce(t *testing.T) {
	f := &fakeProxy{mods: map[string][]string{"example.com/d": {"v1.0.0"}}}
	Latest(context.Background(), []string{"example.com/d", "example.com/d", "example.com/d"}, newProxy(t, f))
	if n := f.hits.Load(); n != 2 { // @v/list and @latest, once
		t.Errorf("%d requests, want 2", n)
	}
}

func TestAnUnusableBaseURLIsAnError(t *testing.T) {
	r := Latest(context.Background(), []string{"example.com/x"}, Proxy{Bases: []string{"http://[::1"}})["example.com/x"]
	if r.Err == nil {
		t.Error("a malformed base was accepted")
	}
}

func TestATruncatedBodyIsAnError(t *testing.T) {
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Length", "100")
		w.Write([]byte("v1.0.0\n"))
		w.(http.Flusher).Flush() // status and a partial body are on the wire
		panic(http.ErrAbortHandler)
	}))
	defer s.Close()
	r := Latest(context.Background(), []string{"example.com/x"}, Proxy{Bases: []string{s.URL}})["example.com/x"]
	if r.Err == nil || r.Latest != "" {
		t.Errorf("a cut-off answer was used: %+v", r)
	}
}

func TestNoCacheDirMeansNothingIsWrittenAnywhere(t *testing.T) {
	cwd := t.TempDir()
	t.Chdir(cwd)
	f := &fakeProxy{mods: map[string][]string{"example.com/w": {"v1.0.0"}}}
	p := newProxy(t, f)
	// A fresh, valid entry planted where an empty CacheDir would resolve to.
	plant := p
	plant.Now = func() time.Time { return time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC) }
	entry := `{"Fetched":"2026-01-01T00:00:00Z","Latest":"v7.0.0","Versions":["v7.0.0"]}`
	planted := filepath.Base(plant.cacheFile("example.com/w"))
	if err := os.WriteFile(planted, []byte(entry), 0o600); err != nil {
		t.Fatal(err)
	}
	r := Latest(context.Background(), []string{"example.com/w"}, plant)["example.com/w"]
	if r.Latest != "v1.0.0" || f.hits.Load() == 0 {
		t.Errorf("an entry in the working directory was read as a cache: %+v", r)
	}
	if ents, _ := os.ReadDir(cwd); len(ents) != 1 || ents[0].Name() != planted {
		t.Errorf("wrote into the working directory: %v", ents)
	}
}

func TestZeroConcurrencyMeansTheDefaultAndNotADeadlock(t *testing.T) {
	f := &fakeProxy{mods: map[string][]string{}, delay: 20 * time.Millisecond}
	var mods []string
	for _, n := range "abcdefghijklmnop" {
		m := "example.com/" + string(n)
		f.mods[m] = []string{"v1.0.0"}
		mods = append(mods, m)
	}
	p := newProxy(t, f)
	p.Concurrency = 0
	got := Latest(context.Background(), mods, p)
	if len(got) != len(mods) {
		t.Fatalf("%d answers", len(got))
	}
	if peak := f.peak.Load(); peak < 2 || peak > defaultConcurrency {
		t.Errorf("peak in flight = %d, want 2..%d (zero means the default)", peak, defaultConcurrency)
	}
}

func TestAnUnwritableCacheDoesNotStopTheAnswer(t *testing.T) {
	if os.Geteuid() == 0 || runtime.GOOS == "windows" {
		t.Skip("root writes anywhere, and windows ignores permission bits")
	}
	f := &fakeProxy{mods: map[string][]string{"example.com/u": {"v1.0.0"}}}
	p := newProxy(t, f)
	p.CacheDir = t.TempDir()
	if err := os.Chmod(p.CacheDir, 0o500); err != nil {
		t.Fatal(err)
	}
	defer os.Chmod(p.CacheDir, 0o700)
	if r := Latest(context.Background(), []string{"example.com/u"}, p)["example.com/u"]; r.Latest != "v1.0.0" || r.Err != nil {
		t.Errorf("%+v", r)
	}
	if ents, _ := os.ReadDir(p.CacheDir); len(ents) != 0 {
		t.Errorf("wrote into a read-only directory: %v", ents)
	}
}

func TestAnOversizedCacheFileIsIgnored(t *testing.T) {
	f := &fakeProxy{mods: map[string][]string{"example.com/o": {"v1.0.0"}}}
	p := newProxy(t, f)
	p.CacheDir = t.TempDir()
	p.Now = func() time.Time { return time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC) }
	entry := `{"Fetched":"2026-01-01T00:00:00Z","Latest":"v7.0.0","Versions":["v7.0.0"]}` + strings.Repeat(" ", maxBody)
	if err := os.WriteFile(p.cacheFile("example.com/o"), []byte(entry), 0o600); err != nil {
		t.Fatal(err)
	}
	if r := Latest(context.Background(), []string{"example.com/o"}, p)["example.com/o"]; r.Latest != "v1.0.0" {
		t.Errorf("an oversized cache file was trusted: %+v", r)
	}
}

func TestEnvironmentSelectsTheProxyAndDirectMeansNotMeasured(t *testing.T) {
	f := &fakeProxy{mods: map[string][]string{"example.com/e": {"v1.0.0"}}}
	s := newProxy(t, f)
	t.Setenv("GOPROXY", s.Bases[0])
	if r := Latest(context.Background(), []string{"example.com/e"}, Proxy{Client: s.Client})["example.com/e"]; r.Latest != "v1.0.0" {
		t.Errorf("GOPROXY not honoured: %+v", r)
	}
	t.Setenv("GOPROXY", "direct")
	r := Latest(context.Background(), []string{"example.com/e"}, Proxy{})["example.com/e"]
	if r.Err == nil {
		t.Error("GOPROXY=direct must not fall through to a VCS host or to the default proxy")
	}
}

func TestProxyFromEnvPutsTheCacheUnderTheUserCache(t *testing.T) {
	p := ProxyFromEnv()
	if d, err := os.UserCacheDir(); err == nil && p.CacheDir != filepath.Join(d, "staletools") {
		t.Errorf("CacheDir = %q", p.CacheDir)
	}
}
