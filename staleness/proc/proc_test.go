package proc

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"testing"
	"time"
)

var t0 = time.Date(2026, 11, 29, 10, 0, 0, 0, time.UTC)

func TestReplacedFindsProcessesStartedBeforeTheirFileChanged(t *testing.T) {
	bin := "/home/u/.local/bin"
	mod := map[string]time.Time{
		bin + "/old":      t0.Add(time.Hour),  // replaced an hour after start
		bin + "/same":     t0,                 // not after
		bin + "/new":      t0.Add(-time.Hour), // file older than the process
		bin + "/old2":     t0.Add(2 * time.Hour),
		"/usr/bin/other":  t0.Add(time.Hour),
		bin + "2/sibling": t0.Add(time.Hour),
	}
	procs := []Process{
		{PID: 5, Exe: bin + "/old2", Start: t0.Add(-time.Minute)},
		{PID: 1, Exe: bin + "/old", Start: t0},
		{PID: 2, Exe: bin + "/same", Start: t0},
		{PID: 3, Exe: bin + "/new", Start: t0},
		{PID: 4, Exe: bin + "/gone", Start: t0}, // stat fails: left out
		{PID: 6, Exe: "/usr/bin/other", Start: t0},
		{PID: 7, Exe: bin + "2/sibling", Start: t0}, // /bin2 is not under /bin
		{PID: 8, Exe: "", Start: t0},
		{PID: 9, Exe: bin, Start: t0}, // the directory itself is not under it
	}
	stat := func(p string) (time.Time, error) {
		if m, ok := mod[p]; ok {
			return m, nil
		}
		return time.Time{}, os.ErrNotExist
	}
	got := Replaced(procs, []string{bin + "/", ""}, stat)
	if len(got) != 2 || got[0].PID != 5 || got[1].PID != 1 {
		t.Fatalf("got %+v, want pids 5 then 1 (ordered by start, not by pid)", got)
	}
	if !got[1].BinaryModified.Equal(t0.Add(time.Hour)) {
		t.Errorf("BinaryModified = %v", got[0].BinaryModified)
	}
}

func TestReplacedOrdersTiesByPID(t *testing.T) {
	d := "/d"
	stat := func(string) (time.Time, error) { return t0.Add(time.Hour), nil }
	in := []Process{{PID: 9, Exe: "/d/a", Start: t0}, {PID: 3, Exe: "/d/b", Start: t0},
		{PID: 7, Exe: "/d/c", Start: t0}, {PID: 1, Exe: "/d/d", Start: t0}}
	got := Replaced(in, []string{d}, stat)
	if len(got) != 4 || got[0].PID != 1 || got[1].PID != 3 || got[2].PID != 7 || got[3].PID != 9 {
		t.Errorf("%+v", got)
	}
}

func TestStatModTimeFollowsASymlink(t *testing.T) {
	dir := t.TempDir()
	real := filepath.Join(dir, "real")
	if err := os.WriteFile(real, []byte("x"), 0o755); err != nil {
		t.Fatal(err)
	}
	want := t0
	if err := os.Chtimes(real, want, want); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(dir, "link")
	if err := os.Symlink(real, link); err != nil {
		t.Skip(err)
	}
	got, err := StatModTime(link)
	if err != nil || !got.Equal(want) {
		t.Errorf("%v %v", got, err)
	}
	if _, err := StatModTime(filepath.Join(dir, "nope")); err == nil {
		t.Error("a missing file has no mtime")
	}
}

func TestExecPath(t *testing.T) {
	cases := []struct {
		in   []byte
		want string
		ok   bool
	}{
		{append([]byte{2, 0, 0, 0}, []byte("/bin/ls\x00\x00\x00ls\x00-l\x00")...), "/bin/ls", true},
		{[]byte{2, 0, 0, 0, '/', 'x'}, "", false}, // no terminator
		{[]byte{2, 0, 0, 0, 0, 'x'}, "", false},   // empty path
		{[]byte{2, 0, 0}, "", false},
		{nil, "", false},
	}
	for _, c := range cases {
		got, ok := execPath(c.in)
		if got != c.want || ok != c.ok {
			t.Errorf("%q: got %q,%v", c.in, got, ok)
		}
	}
}

func FuzzExecPath(f *testing.F) {
	f.Add([]byte{2, 0, 0, 0, '/', 'x', 0})
	f.Add([]byte{})
	f.Fuzz(func(t *testing.T, b []byte) {
		if s, ok := execPath(b); ok && s == "" {
			t.Error("ok with an empty path")
		}
	})
}

// A fake lister is the seam agentscope injects.
type fake struct {
	l   Listing
	err error
}

func (f fake) List(context.Context) (Listing, error) { return f.l, f.err }

func TestListerInterfaceCarriesWhatWasNotSeen(t *testing.T) {
	var l Lister = fake{l: Listing{Unreadable: 3, Truncated: true}}
	got, err := l.List(context.Background())
	if err != nil || got.Unreadable != 3 || !got.Truncated {
		t.Errorf("%+v %v", got, err)
	}
}

func TestSystemListsThisProcessOrSaysNotMeasured(t *testing.T) {
	got, err := System().List(context.Background())
	if runtime.GOOS != "darwin" {
		if !errors.Is(err, ErrNotMeasured) {
			t.Fatalf("err = %v, want ErrNotMeasured", err)
		}
		return
	}
	if err != nil {
		t.Fatal(err)
	}
	exe, err := os.Executable()
	if err != nil {
		t.Skip(err)
	}
	want, _ := filepath.EvalSymlinks(exe)
	for _, p := range got.Processes {
		if p.PID != os.Getpid() {
			continue
		}
		have, _ := filepath.EvalSymlinks(p.Exe)
		if have != want {
			t.Errorf("exe = %q, want %q", have, want)
		}
		if p.Start.After(time.Now()) || time.Since(p.Start) > 24*time.Hour {
			t.Errorf("start = %v", p.Start)
		}
		return
	}
	t.Errorf("own pid %d not among %d processes (%d unreadable)", os.Getpid(), len(got.Processes), got.Unreadable)
}

func TestSystemHonoursACancelledContext(t *testing.T) {
	if runtime.GOOS != "darwin" {
		t.Skip("darwin lister")
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := System().List(ctx); !errors.Is(err, context.Canceled) {
		t.Errorf("err = %v", err)
	}
}
