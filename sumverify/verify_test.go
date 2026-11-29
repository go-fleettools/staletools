package sumverify

import (
	"crypto/rand"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime/debug"
	"strings"
	"sync/atomic"
	"testing"

	"golang.org/x/mod/sumdb"
	"golang.org/x/mod/sumdb/note"
)

const (
	hGood  = "h1:GOODGOODGOODGOODGOODGOODGOODGOODGOODGOODGOO="
	hOther = "h1:EVILEVILEVILEVILEVILEVILEVILEVILEVILEVILEVI="
)

// fakeDB is a real signed checksum database (x/mod/sumdb.TestServer behind
// httptest) with a test key: the production code path, nothing mocked.
type fakeDB struct {
	srv   *httptest.Server
	ops   *Ops
	known map[string]string // "path version" -> zip h1
	fail  map[string]bool   // "path version" -> answer 500
	hits  atomic.Int32
}

func newFakeDB(t *testing.T) *fakeDB {
	t.Helper()
	skey, vkey, err := note.GenerateKey(rand.Reader, "test.example")
	if err != nil {
		t.Fatal(err)
	}
	db := &fakeDB{known: map[string]string{}, fail: map[string]bool{}}
	ts := sumdb.NewTestServer(skey, func(path, vers string) ([]byte, error) {
		k := path + " " + vers
		if db.fail[k] {
			return nil, errors.New("backend down")
		}
		h, ok := db.known[k]
		if !ok {
			return nil, os.ErrNotExist
		}
		return []byte(path + " " + vers + " " + h + "\n" + path + " " + vers + "/go.mod h1:MODMODMODMODMODMODMODMODMODMODMODMODMODMOD=\n"), nil
	})
	h := sumdb.NewServer(ts)
	db.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		db.hits.Add(1)
		h.ServeHTTP(w, r)
	}))
	t.Cleanup(db.srv.Close)
	db.ops = &Ops{Base: db.srv.URL, Key: vkey, Dir: t.TempDir(), HTTP: db.srv.Client()}
	return db
}

func (db *fakeDB) verifier(t *testing.T, bi *debug.BuildInfo) *Verifier {
	return &Verifier{
		Source:   NewDBSource(db.ops),
		CacheDir: t.TempDir(),
		Info:     func(io.ReaderAt) (*debug.BuildInfo, error) { return bi, nil },
	}
}

func fakeFile(t *testing.T, content string) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "tool")
	if err := os.WriteFile(p, []byte(content), 0o755); err != nil {
		t.Fatal(err)
	}
	return p
}

func info(main, dep string, depSum string) *debug.BuildInfo {
	return &debug.BuildInfo{
		Main: debug.Module{Path: "example.com/tool", Version: main, Sum: hGood},
		Deps: []*debug.Module{{Path: "example.com/dep", Version: dep, Sum: depSum}},
	}
}

func TestVerdicts(t *testing.T) {
	db := newFakeDB(t)
	db.known["example.com/tool v1.0.0"] = hGood
	db.known["example.com/dep v1.2.3"] = hGood
	db.fail["example.com/dep v9.9.9"] = true

	cases := []struct {
		name        string
		bi          *debug.BuildInfo
		want        Verdict
		unreachable bool
	}{
		{"verified", info("v1.0.0", "v1.2.3", hGood), Verified, false},
		{"tampered dep hash", info("v1.0.0", "v1.2.3", hOther), Mismatch, false},
		{"dep not yet published (404)", info("v1.0.0", "v1.2.4", hGood), Unverified, false},
		{"database errors (500)", info("v1.0.0", "v9.9.9", hGood), Unverified, true},
		{"dep without a recorded hash", info("v1.0.0", "v1.2.3", ""), Unverified, false},
		{"replaced by a local path", &debug.BuildInfo{
			Main: debug.Module{Path: "example.com/tool", Version: "v1.0.0", Sum: hGood},
			Deps: []*debug.Module{{Path: "example.com/dep", Version: "v1.2.3", Sum: hGood,
				Replace: &debug.Module{Path: "../dep"}}}}, Unverified, false},
		{"devel main", info("(devel)", "v1.2.3", hGood), NoSum, false},
		{"empty main version", info("", "v1.2.3", hGood), NoSum, false},
		{"pseudo-version main without a sum (local build)", &debug.BuildInfo{
			Main: debug.Module{Path: "example.com/tool", Version: "v0.0.0-20261107192201-b7027fa1ea1e+dirty"},
			Deps: []*debug.Module{{Path: "example.com/dep", Version: "v1.2.3", Sum: hGood}}}, NoSum, false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			v := db.verifier(t, c.bi)
			r, err := v.Verify(fakeFile(t, c.name))
			if err != nil {
				t.Fatal(err)
			}
			if r.Verdict != c.want {
				t.Fatalf("verdict %s (%s, bad %v), want %s", r.Verdict, r.Detail, r.Bad, c.want)
			}
			if r.Unreachable != c.unreachable {
				t.Fatalf("Unreachable = %v, want %v (%s)", r.Unreachable, c.unreachable, r.Detail)
			}
		})
	}
}

// A mismatch must name the module, and an unverified binary must not be cached.
func TestMismatchNamedAndUnverifiedNotCached(t *testing.T) {
	db := newFakeDB(t)
	db.known["example.com/tool v1.0.0"] = hGood
	db.known["example.com/dep v1.2.3"] = hGood
	v := db.verifier(t, info("v1.0.0", "v1.2.3", hOther))
	p := fakeFile(t, "x")
	r, _ := v.Verify(p)
	if r.Verdict != Mismatch || len(r.Bad) != 1 || r.Bad[0] != "example.com/dep@v1.2.3" {
		t.Fatalf("%+v", r)
	}
	if _, err := os.Stat(filepath.Join(v.CacheDir, "verified", r.SHA)); err == nil {
		t.Fatal("a MISMATCH was cached")
	}
}

// Only VERIFIED is cached, keyed by content: the second run asks nobody, and
// changing one byte of the file asks again.
func TestVerifiedCachedByContent(t *testing.T) {
	db := newFakeDB(t)
	db.known["example.com/tool v1.0.0"] = hGood
	db.known["example.com/dep v1.2.3"] = hGood
	v := db.verifier(t, info("v1.0.0", "v1.2.3", hGood))
	p := fakeFile(t, "one")
	if r, _ := v.Verify(p); r.Verdict != Verified || r.Cached {
		t.Fatalf("first: %+v", r)
	}
	before := db.hits.Load()
	if r, _ := v.Verify(p); r.Verdict != Verified || !r.Cached {
		t.Fatalf("second: %+v", r)
	}
	if db.hits.Load() != before {
		t.Fatal("cache hit still went to the network")
	}
	// Another content, whose build info is a tampered one: must not inherit.
	v.Info = func(io.ReaderAt) (*debug.BuildInfo, error) { return info("v1.0.0", "v1.2.3", hOther), nil }
	if err := os.WriteFile(p, []byte("two"), 0o755); err != nil {
		t.Fatal(err)
	}
	if r, _ := v.Verify(p); r.Verdict != Mismatch {
		t.Fatalf("changed content inherited a verdict: %+v", r)
	}
}

// A database that cannot be reached is never VERIFIED.
func TestUnreachableIsUnverified(t *testing.T) {
	db := newFakeDB(t)
	db.srv.Close()
	v := db.verifier(t, info("v1.0.0", "v1.2.3", hGood))
	r, _ := v.Verify(fakeFile(t, "x"))
	if r.Verdict != Unverified || !r.Unreachable {
		t.Fatalf("%+v", r)
	}
}

// A database signed with a key we do not trust must not verify anything: the
// tlog check, not the transport, is the authority.
func TestWrongKeyRefused(t *testing.T) {
	db := newFakeDB(t)
	db.known["example.com/tool v1.0.0"] = hGood
	db.known["example.com/dep v1.2.3"] = hGood
	_, otherKey, _ := note.GenerateKey(rand.Reader, "test.example")
	db.ops.Key = otherKey
	v := db.verifier(t, info("v1.0.0", "v1.2.3", hGood))
	r, _ := v.Verify(fakeFile(t, "x"))
	if r.Verdict == Verified {
		t.Fatalf("verified against a foreign key: %+v", r)
	}
}

func TestRealBinaries(t *testing.T) {
	db := newFakeDB(t)
	v := &Verifier{Source: NewDBSource(db.ops), CacheDir: t.TempDir()}

	script := filepath.Join(t.TempDir(), "s.sh")
	os.WriteFile(script, []byte("#!/bin/sh\necho hi\n"), 0o755)
	if r, err := v.Verify(script); err != nil || r.Verdict != NotGo {
		t.Fatalf("script: %+v %v", r, err)
	}

	// This test binary is built from a working tree: NOSUM.
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	r, err := v.Verify(self)
	if err != nil {
		t.Fatal(err)
	}
	if r.Verdict != NoSum {
		t.Fatalf("test binary: %+v", r)
	}
}

func TestOpsRefusesBadNamesAndBigBodies(t *testing.T) {
	db := newFakeDB(t)
	for _, n := range []string{"../x", "a/../../b", "", "a\\b", "x\x00y"} {
		if _, err := db.ops.ReadCache(n); err == nil {
			t.Errorf("ReadCache(%q) accepted", n)
		}
		if err := db.ops.WriteConfig(n, nil, []byte("x")); err == nil {
			t.Errorf("WriteConfig(%q) accepted", n)
		}
	}
	if _, err := db.ops.ReadRemote("/etc/passwd"); err == nil {
		t.Error("ReadRemote accepted a foreign path")
	}
	big := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte(strings.Repeat("a", maxBody+10)))
	}))
	defer big.Close()
	o := &Ops{Base: big.URL, HTTP: big.Client()}
	if _, err := o.ReadRemote("/tile/8/0/000"); err == nil {
		t.Error("oversized body accepted")
	}
}
