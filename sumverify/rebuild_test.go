package sumverify

import (
	"debug/buildinfo"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime/debug"
	"strings"
	"testing"
)

// A shared module/build cache: compiling the standard library once per test
// would make the suite minutes long.
var sharedRebuildDir string

func TestMain(m *testing.M) {
	dir, err := os.MkdirTemp("", "sumverify-rebuild-*")
	if err != nil {
		panic(err)
	}
	sharedRebuildDir = dir
	code := m.Run()
	// The module cache is created read-write (-modcacherw); nothing here is
	// precious.
	os.RemoveAll(dir)
	os.Exit(code)
}

const privPrefix = "example.com/org/repo"

func needTools(t *testing.T) {
	t.Helper()
	for _, tool := range []string{"git", "go"} {
		if _, err := exec.LookPath(tool); err != nil {
			t.Skip(tool + " not on PATH")
		}
	}
}

func git(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", append([]string{"-c", "user.name=t", "-c", "user.email=t@example.com",
		"-c", "commit.gpgsign=false", "-c", "tag.gpgsign=false", "-c", "core.hooksPath=" + os.DevNull}, args...)...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), "GIT_CONFIG_GLOBAL="+os.DevNull, "GIT_CONFIG_NOSYSTEM=1")
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v: %v\n%s", args, err, out)
	}
	return strings.TrimSpace(string(out))
}

func write(t *testing.T, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

// fakeRepo is a repository holding two modules: the root one (a command at its
// root, as `measure` is) and a nested one under sub/ (as `harness` is), tagged
// v0.1.0 and sub/v0.1.0 at the same commit.
func fakeRepo(t *testing.T) string {
	t.Helper()
	repo := t.TempDir()
	git(t, repo, "init", "-q", "-b", "main")
	write(t, filepath.Join(repo, "go.mod"), "module "+privPrefix+"\n\ngo 1.21\n")
	write(t, filepath.Join(repo, "main.go"), "package main\n\nfunc main() { println(\"root\") }\n")
	write(t, filepath.Join(repo, "sub", "go.mod"), "module "+privPrefix+"/sub\n\ngo 1.21\n")
	write(t, filepath.Join(repo, "sub", "cmd", "x", "main.go"), "package main\n\nfunc main() { println(\"x\") }\n")
	git(t, repo, "add", ".")
	git(t, repo, "commit", "-q", "-m", "first")
	git(t, repo, "tag", "v0.1.0")
	git(t, repo, "tag", "-a", "-m", "annotated", "sub/v0.1.0")
	return repo
}

func privateConfig(t *testing.T) *PrivateConfig {
	t.Helper()
	c, err := ParsePrivateConfig(strings.NewReader(privPrefix + "\n"))
	if err != nil {
		t.Fatal(err)
	}
	return c
}

func rebuilder(repo string) *Rebuilder {
	return &Rebuilder{Dir: sharedRebuildDir, URL: func(string) string { return repo }}
}

// noSource fails the test when asked: a binary with no dependencies must not
// reach the checksum database.
type noSource struct{ t *testing.T }

func (s noSource) Lookup(path, vers string) ([]string, Status, error) {
	s.t.Helper()
	s.t.Errorf("unexpected lookup %s@%s", path, vers)
	return nil, NotFound, nil
}

// notFoundSource answers 404 for everything: a private module.
type notFoundSource struct{}

func (notFoundSource) Lookup(path, vers string) ([]string, Status, error) {
	return nil, NotFound, os.ErrNotExist
}

func privVerifier(t *testing.T, repo string) *Verifier {
	return &Verifier{Source: noSource{t}, CacheDir: t.TempDir(), Private: privateConfig(t), Rebuilder: rebuilder(repo)}
}

func TestRebuildReproducible(t *testing.T) {
	needTools(t)
	repo := fakeRepo(t)
	bin := t.TempDir()
	for _, c := range []struct{ pkg, tag, name string }{
		{privPrefix, "v0.1.0", filepath.Base(privPrefix)},
		{privPrefix + "/sub/cmd/x", "sub/v0.1.0", "x"},
	} {
		dest, err := rebuilder(repo).Install(privateConfig(t), c.pkg, c.tag, bin)
		if err != nil {
			t.Fatalf("%s: %v", c.pkg, err)
		}
		if filepath.Base(dest) != c.name {
			t.Fatalf("installed as %s", dest)
		}
		v := privVerifier(t, repo)
		r, err := v.Verify(dest)
		if err != nil || r.Verdict != RebuiltOK || r.Cached {
			t.Fatalf("%s: %+v %v", c.pkg, r, err)
		}
		// Positive verdicts are cached by the file's SHA-256; the repository is no
		// longer asked.
		v.Rebuilder = nil
		r, err = v.Verify(dest)
		if err != nil || r.Verdict != RebuiltOK || !r.Cached {
			t.Fatalf("%s cached: %+v %v", c.pkg, r, err)
		}
	}
}

// One appended byte: the file is still a Go binary and still names the commit,
// but is not what the commit builds.
func TestRebuildMismatch(t *testing.T) {
	needTools(t)
	repo := fakeRepo(t)
	dest, err := rebuilder(repo).Install(privateConfig(t), privPrefix, "v0.1.0", t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	f, err := os.OpenFile(dest, os.O_APPEND|os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	f.WriteString("\x00")
	f.Close()
	v := privVerifier(t, repo)
	r, err := v.Verify(dest)
	if err != nil || r.Verdict != RebuildMismatch || !strings.Contains(r.Detail, "gives") {
		t.Fatalf("%+v %v", r, err)
	}
	// A negative verdict is never cached.
	if _, err := os.Stat(filepath.Join(v.CacheDir, "rebuilt", r.SHA)); err == nil {
		t.Fatal("mismatch cached")
	}
	v.Rebuilder = nil
	if r, _ := v.Verify(dest); r.Verdict != Unrebuildable {
		t.Fatalf("no rebuilder: %+v", r)
	}
}

// build compiles the repo's root command with the given flags, outside the
// installer, to make binaries that break one precondition each.
func build(t *testing.T, dir string, flags ...string) string {
	t.Helper()
	out := filepath.Join(t.TempDir(), "tool")
	args := append([]string{"build", "-o", out}, flags...)
	cmd := exec.Command("go", append(args, ".")...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), "GOFLAGS=", "GOTOOLCHAIN=local", "GOENV=off")
	if b, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("go build: %v\n%s", err, b)
	}
	return out
}

func TestRebuildPreconditions(t *testing.T) {
	needTools(t)
	repo := fakeRepo(t)

	// The working repo is clean and tagged: a binary built in it has the
	// revision, but without -trimpath its bytes carry the build directory.
	untrimmed := build(t, repo)
	// Dirty: vcs.modified=true.
	write(t, filepath.Join(repo, "main.go"), "package main\n\nfunc main() { println(\"dirty\") }\n")
	dirty := build(t, repo, "-trimpath")
	git(t, repo, "checkout", "-q", "main.go")

	// Built from a commit that no tag names (on a branch, so a clone has it).
	git(t, repo, "checkout", "-q", "-b", "side")
	write(t, filepath.Join(repo, "main.go"), "package main\n\nfunc main() { println(\"second\") }\n")
	git(t, repo, "commit", "-q", "-am", "second")
	untagged := build(t, repo, "-trimpath")
	git(t, repo, "checkout", "-q", "main")

	// Built outside any repository.
	outside := t.TempDir()
	write(t, filepath.Join(outside, "go.mod"), "module "+privPrefix+"\n\ngo 1.21\n")
	write(t, filepath.Join(outside, "main.go"), "package main\n\nfunc main() {}\n")
	novcs := build(t, outside, "-trimpath")

	for _, c := range []struct{ name, file, want string }{
		{"no -trimpath", untrimmed, "-trimpath"},
		{"dirty tree", dirty, "dirty tree"},
		{"not a tag commit", untagged, "not the commit of any tag"},
		{"no vcs info", novcs, "no vcs.revision"},
	} {
		r, err := privVerifier(t, repo).Verify(c.file)
		if err != nil || r.Verdict != Unrebuildable || !strings.Contains(r.Detail, c.want) || r.Unreachable {
			t.Errorf("%s: %+v %v", c.name, r, err)
		}
	}
}

// The configured module's binary is not judged by the public checks: with the
// config absent the same file has no anchor at all.
func TestRebuildNeedsTheConfig(t *testing.T) {
	needTools(t)
	repo := fakeRepo(t)
	dest, err := rebuilder(repo).Install(privateConfig(t), privPrefix, "v0.1.0", t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	v := &Verifier{Source: noSource{t}, CacheDir: t.TempDir()}
	if r, _ := v.Verify(dest); r.Verdict != NoSum {
		t.Fatalf("%+v", r)
	}
}

func TestRebuildDependencies(t *testing.T) {
	needTools(t)
	repo := fakeRepo(t)
	dest, err := rebuilder(repo).Install(privateConfig(t), privPrefix, "v0.1.0", t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	real, err := buildinfo.ReadFile(dest)
	if err != nil {
		t.Fatal(err)
	}
	with := func(path string) func(io.ReaderAt) (*debug.BuildInfo, error) {
		cp := *real
		cp.Deps = []*debug.Module{{Path: path, Version: "v1.0.0", Sum: hGood}}
		return func(io.ReaderAt) (*debug.BuildInfo, error) { return &cp, nil }
	}
	// A private dependency nobody vouches for: the database has never heard of it.
	v := privVerifier(t, repo)
	v.Source, v.Info = notFoundSource{}, with("example.net/secret/lib")
	r, err := v.Verify(dest)
	if err != nil || r.Verdict != Unrebuildable || !strings.Contains(r.Detail, "private dependency") ||
		len(r.Bad) != 1 || r.Unreachable {
		t.Fatalf("%+v %v", r, err)
	}
	// One the config lists is covered by the byte-identical rebuild.
	v = privVerifier(t, repo)
	v.Source, v.Info = notFoundSource{}, with(privPrefix+"/other")
	if r, err := v.Verify(dest); err != nil || r.Verdict != RebuiltOK {
		t.Fatalf("configured dependency: %+v %v", r, err)
	}
	// A database that cannot be reached is not a verdict.
	v = privVerifier(t, repo)
	v.Source, v.Info = downSource{}, with("example.net/secret/lib")
	if r, _ := v.Verify(dest); r.Verdict != Unverified || !r.Unreachable {
		t.Fatalf("down: %+v", r)
	}
}

type downSource struct{}

func (downSource) Lookup(path, vers string) ([]string, Status, error) {
	return nil, Unreachable, io.ErrUnexpectedEOF
}

func TestRebuildRepositoryUnreachable(t *testing.T) {
	needTools(t)
	repo := fakeRepo(t)
	dest, err := rebuilder(repo).Install(privateConfig(t), privPrefix, "v0.1.0", t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	// Nothing listens there: a refused connection is "could not read".
	v := privVerifier(t, repo)
	v.Rebuilder.URL = func(string) string { return "http://127.0.0.1:1/org/repo" }
	r, err := v.Verify(dest)
	if err != nil || r.Verdict != Unrebuildable || !r.Unreachable {
		t.Fatalf("%+v %v", r, err)
	}
	// A repository that does not exist is an answer, not an outage.
	v.Rebuilder.URL = func(string) string { return filepath.Join(repo, "absent") }
	if r, _ := v.Verify(dest); r.Verdict != Unrebuildable || r.Unreachable {
		t.Fatalf("absent: %+v", r)
	}
}

func TestInstallRefusals(t *testing.T) {
	needTools(t)
	repo := fakeRepo(t)
	rb := rebuilder(repo)
	cfg := privateConfig(t)
	bin := t.TempDir()
	for _, c := range []struct{ pkg, tag, want string }{
		{"example.net/other/repo", "v0.1.0", "not under a prefix"},
		{privPrefix + "x", "v0.1.0", "not under a prefix"},
		{privPrefix, "v9.9.9", "no tag"},
		{privPrefix, "-v0.1.0", "refusing tag"},
		{privPrefix, "v0.1.0/../x", "refusing tag"},
		{privPrefix, "", "refusing tag"},
		{privPrefix + "/nothere", "v0.1.0", ""},
	} {
		if _, err := rb.Install(cfg, c.pkg, c.tag, bin); err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s@%s: %v", c.pkg, c.tag, err)
		}
	}
	if ents, _ := os.ReadDir(bin); len(ents) != 0 {
		t.Errorf("a refused install left %d file(s)", len(ents))
	}
}

func TestPlanFromSettings(t *testing.T) {
	mk := func(kv ...string) *debug.BuildInfo {
		bi := &debug.BuildInfo{}
		for i := 0; i < len(kv); i += 2 {
			bi.Settings = append(bi.Settings, debug.BuildSetting{Key: kv[i], Value: kv[i+1]})
		}
		return bi
	}
	good, err := planFromSettings(mk("-buildmode", "exe", "-compiler", "gc", "-trimpath", "true", "-tags", "a,b",
		"-ldflags", "-s -w", "CGO_ENABLED", "0", "GOARCH", "arm64", "GOARM64", "v8.0", "vcs.revision", "x", "DefaultGODEBUG", "x"))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Join(good.flags, " ") != "-tags=a,b -ldflags=-s -w" ||
		strings.Join(good.env, " ") != "CGO_ENABLED=0 GOARCH=arm64 GOARM64=v8.0" {
		t.Fatalf("%+v", good)
	}
	for name, bi := range map[string]*debug.BuildInfo{
		"no trimpath":      mk("-compiler", "gc"),
		"trimpath false":   mk("-trimpath", "false"),
		"external linker":  mk("-trimpath", "true", "-ldflags", "-linkmode=external -extld=/tmp/x"),
		"toolexec":         mk("-trimpath", "true", "-gcflags", "-toolexec=/tmp/x"),
		"unknown flag":     mk("-trimpath", "true", "-overlay", "x.json"),
		"relaxing env":     mk("-trimpath", "true", "GOFLAGS", "-insecure"),
		"proxy":            mk("-trimpath", "true", "GOPROXY", "http://evil"),
		"unknown setting":  mk("-trimpath", "true", "weird", "x"),
		"lowercase go key": mk("-trimpath", "true", "goos", "x"),
	} {
		if _, err := planFromSettings(bi); err == nil {
			t.Errorf("%s accepted", name)
		}
	}
}

// What reaches the build is never what relaxes it.
func TestScrubbedEnv(t *testing.T) {
	for _, k := range []string{"GOFLAGS", "GOPRIVATE", "GONOSUMDB", "GONOSUMCHECK", "GOSUMDB", "GOINSECURE", "GOPROXY", "CGO_CFLAGS", "GOENV"} {
		t.Setenv(k, "from-the-caller")
	}
	t.Setenv("PATH", os.Getenv("PATH"))
	env := (&Rebuilder{Dir: "/d"}).scrubbedEnv("go1.27.4", buildPlan{env: []string{"CGO_CFLAGS=-O2"}})
	got := map[string]string{}
	for _, kv := range env {
		k, v, _ := strings.Cut(kv, "=")
		got[k] = v
	}
	for _, k := range []string{"GOPRIVATE", "GONOSUMDB", "GONOSUMCHECK", "GOSUMDB", "GOINSECURE", "GOPROXY"} {
		if _, ok := got[k]; ok {
			t.Errorf("%s reached the build", k)
		}
	}
	if got["GOFLAGS"] != "-modcacherw" || got["GOENV"] != "off" || got["GOTOOLCHAIN"] != "go1.27.4" || got["CGO_CFLAGS"] != "-O2" {
		t.Errorf("%v", got)
	}
	if got["PATH"] == "" {
		t.Error("PATH dropped")
	}
}

func TestDecidePrivate(t *testing.T) {
	needTools(t)
	repo := fakeRepo(t)
	home := t.TempDir()
	bin := filepath.Join(home, ".local", "bin")
	dest, err := rebuilder(repo).Install(privateConfig(t), privPrefix, "v0.1.0", bin)
	if err != nil {
		t.Fatal(err)
	}
	cmd := filepath.Base(dest) + " --x"
	v := privVerifier(t, repo)
	if d := v.Decide(cmd, bin, home); d.Deny || len(d.Notes) != 0 {
		t.Fatalf("rebuilt: %+v", d)
	}
	// Tampered: refused.
	f, _ := os.OpenFile(dest, os.O_APPEND|os.O_WRONLY, 0)
	f.WriteString("\x00")
	f.Close()
	v = privVerifier(t, repo)
	if d := v.Decide(cmd, bin, home); !d.Deny || !strings.Contains(d.Reason, "NOT what its repository builds") {
		t.Fatalf("mismatch: %+v", d)
	}
	// Tagged commit gone from the repository: cannot be rebuilt, refused.
	git(t, repo, "tag", "-d", "v0.1.0")
	git(t, repo, "tag", "-d", "sub/v0.1.0")
	dest, err = rebuilder(repo).Install(privateConfig(t), privPrefix, "v0.1.0", bin)
	if err == nil {
		t.Fatalf("installed without a tag: %s", dest)
	}
	// Out of reach: allowed, and said.
	git(t, repo, "tag", "v0.1.0")
	dest, err = rebuilder(repo).Install(privateConfig(t), privPrefix, "v0.1.0", bin)
	if err != nil {
		t.Fatal(err)
	}
	v = privVerifier(t, repo)
	v.Rebuilder.URL = func(string) string { return "http://127.0.0.1:1/org/repo" }
	if d := v.Decide(cmd, bin, home); d.Deny || len(d.Notes) != 1 || !strings.Contains(d.Notes[0], "(allowed)") {
		t.Fatalf("unreachable: %+v", d)
	}
	// Not in the config at all: NOSUM, refused.
	v = &Verifier{Source: noSource{t}, CacheDir: t.TempDir()}
	if d := v.Decide(cmd, bin, home); !d.Deny || !strings.Contains(d.Reason, "no trust anchor") {
		t.Fatalf("no config: %+v", d)
	}
}
