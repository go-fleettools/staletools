package sumverify

import (
	"io"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"runtime/debug"
	"strings"
	"testing"
)

func TestParseHookInput(t *testing.T) {
	cmd, err := ParseHookInput(strings.NewReader(`{"tool_name":"Bash","tool_input":{"command":"ls"}}`))
	if err != nil || cmd != "ls" {
		t.Fatalf("%q %v", cmd, err)
	}
	if cmd, _ := ParseHookInput(strings.NewReader(`{"tool_name":"Read","tool_input":{"command":"ls"}}`)); cmd != "" {
		t.Fatal("non-Bash accepted")
	}
	if _, err := ParseHookInput(strings.NewReader(`not json`)); err == nil {
		t.Fatal("garbage accepted")
	}
	if _, err := ParseHookInput(strings.NewReader(strings.Repeat(" ", maxStdin+5))); err == nil {
		t.Fatal("oversized stdin accepted")
	}
}

func TestPrograms(t *testing.T) {
	home := t.TempDir()
	bin := filepath.Join(home, ".local", "bin")
	os.MkdirAll(bin, 0o755)
	for _, n := range []string{"gitpush", "agentsync", "other"} {
		os.WriteFile(filepath.Join(bin, n), []byte("x"), 0o755)
	}
	gp, as, ot := filepath.Join(bin, "gitpush"), filepath.Join(bin, "agentsync"), filepath.Join(bin, "other")
	cases := []struct {
		cmd  string
		want []string
	}{
		{"gitpush origin main", []string{gp}},
		{"cd x && gitpush && agentsync claim", []string{gp, as}},
		{"FOO=1 BAR='a b' gitpush", []string{gp}},
		{"env -i sudo gitpush", []string{gp}},
		{"~/.local/bin/gitpush x", []string{gp}},
		{"$HOME/.local/bin/gitpush", []string{gp}},
		{"echo $(agentsync claim) | other", []string{as, ot}},
		{"x=`gitpush`", []string{gp}},
		{"bash -c 'gitpush; other'", []string{gp, ot}},
		{"'gitpush' a", []string{gp}},
		{"echo gitpush", nil},
		{"ls /etc/passwd", nil},
		{"/usr/bin/gitpush", nil},
		{"$X/gitpush", nil},
		{"", nil},
	}
	for _, c := range cases {
		got := Programs(c.cmd, bin, home)
		if !reflect.DeepEqual(got, c.want) {
			t.Errorf("%q: got %v want %v", c.cmd, got, c.want)
		}
	}
}

func TestDecide(t *testing.T) {
	db := newFakeDB(t)
	db.known["example.com/tool v1.0.0"] = hGood
	db.known["example.com/dep v1.2.3"] = hGood
	home := t.TempDir()
	bin := filepath.Join(home, ".local", "bin")
	os.MkdirAll(bin, 0o755)
	os.WriteFile(filepath.Join(bin, "tool"), []byte("x"), 0o755)

	run := func(bi *debug.BuildInfo) Decision {
		v := db.verifier(t, bi)
		return v.Decide("tool --flag", bin, home)
	}
	if d := run(info("v1.0.0", "v1.2.3", hGood)); d.Deny || len(d.Notes) != 0 {
		t.Fatalf("verified: %+v", d)
	}
	if d := run(info("v1.0.0", "v1.2.3", hOther)); !d.Deny || !strings.Contains(d.Reason, "NOT the binary") {
		t.Fatalf("mismatch: %+v", d)
	}
	if d := run(info("v1.0.0", "v1.2.9", hGood)); !d.Deny || !strings.Contains(d.Reason, "before sum.golang.org could verify") {
		t.Fatalf("unverified: %+v", d)
	}
	// NOSUM was allow+note; with a second anchor for private modules, a binary
	// that has neither is refused.
	if d := run(info("(devel)", "v1.2.3", hGood)); !d.Deny || !strings.Contains(d.Reason, "no trust anchor") {
		t.Fatalf("nosum: %+v", d)
	}
	// Cannot read the database at all: the hook allows and says so.
	db.srv.Close()
	db.ops.Dir = t.TempDir() // nothing cached either
	if d := run(info("v1.0.0", "v1.2.3", hGood)); d.Deny || len(d.Notes) != 1 || !strings.Contains(d.Notes[0], "unreachable") {
		t.Fatalf("unreachable: %+v", d)
	}
	// Cannot read the file: allowed, noted. (Windows has no mode 000.)
	if runtime.GOOS == "windows" {
		return
	}
	v := &Verifier{Info: func(io.ReaderAt) (*debug.BuildInfo, error) { return nil, nil }}
	os.Chmod(filepath.Join(bin, "tool"), 0o000)
	defer os.Chmod(filepath.Join(bin, "tool"), 0o755)
	if d := v.Decide("tool", bin, home); d.Deny {
		t.Fatalf("unreadable file denied: %+v", d)
	}
}

func FuzzParseHookInput(f *testing.F) {
	f.Add(`{"tool_name":"Bash","tool_input":{"command":"gitpush"}}`)
	f.Add(`{"tool_name":"Bash","tool_input":{"command":123}}`)
	f.Add(`{`)
	f.Add(``)
	f.Fuzz(func(t *testing.T, s string) {
		ParseHookInput(strings.NewReader(s))
	})
}

func FuzzPrograms(f *testing.F) {
	f.Add("env FOO=1 bash -c 'gitpush; $(x)' | `y` &")
	f.Add("'unterminated \"")
	f.Add("\\")
	f.Add("$(")
	f.Fuzz(func(t *testing.T, s string) {
		Programs(s, "/nonexistent/bin", "/nonexistent")
	})
}
