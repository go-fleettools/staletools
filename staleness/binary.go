// Package staleness answers, read-only, two questions about the Go tools
// installed on a machine: is this binary an older release of itself, and is
// anything still running a file that has since been replaced.
//
// It was `package main` of staletools; agentscope's "tools" diagnostic needs
// the same answers without shelling out.
//
// # What it touches
//
//   - The filesystem: only the directories it is given, regular files only,
//     files over [MaxBinarySize] skipped, symlinks followed only when their
//     target stays under the user's home.
//   - The network: the Go module proxy only ($GOPROXY, default
//     proxy.golang.org), see [Latest]. Never GitHub.
//   - Nothing is written except the proxy cache, and nothing is signalled.
//
// Build information is read with [debug/buildinfo]
// (https://pkg.go.dev/debug/buildinfo): the same record `go version -m`
// prints.
package staleness

import (
	"debug/buildinfo"
	"errors"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"
)

// MaxBinarySize is the largest file Scan will open. A bound, not a judgement:
// nothing in a bin directory that holds a Go tool is this large, and a
// directory that is not what it seems must not make the scan read gigabytes.
const MaxBinarySize = 256 << 20

// Binary is one installed Go executable.
type Binary struct {
	Name string // file name, as it is run
	Dir  string // the directory it was found in, as given to Scan
	Path string // import path of the main package (bi.Path)

	GoVersion string // toolchain that built it

	// Module and ModVersion are the MODULE the command came from, which is
	// what the proxy can be asked about; Path names no version. Sum is the
	// go.sum hash of that module version and is EMPTY when the binary was
	// built from a local checkout rather than installed from the proxy.
	Module, ModVersion, Sum string

	ReadsSource bool // imports a Go source reader (x/tools and kin)

	ModTime time.Time // of the file on disk, after symlinks
	Size    int64
}

// BuiltLocally reports that the binary carries no module sum, or a version
// the proxy cannot know: it was built from a working tree, not installed from
// a release. Its version string cannot be compared with anything.
func (b Binary) BuiltLocally() bool {
	switch b.ModVersion {
	case "", "(devel)":
		return true
	}
	return b.Sum == ""
}

// sourceReaders are the modules a tool must import to parse Go source.
// go/types and go/parser are in the standard library and leave no trace in
// the module list, which is why the signal is these.
var sourceReaders = []string{
	"golang.org/x/tools",
	"honnef.co/go/tools",
	"github.com/golangci/golangci-lint",
	"mvdan.cc/gofumpt",
}

// ReadsGoSource reports whether a dependency list belongs to a tool that
// parses Go source. A prefix match WITH the slash: "golang.org/x/tools"
// matches "golang.org/x/tools/gopls" and not "golang.org/x/toolsomething".
func ReadsGoSource(deps []string) bool {
	for _, d := range deps {
		for _, m := range sourceReaders {
			if d == m || strings.HasPrefix(d, m+"/") {
				return true
			}
		}
	}
	return false
}

// Read extracts the Binary fields from an executable's contents. It is the
// parsing surface a fuzzer drives: whatever the bytes are, it returns an
// error or a Binary, never panics. name and dir are carried through.
func Read(r io.ReaderAt, name, dir string) (Binary, error) {
	bi, err := buildinfo.Read(r)
	if err != nil {
		return Binary{}, err
	}
	b := Binary{Name: name, Dir: dir, Path: bi.Path, GoVersion: bi.GoVersion,
		Module: bi.Main.Path, ModVersion: bi.Main.Version, Sum: bi.Main.Sum}
	deps := make([]string, 0, len(bi.Deps))
	for _, d := range bi.Deps {
		deps = append(deps, d.Path)
	}
	b.ReadsSource = ReadsGoSource(deps)
	return b, nil
}

// ScanOptions bounds a scan.
type ScanOptions struct {
	// Home is the directory symlink targets must stay under. Empty means no
	// symlink is followed.
	Home string
	// MaxSize overrides [MaxBinarySize] when positive.
	MaxSize int64
}

// DefaultScanOptions uses the user's home directory.
func DefaultScanOptions() ScanOptions {
	home, _ := os.UserHomeDir()
	return ScanOptions{Home: home}
}

// Scan reads the build info of every Go executable in each directory, sorted
// by name then directory.
//
// A file that is not a Go binary is skipped in silence: these directories
// hold shell scripts too, and complaining about each would bury the answer.
// A directory that does not exist is skipped: not every machine has both
// $GOBIN and ~/.local/bin. Any other failure to list a directory is an error.
func Scan(dirs []string) ([]Binary, error) {
	return ScanWith(dirs, DefaultScanOptions())
}

// ScanWith is Scan with explicit bounds.
func ScanWith(dirs []string, opt ScanOptions) ([]Binary, error) {
	max := opt.MaxSize
	if max <= 0 {
		max = MaxBinarySize
	}
	home := ""
	if opt.Home != "" {
		if h, err := filepath.EvalSymlinks(opt.Home); err == nil {
			home = h
		}
	}
	var out []Binary
	for _, dir := range dirs {
		entries, err := os.ReadDir(dir)
		if errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if err != nil {
			return nil, err
		}
		for _, e := range entries {
			// A directory (or a symlink to one) is not regular, and
			// readOne leaves it out, like any file that is not a Go binary.
			b, err := readOne(filepath.Join(dir, e.Name()), e, dir, home, max)
			if err != nil {
				continue
			}
			out = append(out, b)
		}
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Name != out[j].Name {
			return out[i].Name < out[j].Name
		}
		return out[i].Dir < out[j].Dir
	})
	return out, nil
}

var errRefused = errors.New("not a candidate")

// readOne reads one directory entry, or says why it is not a Go binary. Any
// error means "skip it".
func readOne(p string, e fs.DirEntry, dir, home string, max int64) (Binary, error) {
	real, err := resolve(p, e, home)
	var st fs.FileInfo
	if err == nil {
		st, err = os.Stat(real)
	}
	if err != nil || !st.Mode().IsRegular() || st.Size() > max {
		return Binary{}, errRefused
	}
	f, err := os.Open(real)
	var b Binary
	if err == nil {
		b, err = Read(f, e.Name(), dir)
		f.Close()
	}
	if err != nil {
		return Binary{}, err
	}
	b.ModTime, b.Size = st.ModTime(), st.Size()
	return b, nil
}

// resolve returns the file to open for a directory entry. A symlink is kept
// only if its fully resolved target stays under home. With no home,
// filepath.Rel(".", absolute) is an error, so no symlink survives.
func resolve(p string, e fs.DirEntry, home string) (string, error) {
	if e.Type()&fs.ModeSymlink == 0 {
		return p, nil
	}
	t, err := filepath.EvalSymlinks(p)
	var rel string
	if err == nil {
		rel, err = filepath.Rel(home, t)
	}
	if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return "", errRefused
	}
	return t, nil
}
