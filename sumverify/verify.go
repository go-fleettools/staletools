// Package sumverify answers one question about an installed Go binary: was
// every module compiled into it checked against sum.golang.org?
//
// The answer comes from the RESULT, not from how the binary was installed. A
// Go binary records, for its main module and every dependency, the h1: hash of
// the module zip it was built from (runtime/debug.BuildInfo, read here with
// debug/buildinfo). The checksum database is an append-only, signed Merkle
// tree (https://go.dev/design/25530-sumdb) holding the h1: hash of every
// public module version. If the two agree the binary was built from the bytes
// the whole world sees; if they disagree it was built from something else.
// An install made with GONOSUMDB, GOSUMDB=off, GOFLAGS=-insecure, a replace
// directive or a working tree cannot produce a VERIFIED binary, however the
// environment was set or hidden.
//
// Lookups go through golang.org/x/mod/sumdb.Client, which verifies the signed
// tree head with the built-in key and the inclusion of the record; a plain
// HTTP GET of the record would be believing the transport.
package sumverify

import (
	"crypto/sha256"
	"debug/buildinfo"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"runtime/debug"
	"sort"
	"strings"
	"sync"
	"time"

	"golang.org/x/mod/module"
	"golang.org/x/mod/sumdb"
)

// Verdict is the answer for one file.
type Verdict string

const (
	// Verified: every module in the binary carries an h1: hash that
	// sum.golang.org confirms.
	Verified Verdict = "VERIFIED"
	// Mismatch: the database knows a module version with a DIFFERENT hash. The
	// binary was built from other bytes than the published ones: tampered.
	Mismatch Verdict = "MISMATCH"
	// Unverified: the database could not confirm it (not yet published, 404,
	// unreachable, misbehaving, or a dependency without a recorded hash). An
	// unreadable answer is never Verified.
	Unverified Verdict = "UNVERIFIED"
	// NoSum: built from a working tree (main module "(devel)"): there is no
	// published hash to compare with.
	NoSum Verdict = "NOSUM"
	// NotGo: not a Go binary.
	NotGo Verdict = "NOTGO"
	// RebuiltOK: a module of the private-module config, whose rebuild at a tag
	// of its repository is byte-identical to the file.
	RebuiltOK Verdict = "REBUILT-OK"
	// RebuildMismatch: the rebuild succeeded and is NOT the file.
	RebuildMismatch Verdict = "REBUILD-MISMATCH"
	// Unrebuildable: a private-module binary that cannot be rebuilt; Detail says
	// why (not built from a tag, dirty, no -trimpath, repository unreachable,
	// build failed, a private dependency nobody vouches for).
	Unrebuildable Verdict = "UNREBUILDABLE"
)

// Status classifies a failed lookup.
type Status int

const (
	// OK: the database answered with a verified record.
	OK Status = iota
	// NotFound: HTTP 404/410, the version is not (yet) in the database.
	NotFound
	// Unreachable: the database could not be asked (transport error, 5xx...).
	Unreachable
	// Failed: the database answered and the answer did not verify.
	Failed
)

// Source looks a module version up in the checksum database. The returned
// lines are go.sum lines ("path version h1:...").
type Source interface {
	Lookup(path, vers string) ([]string, Status, error)
}

// DBSource is the production Source: a tlog-verifying sumdb.Client.
type DBSource struct {
	ops    *Ops
	client *sumdb.Client
	mu     sync.Mutex // serialises lookups so the failure cause is attributable
}

// NewDBSource builds a Source over ops.
func NewDBSource(ops *Ops) *DBSource {
	return &DBSource{ops: ops, client: sumdb.NewClient(ops)}
}

// Lookup implements Source.
func (s *DBSource) Lookup(path, vers string) ([]string, Status, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.ops.resetErr()
	lines, err := s.client.Lookup(path, vers)
	if err == nil {
		return lines, OK, nil
	}
	remote, sec := s.ops.remoteErr()
	var se *StatusError
	switch {
	case sec != "" || errors.Is(err, sumdb.ErrSecurity):
		return nil, Failed, fmt.Errorf("%s@%s: security error: %s", path, vers, sec)
	case errors.As(remote, &se) && se.NotYetPublished():
		return nil, NotFound, err
	case remote != nil:
		return nil, Unreachable, err
	default:
		return nil, Failed, err
	}
}

// Result is the verdict for one file.
type Result struct {
	Path    string
	Verdict Verdict
	// SHA is the SHA-256 of the file content (empty for NotGo).
	SHA string
	// Main is "module@version" of the main module, when known.
	Main string
	// Unreachable is set when Unverified because the database could not be
	// asked at all (as opposed to answering "no").
	Unreachable bool
	// Cached is set when the answer came from the verdict cache.
	Cached bool
	// Detail is one line of explanation; Bad names the modules at fault.
	Detail string
	Bad    []string
}

// MaxFile bounds what is hashed.
const MaxFile = 512 << 20

// Verifier verifies binaries. CacheDir holds VERIFIED verdicts keyed by the
// SHA-256 of the file content; nothing else is cached, so an unverified binary
// is asked again every time.
type Verifier struct {
	Source   Source
	CacheDir string
	// Info reads the build info; nil means debug/buildinfo.Read. A seam for
	// tests, which cannot make the go tool stamp arbitrary dependency hashes.
	Info func(io.ReaderAt) (*debug.BuildInfo, error)
	// MaxSize bounds what is hashed; 0 means MaxFile.
	MaxSize int64
	// Private lists the modules confirmed by rebuilding; nil trusts none.
	Private *PrivateConfig
	// Rebuilder does the rebuilding for them.
	Rebuilder *Rebuilder
}

// Verify returns the verdict for the file at path (symlinks are followed: what
// runs is the target).
func (v *Verifier) Verify(path string) (Result, error) {
	f, err := os.Open(path)
	if err != nil {
		return Result{Path: path}, err
	}
	defer f.Close()
	return v.verifyOpen(path, f)
}

// statOrIrregular is f.Stat, except that a failed Stat answers a non-nil,
// irregular FileInfo beside the error, so that no caller can dereference nil.
func statOrIrregular(f *os.File) (fs.FileInfo, error) {
	st, err := f.Stat()
	if err != nil {
		st = irregular{}
	}
	return st, err
}

type irregular struct{}

func (irregular) Name() string       { return "" }
func (irregular) Size() int64        { return 0 }
func (irregular) Mode() fs.FileMode  { return fs.ModeIrregular }
func (irregular) ModTime() time.Time { return time.Time{} }
func (irregular) IsDir() bool        { return false }
func (irregular) Sys() any           { return nil }

func (v *Verifier) verifyOpen(path string, f *os.File) (Result, error) {
	r := Result{Path: path}
	st, err := statOrIrregular(f)
	if err != nil {
		return r, err
	}
	if !st.Mode().IsRegular() {
		r.Verdict, r.Detail = NotGo, "not a regular file"
		return r, nil
	}
	// Build info first: it is cheap and rejects scripts and non-Go binaries
	// without hashing them.
	info := v.Info
	if info == nil {
		info = buildinfo.Read
	}
	bi, err := info(f)
	if err != nil {
		r.Verdict = NotGo
		r.Detail = "no Go build info"
		return r, nil
	}
	limit := v.MaxSize
	if limit == 0 {
		limit = MaxFile
	}
	if st.Size() > limit {
		r.Verdict, r.Detail = Unverified, fmt.Sprintf("larger than %d bytes, not hashed", limit)
		return r, nil
	}
	h := sha256.New()
	if _, err := io.Copy(h, io.NewSectionReader(f, 0, st.Size())); err != nil {
		return r, err
	}
	r.SHA = hex.EncodeToString(h.Sum(nil))
	r.Main = bi.Main.Path + "@" + bi.Main.Version

	if v.CacheDir != "" {
		if _, err := os.Stat(filepath.Join(v.CacheDir, "verified", r.SHA)); err == nil {
			r.Verdict, r.Cached = Verified, true
			return r, nil
		}
	}

	// A private module has no record in the database, ever: it is confirmed by
	// rebuilding it, before anything is asked of sum.golang.org about it.
	if prefix, ok := v.Private.Match(bi.Main.Path); ok {
		return v.verifyPrivate(r, bi, prefix), nil
	}

	mods := modules(bi)
	// `go install path@version` records the main module's h1; a build from a
	// working tree records "(devel)", or a VCS pseudo-version WITHOUT a sum
	// (measured on ~/.local/bin: fontcmp, glget, texmfwrap...). Neither has a
	// published hash to compare with.
	if bi.Main.Version == "" || bi.Main.Version == "(devel)" || bi.Main.Sum == "" {
		r.Verdict = NoSum
		r.Detail = "main module " + bi.Main.Version + " has no recorded h1: built from a working tree, nothing published to compare"
		return r, nil
	}

	c := v.confirm(mods)
	switch {
	case len(c.mismatch) > 0:
		r.Verdict, r.Bad = Mismatch, c.mismatch
		r.Detail = fmt.Sprintf("%d module(s) carry an h1 that sum.golang.org does not hold", len(c.mismatch))
	case len(c.unverified) > 0:
		r.Verdict, r.Bad = Unverified, c.unverified
		r.Unreachable = c.anyUnreachable && c.allUnreachable
		r.Detail = fmt.Sprintf("%d module(s) not confirmed by sum.golang.org", len(c.unverified))
		if c.firstErr != nil {
			r.Detail += ": " + oneLine(c.firstErr.Error())
		}
	default:
		r.Verdict = Verified
		r.Detail = fmt.Sprintf("%d module(s) confirmed", len(mods))
		v.remember("verified", r.SHA, r.Main)
	}
	return r, nil
}

// confirmation is what the checksum database said about a list of modules.
type confirmation struct {
	mismatch, unverified           []string
	anyUnreachable, allUnreachable bool
	firstErr                       error
}

// confirm asks the database about every module with a recorded hash.
func (v *Verifier) confirm(mods []debug.Module) confirmation {
	type out struct {
		status Status
		err    error
		lines  []string
	}
	outs := make([]out, len(mods))
	var wg sync.WaitGroup
	sem := make(chan struct{}, 8)
	for i, m := range mods {
		if m.Version == "" || m.Version == "(devel)" || m.Sum == "" {
			continue
		}
		wg.Add(1)
		sem <- struct{}{}
		go func() {
			defer wg.Done()
			defer func() { <-sem }()
			l, s, e := v.Source.Lookup(m.Path, m.Version)
			outs[i] = out{s, e, l}
		}()
	}
	wg.Wait()

	c := confirmation{allUnreachable: true}
	for i, m := range mods {
		id := m.Path + "@" + m.Version
		switch {
		case m.Version == "" || m.Version == "(devel)":
			c.unverified = append(c.unverified, id+" (local replacement or devel)")
			c.allUnreachable = false
		case m.Sum == "":
			c.unverified = append(c.unverified, id+" (no h1 recorded)")
			c.allUnreachable = false
		case outs[i].status != OK:
			c.unverified = append(c.unverified, id)
			if outs[i].status == Unreachable {
				c.anyUnreachable = true
			} else {
				c.allUnreachable = false
			}
			if c.firstErr == nil {
				c.firstErr = outs[i].err
			}
		case !hasHash(outs[i].lines, m):
			if len(outs[i].lines) == 0 {
				c.unverified = append(c.unverified, id+" (no record)")
				c.allUnreachable = false
			} else {
				c.mismatch = append(c.mismatch, id)
			}
		}
	}
	sort.Strings(c.mismatch)
	sort.Strings(c.unverified)
	return c
}

// verifyPrivate is the second trust anchor, for a main module the config lists:
// its dependencies go through the checksum database as ever, and the main
// module is confirmed by rebuilding it at a tag (see rebuild.go).
func (v *Verifier) verifyPrivate(r Result, bi *debug.BuildInfo, prefix string) Result {
	if v.CacheDir != "" {
		if _, err := os.Stat(filepath.Join(v.CacheDir, "rebuilt", r.SHA)); err == nil {
			r.Verdict, r.Cached = RebuiltOK, true
			return r
		}
	}
	// Dependencies: public ones are in the database. One the config lists is
	// covered by the byte-identical rebuild (the go command refuses it unless
	// the build can fetch it, and it cannot without relaxing sumdb). Any other
	// that the database does not know is a private dependency nobody vouches for.
	var deps []debug.Module
	for _, m := range modules(bi)[1:] {
		if _, own := v.Private.Match(m.Path); !own {
			deps = append(deps, m)
		}
	}
	c := v.confirm(deps)
	switch {
	case len(c.mismatch) > 0:
		r.Verdict, r.Bad = Mismatch, c.mismatch
		r.Detail = fmt.Sprintf("%d dependency module(s) carry an h1 that sum.golang.org does not hold", len(c.mismatch))
		return r
	case len(c.unverified) > 0:
		r.Bad = c.unverified
		r.Unreachable = c.anyUnreachable && c.allUnreachable
		if r.Unreachable {
			r.Verdict = Unverified
			r.Detail = "dependencies not confirmed: sum.golang.org unreachable"
		} else {
			r.Verdict = Unrebuildable
			r.Detail = fmt.Sprintf("%d dependency module(s) not confirmed by sum.golang.org: a private dependency must be listed in the private-module config", len(c.unverified))
		}
		return r
	}
	var rebuilder interface {
		Rebuild(*debug.BuildInfo, string, string) RebuildResult
	} = noRebuilder{}
	if v.Rebuilder != nil {
		rebuilder = v.Rebuilder
	}
	rb := rebuilder.Rebuild(bi, prefix, r.SHA)
	r.Detail = rb.Detail
	switch {
	case rb.OK:
		r.Verdict = RebuiltOK
		v.remember("rebuilt", r.SHA, r.Main)
	case rb.Mismatch:
		r.Verdict = RebuildMismatch
	case rb.Unreachable:
		r.Verdict, r.Unreachable = Unrebuildable, true
	default:
		r.Verdict = Unrebuildable
	}
	return r
}

// noRebuilder stands in when a Verifier has none: nothing is rebuilt, so
// nothing is confirmed.
type noRebuilder struct{}

func (noRebuilder) Rebuild(*debug.BuildInfo, string, string) RebuildResult {
	return RebuildResult{Detail: "no rebuilder configured"}
}

// modules lists the main module and dependencies as the checksum database must
// confirm them. A replace directive substitutes the replacement, which is what
// was compiled.
func modules(bi *debug.BuildInfo) []debug.Module {
	out := []debug.Module{bi.Main}
	for _, d := range bi.Deps {
		if d.Replace != nil {
			d = d.Replace
		}
		out = append(out, *d)
	}
	for i := range out {
		// A replacement by path (./local) has no version: module.CheckPath
		// would refuse it anyway, and the loop above reports it.
		if out[i].Version != "" && module.CheckPath(out[i].Path) != nil {
			out[i].Sum = ""
		}
	}
	return out
}

// hasHash reports whether one of the database's lines for the version is
// exactly the module's zip hash.
func hasHash(lines []string, m debug.Module) bool {
	for _, l := range lines {
		f := strings.Fields(l)
		if len(f) == 3 && f[0] == m.Path && f[1] == m.Version && f[2] == m.Sum {
			return true
		}
	}
	return false
}

func oneLine(s string) string {
	s = strings.Join(strings.Fields(s), " ")
	if len(s) > 200 {
		s = s[:200] + "..."
	}
	return s
}

// remember records a POSITIVE verdict only, in the directory named for it.
func (v *Verifier) remember(kind, sha, main string) {
	if v.CacheDir == "" {
		return
	}
	_ = writeAtomic(filepath.Join(v.CacheDir, kind, sha), []byte(main+"\n"))
}
