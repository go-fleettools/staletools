package sumverify

import (
	"context"
	"debug/buildinfo"
	"errors"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"runtime/debug"
	"strings"
	"testing"
	"time"
)

// These tests hold the refusals of rebuild.go, config.go and verify.go one by
// one: each failure is provoked and its OWN message (or a sentinel injected
// through Rebuilder.Fault) is asserted, so that deleting a guard changes what
// is observed instead of being absorbed by the guard after it.

var errInjected = errors.New("injected fault")

func faultAt(op string) func(string) error {
	return func(got string) error {
		if got == op {
			return errInjected
		}
		return nil
	}
}

// craftedInfo is the build info of a binary built from rev of the fake repo.
func craftedInfo(rev, mainPath, pkgPath string) *debug.BuildInfo {
	return &debug.BuildInfo{
		GoVersion: runtime.Version(),
		Path:      pkgPath,
		Main:      debug.Module{Path: mainPath, Version: "(devel)"},
		Settings: []debug.BuildSetting{
			{Key: "-trimpath", Value: "true"},
			{Key: "vcs", Value: "git"},
			{Key: "vcs.revision", Value: rev},
			{Key: "vcs.modified", Value: "false"},
		},
	}
}

func TestRebuildTimeoutAndGo(t *testing.T) {
	if (&Rebuilder{}).timeout() != DefaultRebuildTimeout || (&Rebuilder{Timeout: time.Second}).timeout() != time.Second {
		t.Error("timeout")
	}
	if g, err := (&Rebuilder{Go: "/x/go"}).goCmd(); g != "/x/go" || err != nil {
		t.Errorf("%q %v", g, err)
	}
	t.Setenv("PATH", "")
	if _, err := (&Rebuilder{}).goCmd(); !errors.Is(err, exec.ErrNotFound) {
		t.Errorf("no go on PATH: %v", err)
	}
	err := (&Rebuilder{Dir: t.TempDir()}).build(context.Background(), t.TempDir(), ".", "out", "auto", buildPlan{})
	if !errors.Is(err, exec.ErrNotFound) {
		t.Errorf("build without go: %v", err)
	}
}

func TestBuildFailureCarriesTheOutput(t *testing.T) {
	needTools(t)
	r := &Rebuilder{Dir: sharedRebuildDir}
	err := r.build(context.Background(), t.TempDir(), ".", filepath.Join(t.TempDir(), "o"), "auto", buildPlan{})
	if err == nil || !strings.Contains(err.Error(), "go.mod") {
		t.Fatalf("%v", err)
	}
}

func TestRunTimeoutIsTheContextsError(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("no sleep")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	_, err := run(ctx, "", os.Environ(), "sleep", "5")
	if !errors.Is(err, context.DeadlineExceeded) || !strings.HasPrefix(err.Error(), "sleep: ") {
		t.Fatalf("%v", err)
	}
	if _, err := run(context.Background(), "", os.Environ(), "sleep", "x"); err == nil || errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("a plain failure: %v", err)
	}
}

func TestFileSHAFailures(t *testing.T) {
	if _, err := fileSHA(filepath.Join(t.TempDir(), "absent")); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("%v", err)
	}
	if _, err := fileSHA(t.TempDir()); err == nil {
		t.Error("a directory was hashed")
	}
}

func TestCheckoutGuards(t *testing.T) {
	needTools(t)
	repo := fakeRepo(t)
	head := git(t, repo, "rev-parse", "HEAD")
	r := rebuilder(repo)
	ctx := context.Background()
	clone, err := r.clone(ctx, repo)
	if err != nil {
		t.Fatal(err)
	}

	bogus := strings.Repeat("1", 40)
	if err := r.checkout(ctx, clone, bogus); err == nil || !strings.Contains(err.Error(), "checkout "+bogus) {
		t.Errorf("unknown revision: %v", err)
	}
	if err := r.checkout(ctx, clone, head[:12]); err == nil || !strings.Contains(err.Error(), "checkout is at") {
		t.Errorf("an abbreviation is not the revision: %v", err)
	}
	if err := r.checkout(ctx, clone, head); err != nil {
		t.Fatal(err)
	}
	write(t, filepath.Join(clone, "stray.txt"), "x")
	if err := cleanAt(ctx, clone, head); err == nil || !strings.Contains(err.Error(), "not clean") {
		t.Errorf("untracked file: %v", err)
	}
	if err := cleanAt(ctx, t.TempDir(), head); err == nil || !strings.Contains(err.Error(), "checkout is at") {
		t.Errorf("not a repository: %v", err)
	}
	if err := (&Rebuilder{Fault: faultAt("checkout")}).checkout(ctx, clone, head); !errors.Is(err, errInjected) {
		t.Errorf("%v", err)
	}

	if !isTagCommit(ctx, clone, head) {
		t.Error("the tagged commit is not tagged")
	}
	if isTagCommit(ctx, clone, bogus) || isTagCommit(ctx, t.TempDir(), head) {
		t.Error("tagged without a tag")
	}
}

func TestModuleDirLeavingTheRepository(t *testing.T) {
	repo := t.TempDir()
	if _, err := moduleDir(repo, privPrefix, privPrefix+"/../../x"); err == nil || !strings.Contains(err.Error(), "leaves the repository") {
		t.Errorf("%v", err)
	}
	if _, err := moduleDir(repo, privPrefix, privPrefix+"/nope"); err == nil || !strings.Contains(err.Error(), "no go.mod") {
		t.Errorf("%v", err)
	}
	// /vN falls back to the directory above, and a stray root file is not a module
	write(t, filepath.Join(repo, "go.mod"), "module x\n")
	if d, err := moduleDir(repo, privPrefix, privPrefix+"/v2"); err != nil || d != repo {
		t.Errorf("%q %v", d, err)
	}
}

func TestRebuildRefusalsInTheRepository(t *testing.T) {
	needTools(t)
	repo := fakeRepo(t)
	head := git(t, repo, "rev-parse", "HEAD")
	r := rebuilder(repo)

	for name, c := range map[string]struct {
		bi   *debug.BuildInfo
		want string
	}{
		"revision absent from the repository": {craftedInfo(strings.Repeat("1", 40), privPrefix, privPrefix), "checkout " + strings.Repeat("1", 40)},
		"module without a go.mod":             {craftedInfo(head, privPrefix+"/nope", privPrefix+"/nope"), "no go.mod for module"},
		"package that does not build":         {craftedInfo(head, privPrefix, privPrefix+"/missing"), "build failed"},
	} {
		res := r.Rebuild(c.bi, privPrefix, strings.Repeat("0", 64))
		if res.OK || res.Mismatch || !strings.Contains(res.Detail, c.want) {
			t.Errorf("%s: %+v", name, res)
		}
	}

	// steps that cannot be made to fail for real
	for _, op := range []string{"mkdirwork", "mkdirtemp", "checkout", "hash"} {
		rf := rebuilder(repo)
		rf.Fault = faultAt(op)
		res := rf.Rebuild(craftedInfo(head, privPrefix, privPrefix), privPrefix, strings.Repeat("0", 64))
		if res.OK || res.Mismatch || !strings.Contains(res.Detail, errInjected.Error()) {
			t.Errorf("%s: %+v", op, res)
		}
	}
}

func TestInstallGuards(t *testing.T) {
	needTools(t)
	repo := fakeRepo(t)
	cfg := privateConfig(t)
	bin := t.TempDir()

	for name, c := range map[string]struct{ pkg, tag, want string }{
		"a package outside the repository": {privPrefix + "/../../x", "v0.1.0", "leaves the repository"},
		"a package ending in a dot":        {privPrefix + "/sub/.", "sub/v0.1.0", "leaves the repository"},
		"a package that does not build":    {privPrefix + "/sub/cmd/missing", "sub/v0.1.0", "exit status"},
	} {
		if _, err := rebuilder(repo).Install(cfg, c.pkg, c.tag, bin); err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: %v", name, err)
		}
	}

	bad := &Rebuilder{Dir: sharedRebuildDir, URL: func(string) string { return filepath.Join(t.TempDir(), "absent") }}
	if _, err := bad.Install(cfg, privPrefix, "v0.1.0", bin); err == nil || !strings.Contains(err.Error(), "clone") {
		t.Errorf("unreachable repository: %v", err)
	}

	// a repository with no go.mod anywhere
	plain := t.TempDir()
	git(t, plain, "init", "-q", "-b", "main")
	write(t, filepath.Join(plain, "README"), "x")
	git(t, plain, "add", ".")
	git(t, plain, "commit", "-q", "-m", "x")
	git(t, plain, "tag", "v0.1.0")
	if _, err := rebuilder(plain).Install(cfg, privPrefix+"/x", "v0.1.0", bin); err == nil || !strings.Contains(err.Error(), "no go.mod at or above") {
		t.Errorf("no module: %v", err)
	}

	// a destination directory that does not exist yet is made
	nested := filepath.Join(t.TempDir(), "a", "b")
	if dest, err := rebuilder(repo).Install(cfg, privPrefix, "v0.1.0", nested); err != nil || filepath.Dir(dest) != nested {
		t.Errorf("%q %v", dest, err)
	}

	for _, op := range []string{"mkdirwork", "mkdirtemp", "checkout", "mkdirbin", "readbuilt", "createtemp", "write", "chmod", "rename"} {
		rf := rebuilder(repo)
		rf.Fault = faultAt(op)
		dest, err := rf.Install(cfg, privPrefix, "v0.1.0", filepath.Join(t.TempDir(), "bin"))
		if !errors.Is(err, errInjected) {
			t.Errorf("%s: %q %v", op, dest, err)
		}
		if dest != "" {
			t.Errorf("%s: installed %q", op, dest)
		}
	}
}

func TestAncestors(t *testing.T) {
	for in, want := range map[string]string{"": "", "a": "a .", "a/b/c": "a/b/c a/b a .", ".": "."} {
		if got := strings.Join(ancestors(in), " "); got != want {
			t.Errorf("%q: %q, want %q", in, got, want)
		}
	}
}

func TestVerifyFailureShapes(t *testing.T) {
	dir := t.TempDir()
	file := filepath.Join(dir, "f")
	write(t, file, "data")

	// a Stat that fails is an error, not a verdict
	f, err := os.Open(file)
	if err != nil {
		t.Fatal(err)
	}
	f.Close()
	if r, err := (&Verifier{Source: noSource{t}}).verifyOpen(file, f); err == nil || r.Verdict != "" {
		t.Errorf("closed file: %+v %v", r, err)
	}

	// build info that is unreadable makes the file not Go, even if the reader
	// handed something back beside its error
	v := &Verifier{Source: noSource{t}, Info: func(io.ReaderAt) (*debug.BuildInfo, error) {
		return craftedInfo(strings.Repeat("1", 40), privPrefix, privPrefix), errors.New("not go")
	}}
	if r, err := v.Verify(file); err != nil || r.Verdict != NotGo {
		t.Errorf("%+v %v", r, err)
	}

	// a private module with no rebuilder cannot be confirmed
	v = &Verifier{Source: noSource{t}, Private: privateConfig(t), Info: func(io.ReaderAt) (*debug.BuildInfo, error) {
		return craftedInfo(strings.Repeat("1", 40), privPrefix, privPrefix), nil
	}}
	if r, err := v.Verify(file); err != nil || r.Verdict != Unrebuildable || !strings.Contains(r.Detail, "no rebuilder configured") {
		t.Errorf("%+v %v", r, err)
	}

	if _, err := buildinfo.ReadFile(file); err == nil {
		t.Error("a text file is a Go binary")
	}
}

func TestPlanRefusesWhatARebuildMustNotReplay(t *testing.T) {
	plan := func(extra ...debug.BuildSetting) error {
		bi := craftedInfo(strings.Repeat("a", 40), privPrefix, privPrefix)
		bi.Settings = append(bi.Settings, extra...)
		_, err := planFromSettings(bi)
		return err
	}
	for name, s := range map[string]debug.BuildSetting{
		"linker output path":      {Key: "-ldflags", Value: "-o=/tmp/x"},
		"linker output, spaced":   {Key: "-ldflags", Value: "-s -o /tmp/x"},
		"external link":           {Key: "-ldflags", Value: "-linkmode=external"},
		"compiler output":         {Key: "-gcflags", Value: "all=-o=/tmp/x"},
		"assembler output":        {Key: "-asmflags", Value: "-o=/tmp/x"},
		"c-shared build":          {Key: "-buildmode", Value: "c-shared"},
		"gccgo":                   {Key: "-compiler", Value: "gccgo"},
		"linker flags through C":  {Key: "CGO_LDFLAGS", Value: "-fuse-ld=/x"},
		"compiler flags for C":    {Key: "CGO_CFLAGS", Value: "-x"},
		"cgo switch with junk":    {Key: "CGO_ENABLED", Value: "2"},
		"dangling -X":             {Key: "-ldflags", Value: "-X"},
		"quote hiding a -o":       {Key: "-ldflags", Value: "-X 'main.v=c'-o=/tmp/x"},
		"quote inside an X value": {Key: "-ldflags", Value: "-X main.v='c'-o=/tmp/x"},
		"backslash":               {Key: "-ldflags", Value: `-X main.v=c\ -o=/tmp/x`},
		"-X without a value":      {Key: "-ldflags", Value: "-X main.v"},
		"-X= without a value":     {Key: "-ldflags", Value: "-X=junk"},
		"module mode switch":      {Key: "GO111MODULE", Value: "off"},
		"flags from the file":     {Key: "GOFLAGS", Value: "-mod=mod"},
		"proxy from the file":     {Key: "GOPROXY", Value: "off"},
		"a program named in tags": {Key: "-tags", Value: "x,extld"},
		"toolexec in tags":        {Key: "-tags", Value: "toolexec"},
		"extar in tags":           {Key: "-tags", Value: "extar"},
		"exec in tags":            {Key: "-tags", Value: "-exec"},
	} {
		if err := plan(s); err == nil {
			t.Errorf("%s accepted", name)
		}
	}
	for name, s := range map[string]debug.BuildSetting{
		"strip":           {Key: "-ldflags", Value: "-s -w"},
		"version stamp":   {Key: "-ldflags", Value: "-X main.v=1 -X=main.w=2 -linkmode=internal"},
		"no optimisation": {Key: "-gcflags", Value: "all=-N -l"},
		"asm":             {Key: "-asmflags", Value: "-B"},
		"pie":             {Key: "-buildmode", Value: "pie"},
		"cgo off":         {Key: "CGO_ENABLED", Value: "0"},
		"cgo on":          {Key: "CGO_ENABLED", Value: "1"},
		"target":          {Key: "GOARCH", Value: "arm64"},
		"experiment":      {Key: "GOEXPERIMENT", Value: "greenteagc"},
		"x with equals":   {Key: "-ldflags", Value: "-X=main.v=1"},
		"tags":            {Key: "-tags", Value: "a,b"},
	} {
		if err := plan(s); err != nil {
			t.Errorf("%s refused: %v", name, err)
		}
	}
}

func TestOutOfTimeIsARefusalNotACouldNotRead(t *testing.T) {
	needTools(t)
	repo := fakeRepo(t)
	head := git(t, repo, "rev-parse", "HEAD")
	r := rebuilder(repo)
	r.Timeout = time.Nanosecond
	res := r.Rebuild(craftedInfo(head, privPrefix, privPrefix), privPrefix, strings.Repeat("0", 64))
	if res.OK || res.Mismatch || res.Unreachable || !strings.Contains(res.Detail, "gave up after") {
		t.Errorf("%+v", res)
	}
}
