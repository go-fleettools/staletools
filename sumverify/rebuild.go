package sumverify

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"regexp"
	"runtime/debug"
	"strconv"
	"strings"
	"time"
)

// The second trust anchor.
//
// sum.golang.org can never confirm a PRIVATE module: the database holds only
// what the public proxy served. A binary of such a module is therefore trusted
// by a different argument, the one https://go.dev/blog/rebuild makes for the
// Go toolchain itself: a build is a function of (source, toolchain, settings),
// so if rebuilding the TAGGED source with the recorded toolchain and settings
// yields the same bytes, the installed file is that source and nothing else.
//
// It needs three things the binary must record, and refuses without them:
//
//	vcs.revision  the commit; it must be a TAG of the repository
//	vcs.modified  false (a dirty tree is not a commit)
//	-trimpath     else the build directory is in the bytes and no rebuild can
//	              reproduce it
//
// The build runs INSIDE a fresh clone, so the main module is local and is never
// fetched; its dependencies come from the module proxy and are checked against
// go.sum and sum.golang.org by the go command, with none of the variables that
// relax that (see scrubbedEnv). A private dependency that is not itself
// configured therefore fails the build, and the verdict says so.

// DefaultRebuildTimeout bounds one clone plus build.
const DefaultRebuildTimeout = 10 * time.Minute

// maxOutput is how much of a command's output is kept for a diagnostic.
const maxOutput = 4 << 10

// Rebuilder clones a configured repository at a tag and rebuilds a package.
type Rebuilder struct {
	// Dir is a durable directory (under os.UserCacheDir()) holding the module
	// and build caches the rebuilds use. Not /tmp: a cache that vanishes is a
	// rebuild from scratch on every hook call.
	Dir string
	// URL maps a configured prefix to a clone URL; nil means RepoURL. A seam for
	// tests, which clone a local repository.
	URL func(prefix string) string
	// Go is the go command; "" means the one on PATH.
	Go string
	// Timeout bounds one rebuild; 0 means DefaultRebuildTimeout.
	Timeout time.Duration
	// Fault is a seam for tests: it is asked before each filesystem step named by
	// op and a non-nil answer is that step's failure, so the failure handling of
	// steps that cannot be made to fail for real is exercised too.
	Fault func(op string) error
}

// do runs one step, unless the Fault seam fails it first.
func (r *Rebuilder) do(op string, step func() error) error {
	if r.Fault != nil {
		if err := r.Fault(op); err != nil {
			return err
		}
	}
	return step()
}

func (r *Rebuilder) url(prefix string) string {
	if r.URL != nil {
		return r.URL(prefix)
	}
	return RepoURL(prefix)
}

func (r *Rebuilder) timeout() time.Duration {
	if r.Timeout > 0 {
		return r.Timeout
	}
	return DefaultRebuildTimeout
}

// RebuildResult is the outcome of one rebuild.
type RebuildResult struct {
	OK bool
	// Mismatch: the rebuild succeeded and produced other bytes.
	Mismatch bool
	// Unreachable: the repository could not be reached at all.
	Unreachable bool
	Detail      string
}

// settings indexes the build settings of a binary.
func settings(bi *debug.BuildInfo) map[string]string {
	m := map[string]string{}
	for _, s := range bi.Settings {
		m[s.Key] = s.Value
	}
	return m
}

var (
	revRE       = regexp.MustCompile(`^[0-9a-f]{40}$`)
	goVersionRE = regexp.MustCompile(`^go[0-9]+\.[0-9]+(\.[0-9]+)?$`)
	envKeyRE    = regexp.MustCompile(`^(CGO_[A-Z]+|GO[A-Z0-9]+)$`)
	tagRE       = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._+/-]*$`)
	majorRE     = regexp.MustCompile(`^v[0-9]+$`)
	// -X importpath.name=value, the one form of -X the linker takes.
	xRE = regexp.MustCompile(`^[A-Za-z0-9_./-]+\.[A-Za-z0-9_]+=\S*$`)
)

// notRecorded lists the settings that are the build's own outputs or derived
// from the module, not inputs to replay.
func notRecorded(k string) bool {
	return strings.HasPrefix(k, "vcs") || k == "DefaultGODEBUG"
}

// The ONLY environment variables a recorded setting may set for the rebuild:
// the target and the code-generation choices the go command itself records.
// Anything else (GOFLAGS, GOPROXY, GOSUMDB, GO111MODULE, CGO_LDFLAGS...) relaxes
// what the go command checks or redirects where it looks, and is refused.
var replayedEnv = map[string]bool{
	"GOOS": true, "GOARCH": true, "GOAMD64": true, "GOARM": true, "GOARM64": true,
	"GO386": true, "GOMIPS": true, "GOMIPS64": true, "GOPPC64": true, "GORISCV64": true,
	"GOWASM": true, "GOEXPERIMENT": true, "GOFIPS140": true, "CGO_ENABLED": true,
}

// flagSettings are the recorded build flags that are replayed.
var flagSettings = map[string]bool{
	"-buildmode": true, "-compiler": true, "-tags": true, "-ldflags": true,
	"-gcflags": true, "-asmflags": true, "-race": true, "-msan": true, "-asan": true,
}

// runsAProgram reports a flag value that would make the build execute a program
// the BINARY names: the settings come from the file being judged, so they are
// input, and judging a file must not run what the file chose.
func runsAProgram(v string) bool {
	for _, bad := range []string{"extld", "extar", "toolexec", "-exec"} {
		if strings.Contains(v, bad) {
			return true
		}
	}
	return false
}

// unsafeFlag reports a recorded flag value outside what a rebuild replays.
// The values are chosen by the file being judged, so they are an ALLOWLIST: a
// linker -o writes a file wherever the user can, an external link runs a
// C toolchain the environment can redirect, gccgo is another program.
func unsafeFlag(k, v string) bool {
	// The go command splits these values with cmd/internal/quoted.Split, which
	// honours quotes and backslashes; strings.Fields does not. Any quoting
	// would make the two disagree about where a word ends (-X 'a=b'-o=/x), so
	// a value with a quote or a backslash is outside the allowlist.
	if (k == "-ldflags" || k == "-gcflags" || k == "-asmflags") && strings.ContainsAny(v, `'"\`) {
		return true
	}
	switch k {
	case "-buildmode":
		return v != "exe" && v != "pie"
	case "-compiler":
		return v != "gc"
	case "-ldflags":
		toks := strings.Fields(v)
		for i := 0; i < len(toks); i++ {
			switch t := toks[i]; {
			case t == "-s" || t == "-w" || t == "-linkmode=internal":
			case strings.HasPrefix(t, "-X=") && xRE.MatchString(t[len("-X="):]):
			case t == "-X" && i+1 < len(toks) && xRE.MatchString(toks[i+1]):
				i++
			default:
				return true
			}
		}
	case "-gcflags", "-asmflags":
		toks := strings.Fields(strings.TrimPrefix(v, "all="))
		for _, t := range toks {
			if t != "-N" && t != "-l" && t != "-B" {
				return true
			}
		}
	}
	return false
}

// buildPlan is what a rebuild replays.
type buildPlan struct {
	env   []string // KEY=VALUE from the recorded settings
	flags []string // -flag=value
}

func planFromSettings(bi *debug.BuildInfo) (buildPlan, error) {
	var p buildPlan
	st := settings(bi)
	if st["-trimpath"] != "true" {
		return p, errors.New("not built with -trimpath: the build directory is in the bytes, so no rebuild can reproduce them")
	}
	for _, s := range bi.Settings {
		k, v := s.Key, s.Value
		switch {
		case notRecorded(k):
		case k == "-trimpath":
		case strings.HasPrefix(k, "-"):
			if !flagSettings[k] {
				return p, fmt.Errorf("build setting %s is not one a rebuild replays", k)
			}
			if runsAProgram(v) {
				return p, fmt.Errorf("build setting %s=%s would make the build run a program it names", k, v)
			}
			if unsafeFlag(k, v) {
				return p, fmt.Errorf("build setting %s=%s is outside what a rebuild replays", k, v)
			}
			// The go command records -buildmode and -compiler on EVERY build, and
			// passing them explicitly at their defaults changes the output bytes
			// (measured: the explicit -buildmode=exe -compiler=gc build of the
			// same commit differs from the implicit one). Replay only a choice.
			if (k == "-buildmode" && v == "exe") || (k == "-compiler" && v == "gc") {
				continue
			}
			p.flags = append(p.flags, k+"="+v)
		case envKeyRE.MatchString(k):
			// CGO_LDFLAGS reaches the C toolchain (-fuse-ld=<program>) and GOFLAGS
			// & co. relax the go command: only the allowlist is replayed, and the
			// cgo switch only as 0 or 1.
			if !replayedEnv[k] || (k == "CGO_ENABLED" && v != "0" && v != "1") {
				return p, fmt.Errorf("build setting %s is not one a rebuild replays", k)
			}
			p.env = append(p.env, k+"="+v)
		default:
			return p, fmt.Errorf("unknown build setting %s", k)
		}
	}
	return p, nil
}

// limitedBuffer keeps the tail of what is written to it.
type limitedBuffer struct{ b []byte }

func (l *limitedBuffer) Write(p []byte) (int, error) {
	l.b = append(l.b, p...)
	if len(l.b) > maxOutput {
		l.b = l.b[len(l.b)-maxOutput:]
	}
	return len(p), nil
}

func (l *limitedBuffer) String() string { return strings.Join(strings.Fields(string(l.b)), " ") }

// run executes a command and returns the tail of its output on failure.
func run(ctx context.Context, dir string, env []string, name string, args ...string) (string, error) {
	cmd := exec.CommandContext(ctx, name, args...)
	cmd.Dir = dir
	cmd.Env = env
	cmd.Stdin = nil
	var out limitedBuffer
	cmd.Stdout, cmd.Stderr = &out, &out
	err := cmd.Run()
	if ctx.Err() != nil {
		return out.String(), fmt.Errorf("%s: %w", name, ctx.Err())
	}
	if err != nil {
		return out.String(), fmt.Errorf("%s %s: %w", name, args[0], err)
	}
	return out.String(), nil
}

func gitEnv() []string {
	return append(os.Environ(), "GIT_TERMINAL_PROMPT=0", "GIT_ASKPASS=", "GIT_OPTIONAL_LOCKS=0")
}

// scrubbedEnv is the environment of a rebuild: the caller's, minus everything
// the go command reads from GO* and CGO_*, plus defaults of our own. The user's
// `go env -w` file is switched off (GOENV=off), since it can set the same
// variables. The module and build caches live in Dir, apart from the user's, so
// a module another session put in the shared cache is not what is built.
//
// Not filtered: CC, CXX, PATH and the rest of the caller's environment pass
// through unchanged. A cgo rebuild (CGO_ENABLED=1) therefore compiles with
// whatever compiler the caller's environment names, and the go command is
// found through the caller's PATH. The rebuild trusts the caller's toolchain
// environment, as the caller's own `go build` would.
func (r *Rebuilder) scrubbedEnv(goVersion string, p buildPlan) []string {
	var env []string
	for _, kv := range os.Environ() {
		k, _, _ := strings.Cut(kv, "=")
		if strings.HasPrefix(k, "GO") || strings.HasPrefix(k, "CGO_") {
			continue
		}
		env = append(env, kv)
	}
	env = append(env,
		"GOENV=off",
		"GOFLAGS=-modcacherw",
		"GOWORK=off",
		"GOTOOLCHAIN="+goVersion,
		"GOMODCACHE="+filepath.Join(r.Dir, "modcache"),
		"GOCACHE="+filepath.Join(r.Dir, "gocache"),
		"GOPATH="+filepath.Join(r.Dir, "gopath"),
	)
	return append(env, p.env...)
}

func (r *Rebuilder) goCmd() (string, error) {
	if r.Go != "" {
		return r.Go, nil
	}
	return exec.LookPath("go")
}

// network failures, as git words them; anything else is a verdict about the
// repository, not about reaching it.
var unreachableRE = regexp.MustCompile(`(?i)could not resolve host|connection refused|timed out|network is unreachable|could not connect|connection reset|early eof|failed to connect|ssl connect error|tls handshake|temporary failure in name resolution`)

// clone makes a fresh clone of url under a new work directory and returns it.
func (r *Rebuilder) clone(ctx context.Context, url string) (string, error) {
	if err := r.do("mkdirwork", func() error { return os.MkdirAll(filepath.Join(r.Dir, "work"), 0o700) }); err != nil {
		return "", err
	}
	var work string
	if err := r.do("mkdirtemp", func() (err error) {
		work, err = os.MkdirTemp(filepath.Join(r.Dir, "work"), "clone-*")
		return err
	}); err != nil {
		return "", err
	}
	dest := filepath.Join(work, "repo")
	out, err := run(ctx, work, gitEnv(), "git", "-c", "core.hooksPath=/dev/null", "clone", "--quiet", "--no-checkout", "--", url, dest)
	if err != nil {
		os.RemoveAll(work)
		return "", &cloneError{err: fmt.Errorf("%w: %s", err, out), unreachable: unreachableRE.MatchString(out) && ctx.Err() == nil}
	}
	return dest, nil
}

type cloneError struct {
	err         error
	unreachable bool
}

func (e *cloneError) Error() string { return "clone: " + e.err.Error() }
func (e *cloneError) Unwrap() error { return e.err }

// checkout detaches the clone at rev and checks that it is exactly that commit
// with a clean tree: anything else stamps vcs.modified=true into the rebuild.
func (r *Rebuilder) checkout(ctx context.Context, repo, rev string) error {
	if err := r.do("checkout", func() error {
		if out, err := run(ctx, repo, gitEnv(), "git", "-c", "core.hooksPath=/dev/null", "-c", "advice.detachedHead=false",
			"checkout", "--quiet", "--detach", rev); err != nil {
			return fmt.Errorf("checkout %s: %w: %s", rev, err, out)
		}
		return nil
	}); err != nil {
		return err
	}
	return cleanAt(ctx, repo, rev)
}

// cleanAt checks that HEAD is exactly rev (a full object name, not an
// abbreviation or a ref) and that the tree is clean: anything else stamps
// vcs.modified=true into the rebuild.
func cleanAt(ctx context.Context, repo, rev string) error {
	env := gitEnv()
	var head limitedBuffer
	cmd := exec.CommandContext(ctx, "git", "rev-parse", "HEAD")
	cmd.Dir, cmd.Env, cmd.Stdout = repo, env, &head
	if err := cmd.Run(); err != nil || head.String() != rev {
		return fmt.Errorf("checkout is at %q, not %s", head.String(), rev)
	}
	var st limitedBuffer
	cmd = exec.CommandContext(ctx, "git", "status", "--porcelain")
	cmd.Dir, cmd.Env, cmd.Stdout = repo, env, &st
	if err := cmd.Run(); err != nil || st.String() != "" {
		return fmt.Errorf("checkout of %s is not clean: %s", rev, st.String())
	}
	return nil
}

// isTagCommit reports whether rev is the commit of at least one tag; a repository
// that cannot be asked has no tag to show.
func isTagCommit(ctx context.Context, repo, rev string) bool {
	var out bytes.Buffer
	cmd := exec.CommandContext(ctx, "git", "tag", "--points-at", rev)
	cmd.Dir, cmd.Env, cmd.Stdout = repo, gitEnv(), &out
	err := cmd.Run()
	return err == nil && strings.TrimSpace(out.String()) != ""
}

// moduleDir finds the directory of the main module inside the clone: its path
// below the repository prefix, or that without a trailing /vN (a v2 module
// kept at the root).
func moduleDir(repo, prefix, mainPath string) (string, error) {
	rel := strings.TrimPrefix(strings.TrimPrefix(mainPath, prefix), "/")
	cands := []string{rel}
	if d, last := path.Split(rel); majorRE.MatchString(last) {
		cands = append(cands, strings.TrimSuffix(d, "/"))
	}
	for _, c := range cands {
		if c != "" && !filepath.IsLocal(c) {
			return "", fmt.Errorf("module path %q leaves the repository", mainPath)
		}
		dir := filepath.Join(repo, filepath.FromSlash(c))
		if _, err := os.Stat(filepath.Join(dir, "go.mod")); err == nil {
			return dir, nil
		}
	}
	return "", fmt.Errorf("no go.mod for module %s in the repository", mainPath)
}

// build compiles pkg (relative to dir, "." or "./cmd/x") into out.
func (r *Rebuilder) build(ctx context.Context, dir, pkg, out, goVersion string, p buildPlan) error {
	gocmd, err := r.goCmd()
	if err != nil {
		return err
	}
	args := append([]string{"build", "-trimpath", "-o", out}, p.flags...)
	args = append(args, pkg)
	msg, err := run(ctx, dir, r.scrubbedEnv(goVersion, p), gocmd, args...)
	if err != nil {
		return fmt.Errorf("%w: %s", err, msg)
	}
	return nil
}

// fileSHA hashes a file, bounded by MaxFile.
func fileSHA(p string) (string, error) {
	f, err := os.Open(p)
	if err != nil {
		return "", err
	}
	defer f.Close()
	h := sha256.New()
	if _, err := io.Copy(h, io.LimitReader(f, MaxFile+1)); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

// Rebuild rebuilds the package a binary was built from and compares the bytes
// with sha (the SHA-256 of the binary). prefix is the configured module prefix
// bi.Main belongs to.
func (r *Rebuilder) Rebuild(bi *debug.BuildInfo, prefix, sha string) (res RebuildResult) {
	st := settings(bi)
	rev := st["vcs.revision"]
	switch {
	case st["vcs"] != "git" || !revRE.MatchString(rev):
		return RebuildResult{Detail: "no vcs.revision recorded (built outside a git checkout, or `go install path@version`); install it with staletools -install-private"}
	case st["vcs.modified"] != "false":
		return RebuildResult{Detail: "vcs.modified is " + fmt.Sprintf("%q", st["vcs.modified"]) + ": built from a dirty tree, not from a commit"}
	case !goVersionRE.MatchString(bi.GoVersion):
		return RebuildResult{Detail: fmt.Sprintf("toolchain %q cannot be rebuilt with", bi.GoVersion)}
	case bi.Path == "" || (bi.Path != bi.Main.Path && !strings.HasPrefix(bi.Path, bi.Main.Path+"/")):
		return RebuildResult{Detail: fmt.Sprintf("package %q is not inside module %q", bi.Path, bi.Main.Path)}
	}
	plan, err := planFromSettings(bi)
	if err != nil {
		return RebuildResult{Detail: err.Error()}
	}

	ctx, cancel := context.WithTimeout(context.Background(), r.timeout())
	defer cancel()
	// Out of time is a REFUSAL, never "could not read": the file chooses its
	// toolchain and flags, so it controls how long its own rebuild takes, and a
	// file that can outlast the hook must not thereby be allowed. A rebuild that
	// needs longer is run once by hand, and its verdict is cached.
	defer func() {
		if !res.OK && !res.Mismatch && ctx.Err() != nil {
			res.Unreachable = false
			res.Detail = "gave up after " + r.timeout().String() + ": " + res.Detail
		}
	}()

	repo, err := r.clone(ctx, r.url(prefix))
	if err != nil {
		var ce *cloneError
		return RebuildResult{Unreachable: errors.As(err, &ce) && ce.unreachable, Detail: err.Error()}
	}
	defer os.RemoveAll(filepath.Dir(repo))

	if err := r.checkout(ctx, repo, rev); err != nil {
		return RebuildResult{Detail: err.Error() + " (is " + rev + " in " + r.url(prefix) + "?)"}
	}
	if !isTagCommit(ctx, repo, rev) {
		return RebuildResult{Detail: "vcs.revision " + rev[:12] + " is not the commit of any tag of " + prefix + ": a branch commit has no review point to trust"}
	}
	mdir, err := moduleDir(repo, prefix, bi.Main.Path)
	if err != nil {
		return RebuildResult{Detail: err.Error()}
	}
	pkg := "." + strings.TrimPrefix(bi.Path, bi.Main.Path)

	out := filepath.Join(filepath.Dir(repo), "rebuilt")
	if err := r.build(ctx, mdir, pkg, out, bi.GoVersion, plan); err != nil {
		return RebuildResult{Detail: "build failed: " + err.Error() + " (a private dependency not in the config cannot be fetched without relaxing sum.golang.org)"}
	}
	var got string
	if err := r.do("hash", func() (err error) { got, err = fileSHA(out); return err }); err != nil {
		return RebuildResult{Detail: err.Error()}
	}
	if got != sha {
		return RebuildResult{Mismatch: true, Detail: fmt.Sprintf("rebuilding %s at %s with %s gives %.16s, the installed file is %.16s",
			bi.Path, rev[:12], bi.GoVersion, got, sha)}
	}
	return RebuildResult{OK: true, Detail: fmt.Sprintf("rebuilt %s at %s with %s: identical", bi.Path, rev[:12], bi.GoVersion)}
}

// Install builds pkgPath at tag from a fresh clone and writes the binary into
// binDir under the last element of pkgPath. It does not verify: the caller runs
// the verifier on the installed file, which is the same check any binary gets.
func (r *Rebuilder) Install(cfg *PrivateConfig, pkgPath, tag, binDir string) (string, error) {
	prefix, ok := cfg.Match(pkgPath)
	if !ok {
		return "", fmt.Errorf("%s is not under a prefix of the private-module config", pkgPath)
	}
	if !tagRE.MatchString(tag) || strings.Contains(tag, "..") || strings.HasSuffix(tag, "/") || strings.HasSuffix(tag, ".lock") {
		return "", fmt.Errorf("refusing tag %q", tag)
	}
	ctx, cancel := context.WithTimeout(context.Background(), r.timeout())
	defer cancel()
	repo, err := r.clone(ctx, r.url(prefix))
	if err != nil {
		return "", err
	}
	defer os.RemoveAll(filepath.Dir(repo))

	var revOut limitedBuffer
	cmd := exec.CommandContext(ctx, "git", "rev-parse", "--verify", "--quiet", "refs/tags/"+tag+"^{commit}")
	cmd.Dir, cmd.Env, cmd.Stdout = repo, gitEnv(), &revOut
	if err := cmd.Run(); err != nil || !revRE.MatchString(revOut.String()) {
		return "", fmt.Errorf("%s has no tag %q", prefix, tag)
	}
	if err := r.checkout(ctx, repo, revOut.String()); err != nil {
		return "", err
	}

	// The module is the nearest go.mod at or above the package.
	rel := strings.TrimPrefix(strings.TrimPrefix(pkgPath, prefix), "/")
	if rel != "" && (!filepath.IsLocal(rel) || path.Clean(rel) != rel) {
		return "", fmt.Errorf("package %q leaves the repository", pkgPath)
	}
	mdir, pkg := "", ""
	for _, d := range ancestors(rel) {
		dir := filepath.Join(repo, filepath.FromSlash(d))
		if _, err := os.Stat(filepath.Join(dir, "go.mod")); err == nil {
			mdir, pkg = dir, "./"+strings.TrimPrefix(strings.TrimPrefix(rel, d), "/")
			if rel == d {
				pkg = "."
			}
			break
		}
	}
	if mdir == "" {
		return "", fmt.Errorf("no go.mod at or above %s in %s", rel, prefix)
	}

	out := filepath.Join(filepath.Dir(repo), "built")
	// The toolchain the module asks for (go/toolchain lines), else the local
	// one. The binary records the exact version, which is what the check uses.
	goVersion := "auto"
	if err := r.build(ctx, mdir, pkg, out, goVersion, buildPlan{}); err != nil {
		return "", err
	}
	// Rebuild is then asked of the installed file, with the toolchain it records.
	if err := r.do("mkdirbin", func() error { return os.MkdirAll(binDir, 0o755) }); err != nil {
		return "", err
	}
	dest := filepath.Join(binDir, path.Base(pkgPath))
	var data []byte
	if err := r.do("readbuilt", func() (err error) { data, err = os.ReadFile(out); return err }); err != nil {
		return "", err
	}
	if err := r.writeExecutable(dest, data); err != nil {
		return "", err
	}
	return dest, nil
}

// ancestors lists rel and each directory above it, ending with "." (rel "" is
// the repository root alone).
func ancestors(rel string) []string {
	out := []string{rel}
	for d := rel; d != "." && d != ""; {
		d = path.Dir(d)
		out = append(out, d)
	}
	return out
}

// writeExecutable replaces dest atomically with an executable file.
func (r *Rebuilder) writeExecutable(dest string, data []byte) error {
	// The name is chosen here, not read back from the file, so no step needs
	// the handle of a step that may have failed.
	name := filepath.Join(filepath.Dir(dest), ".install-"+strconv.Itoa(os.Getpid())+"-"+strconv.FormatInt(time.Now().UnixNano(), 36))
	var f *os.File
	if err := r.do("createtemp", func() (err error) {
		f, err = os.OpenFile(name, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
		return err
	}); err != nil {
		return err
	}
	if err := r.do("write", func() error {
		_, werr := f.Write(data)
		return errors.Join(werr, f.Close())
	}); err != nil {
		os.Remove(name)
		return err
	}
	if err := r.do("chmod", func() error { return os.Chmod(name, 0o755) }); err != nil {
		os.Remove(name)
		return err
	}
	if err := r.do("rename", func() error { return os.Rename(name, dest) }); err != nil {
		os.Remove(name)
		return err
	}
	return nil
}
