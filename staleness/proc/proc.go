// Package proc finds processes that still run a binary which has since been
// replaced on disk.
//
// `go install` writes a new file; a process started before that keeps running
// the old one, and nothing looks wrong. A process whose executable lies under
// one of the watched directories and whose start time precedes that file's
// modification time is running the previous build.
//
// Everything here is read-only: nothing is signalled, restarted or opened
// for writing, and the listing is bounded ([MaxProcesses]).
package proc

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"
)

// MaxProcesses bounds how many processes a listing returns.
const MaxProcesses = 200000

// ErrNotMeasured means this platform cannot list processes. It is not "no
// process is stale".
var ErrNotMeasured = errors.New("process listing not measured on this platform")

// Process is one running process.
type Process struct {
	PID   int
	Exe   string // path the process was executed from
	Start time.Time
}

// Listing is what a [Lister] saw.
type Listing struct {
	Processes []Process
	// Unreadable counts processes that exist but whose executable could not
	// be read (typically other users'). They are not "fine", they are unseen.
	Unreadable int
	// Truncated is true when [MaxProcesses] cut the listing.
	Truncated bool
}

// Lister lists processes. Tests inject a fake.
type Lister interface {
	List(ctx context.Context) (Listing, error)
}

// Stale is a process running a replaced file.
type Stale struct {
	Process
	// BinaryModified is the modification time of the file now at Exe.
	BinaryModified time.Time
}

// Replaced returns the processes whose executable is under one of dirs and
// started before the file at that path was last modified. modTime is the
// stat; an error (file gone) leaves that process out. Results are ordered by
// start time, then PID.
func Replaced(procs []Process, dirs []string, modTime func(path string) (time.Time, error)) []Stale {
	var out []Stale
	for _, p := range procs {
		if p.Exe == "" || !under(p.Exe, dirs) {
			continue
		}
		mt, err := modTime(p.Exe)
		if err != nil || !p.Start.Before(mt) {
			continue
		}
		out = append(out, Stale{Process: p, BinaryModified: mt})
	}
	sort.Slice(out, func(i, j int) bool {
		if !out[i].Start.Equal(out[j].Start) {
			return out[i].Start.Before(out[j].Start)
		}
		return out[i].PID < out[j].PID
	})
	return out
}

// under reports whether path is strictly inside one of dirs, by path
// components (so /a/bin2/x is not under /a/bin).
func under(path string, dirs []string) bool {
	path = filepath.Clean(path)
	for _, d := range dirs {
		d = filepath.Clean(d) // "" becomes ".", which no cleaned path is under
		if strings.HasPrefix(path, d+string(filepath.Separator)) {
			return true
		}
	}
	return false
}

// StatModTime is the real modTime argument for [Replaced]: it follows
// symlinks, so a process started through one is judged by the file it names.
func StatModTime(p string) (time.Time, error) {
	fi, err := os.Stat(p)
	if err != nil {
		return time.Time{}, err
	}
	return fi.ModTime(), nil
}
