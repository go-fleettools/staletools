package sumverify

import (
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
	"testing/iotest"

	"golang.org/x/mod/sumdb"
)

func TestParseHookInputBounds(t *testing.T) {
	boom := errors.New("boom")
	if _, err := ParseHookInput(iotest.ErrReader(boom)); !errors.Is(err, boom) {
		t.Fatalf("read error not reported as itself: %v", err)
	}
	// Valid JSON, just too long: only the bound can refuse it.
	big := `{"tool_name":"Bash","tool_input":{"command":"x"}}` + strings.Repeat(" ", maxStdin)
	if _, err := ParseHookInput(strings.NewReader(big)); err == nil {
		t.Fatal("oversized input accepted")
	}
	exact := `{"tool_name":"Bash","tool_input":{"command":"x"}}` + strings.Repeat(" ", maxStdin-49)
	if cmd, err := ParseHookInput(strings.NewReader(exact)); err != nil || cmd != "x" {
		t.Fatalf("input of exactly the bound refused: %q %v", cmd, err)
	}
}

func TestProgramsEdges(t *testing.T) {
	home := t.TempDir()
	bin := filepath.Join(home, ".local", "bin")
	other := filepath.Join(home, "elsewhere")
	os.MkdirAll(bin, 0o755)
	os.MkdirAll(other, 0o755)
	os.WriteFile(filepath.Join(bin, "tool"), []byte("x"), 0o755)
	os.WriteFile(filepath.Join(bin, "a*b"), []byte("x"), 0o755)
	os.WriteFile(filepath.Join(other, "tool"), []byte("x"), 0o755)

	for cmd, want := range map[string]int{
		"a-b=1 tool":                   0, // not an assignment: a-b=1 is the program, and no such file
		"A_b9=1 tool":                  1, // an assignment
		"a*b":                          0, // the shell would expand it
		other + "/tool":                0, // a file, but not in bin
		bin + "/../elsewhere/tool":     0,
		"./tool":                       0,
		"tool":                         1,
		"=x tool":                      0,
		"sh -c tool":                   1,
		"sh -x -c 'tool'":              1,
		"sh -c 'sh -c \"sh -c tool\"'": 1,
		"sh -c 'sh -c \"sh -c \\\"sh -c tool\\\"\"'": 0, // nesting is bounded
	} {
		if got := Programs(cmd, bin, home); len(got) != want {
			t.Errorf("%q: %v, want %d program(s)", cmd, got, want)
		}
	}
}

func TestDecideStopsAtFirstDenial(t *testing.T) {
	db := newFakeDB(t)
	db.known["example.com/tool v1.0.0"] = hGood
	home := t.TempDir()
	bin := filepath.Join(home, ".local", "bin")
	os.MkdirAll(bin, 0o755)
	for _, n := range []string{"first", "second"} {
		os.WriteFile(filepath.Join(bin, n), []byte(n), 0o755)
	}
	v := db.verifier(t, info("v1.0.0", "v9.0.0", hGood)) // dep unpublished: UNVERIFIED
	d := v.Decide("first; second", bin, home)
	if !d.Deny || !strings.Contains(d.Reason, "first") || strings.Contains(d.Reason, "second") {
		t.Fatalf("%+v", d)
	}
}

func TestOpsRefusals(t *testing.T) {
	db := newFakeDB(t)
	root := t.TempDir()
	for _, n := range []string{".", "..", "../x", "a/../b", "", "a\\b", "x\x00y"} {
		if _, err := file(root, n); err == nil || !strings.Contains(err.Error(), "refusing") {
			t.Errorf("file(%q) = %v", n, err)
		}
		if _, err := db.ops.ReadConfig(n); err == nil || !strings.Contains(err.Error(), "refusing") {
			t.Errorf("ReadConfig(%q) = %v", n, err)
		}
		if _, err := db.ops.ReadCache(n); err == nil || !strings.Contains(err.Error(), "refusing") {
			t.Errorf("ReadCache(%q) = %v", n, err)
		}
		if err := db.ops.WriteConfig(n, nil, []byte("x")); err == nil || !strings.Contains(err.Error(), "refusing") {
			t.Errorf("WriteConfig(%q) = %v", n, err)
		}
	}
	if p, err := file(root, "sum.golang.org/latest"); err != nil || !strings.HasPrefix(p, root) {
		t.Errorf("%q %v", p, err)
	}
	// The key is the compiled-in one and cannot be written.
	if k, err := db.ops.ReadConfig("key"); err != nil || string(k) != db.ops.Key {
		t.Errorf("key: %q %v", k, err)
	}
	if err := db.ops.WriteConfig("key", nil, []byte("x")); err == nil || !strings.Contains(err.Error(), "key") {
		t.Errorf("WriteConfig(key) = %v", err)
	}
	if _, err := os.Stat(filepath.Join(db.ops.Dir, "config", "key")); err == nil {
		t.Error("key written to disk")
	}
}

func TestWriteConfigSemantics(t *testing.T) {
	db := newFakeDB(t)
	o := db.ops
	if err := o.WriteConfig("n/latest", nil, []byte("one")); err != nil {
		t.Fatal(err)
	}
	if got, _ := o.ReadConfig("n/latest"); string(got) != "one" {
		t.Fatalf("%q", got)
	}
	if err := o.WriteConfig("n/latest", []byte("stale"), []byte("two")); !errors.Is(err, sumdb.ErrWriteConflict) {
		t.Fatalf("conflict not reported: %v", err)
	}
	if got, _ := o.ReadConfig("n/latest"); string(got) != "one" {
		t.Fatalf("conflicting write applied: %q", got)
	}
	if err := o.WriteConfig("n/latest", []byte("one"), []byte("two")); err != nil {
		t.Fatal(err)
	}
	// A config path that is a directory: an error, not a silent overwrite.
	os.MkdirAll(filepath.Join(o.Dir, "config", "d"), 0o755)
	if err := o.WriteConfig("d", nil, []byte("x")); err == nil || strings.Contains(err.Error(), "rename") {
		t.Fatalf("a directory at the config path must be refused when READ, not at rename: %v", err)
	}
	if _, err := o.ReadConfig("d"); err == nil {
		t.Fatal("read a directory as config")
	}
	// Cache: an empty file is a miss; a write is readable.
	o.WriteCache("c/x", []byte("v"))
	if got, err := o.ReadCache("c/x"); err != nil || string(got) != "v" {
		t.Fatalf("%q %v", got, err)
	}
	o.WriteCache("c/empty", []byte{})
	if _, err := o.ReadCache("c/empty"); err == nil {
		t.Fatal("empty cache file read as a hit")
	}
	o.WriteCache("../escape", []byte("v"))
	if _, err := os.Stat(filepath.Join(o.Dir, "escape")); err == nil {
		t.Fatal("cache escaped its root")
	}
}

func TestReadRemoteRefusesForeignPathsWithoutAsking(t *testing.T) {
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		w.Write([]byte("ok"))
	}))
	defer srv.Close()
	o := &Ops{Base: srv.URL, HTTP: srv.Client()}
	for _, p := range []string{"/etc/passwd", "lookup/x", "/latest", ""} {
		if _, err := o.ReadRemote(p); err == nil {
			t.Errorf("ReadRemote(%q) accepted", p)
		}
	}
	if hits.Load() != 0 {
		t.Fatalf("%d request(s) sent for refused paths", hits.Load())
	}
	if b, err := o.ReadRemote("/lookup/x@v1.0.0"); err != nil || string(b) != "ok" {
		t.Fatalf("%q %v", b, err)
	}
}

func TestReadRemoteTruncatedBody(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Length", "100")
		w.Write([]byte("short"))
	}))
	defer srv.Close()
	o := &Ops{Base: srv.URL, HTTP: srv.Client()}
	if _, err := o.ReadRemote("/tile/8/0/000"); err == nil {
		t.Fatal("truncated body accepted")
	}
	if _, err := (&Ops{Base: "http://127.0.0.1:1", HTTP: srv.Client()}).ReadRemote("/tile/8/0/000"); err == nil {
		t.Fatal("connection refused accepted")
	}
}

func TestWriteAtomicFailures(t *testing.T) {
	dir := t.TempDir()
	// parent is a regular file
	blocker := filepath.Join(dir, "blocker")
	os.WriteFile(blocker, []byte("x"), 0o644)
	if err := writeAtomic(filepath.Join(blocker, "sub", "f"), []byte("x")); err == nil || !strings.Contains(err.Error(), "mkdir") {
		t.Errorf("MkdirAll under a file: %v", err)
	}
	// target is a non-empty directory: rename fails and no temp file is left
	d := filepath.Join(dir, "target")
	os.MkdirAll(filepath.Join(d, "inner"), 0o755)
	if err := writeAtomic(d, []byte("x")); err == nil {
		t.Error("rename over a directory succeeded")
	}
	ents, _ := os.ReadDir(dir)
	for _, e := range ents {
		if strings.HasPrefix(e.Name(), ".tmp-") {
			t.Errorf("temp file left behind: %s", e.Name())
		}
	}
	// CreateTemp fails
	old := createTemp
	t.Cleanup(func() { createTemp = old })
	createTemp = func(string, string) (*os.File, error) { return nil, os.ErrPermission }
	if err := writeAtomic(filepath.Join(dir, "f"), []byte("x")); err == nil {
		t.Error("CreateTemp failure swallowed")
	}
	// the write itself fails: the temp file is a read-only handle
	createTemp = func(dir, pat string) (*os.File, error) {
		f, err := os.CreateTemp(dir, pat)
		if err != nil {
			return nil, err
		}
		f.Close()
		return os.Open(f.Name())
	}
	if err := writeAtomic(filepath.Join(dir, "g"), []byte("x")); err == nil {
		t.Error("failed write swallowed")
	}
	if _, err := os.Stat(filepath.Join(dir, "g")); err == nil {
		t.Error("partial file renamed into place")
	}
}

func TestVerifyEdges(t *testing.T) {
	db := newFakeDB(t)
	db.known["example.com/tool v1.0.0"] = hGood
	db.known["example.com/dep v1.2.3"] = hGood
	v := db.verifier(t, info("v1.0.0", "v1.2.3", hGood))

	if _, err := v.Verify(filepath.Join(t.TempDir(), "missing")); !errors.Is(err, os.ErrNotExist) {
		t.Error("missing file not an error")
	}
	if r, err := v.Verify(t.TempDir()); err != nil || r.Verdict != NotGo || r.Detail != "not a regular file" {
		t.Errorf("directory: %+v %v", r, err)
	}
	// Stat on a closed file fails.
	f, _ := os.Open(fakeFile(t, "x"))
	f.Close()
	if _, err := v.verifyOpen("x", f); err == nil {
		t.Error("Stat failure swallowed")
	}
	// Size bound.
	p := fakeFile(t, "0123456789")
	v.MaxSize = 9
	if r, _ := v.Verify(p); r.Verdict != Unverified || !strings.Contains(r.Detail, "larger than 9 bytes") {
		t.Errorf("over the bound: %+v", r)
	}
	v.MaxSize = 10
	if r, _ := v.Verify(p); r.Verdict != Verified {
		t.Errorf("at the bound: %+v", r)
	}
	// A read failure while hashing is an error, never a verdict.
	v2 := db.verifier(t, info("v1.0.0", "v1.2.3", hGood))
	v2.Info = func(r io.ReaderAt) (*debug.BuildInfo, error) {
		r.(*os.File).Close()
		return info("v1.0.0", "v1.2.3", hGood), nil
	}
	if r, err := v2.Verify(fakeFile(t, "y")); err == nil {
		t.Errorf("hash read failure became a verdict: %+v", r)
	}
}

// Without a cache directory nothing may be written anywhere, least of all
// relative to the working directory.
func TestNoCacheDirWritesNothing(t *testing.T) {
	db := newFakeDB(t)
	db.known["example.com/tool v1.0.0"] = hGood
	db.known["example.com/dep v1.2.3"] = hGood
	v := db.verifier(t, info("v1.0.0", "v1.2.3", hGood))
	v.CacheDir = ""
	p := fakeFile(t, "x")
	cwd := t.TempDir()
	t.Chdir(cwd)
	if r, _ := v.Verify(p); r.Verdict != Verified || r.Cached {
		t.Fatalf("%+v", r)
	}
	if ents, _ := os.ReadDir(cwd); len(ents) != 0 {
		t.Fatalf("wrote into the working directory: %v", ents)
	}
}
