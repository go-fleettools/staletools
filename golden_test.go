package main

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"testing"
)

// The CLI's output is a contract: the staleness package was extracted from
// this file's package and the bytes below must not move. Regenerate ONLY on
// purpose: UPDATE_GOLDEN=1 go test -run TestCLIOutputGolden
func TestCLIOutputGolden(t *testing.T) {
	hooks := filepath.Join(t.TempDir(), "hooks")
	local := filepath.Join(t.TempDir(), "local")
	other := filepath.Join(t.TempDir(), "other")
	tools := []tool{
		{name: "deadcode", dir: local, path: "golang.org/x/tools/cmd/deadcode", goVersion: "go1.26.2", mod: "golang.org/x/tools", modVersion: "v0.30.0", readsSource: true},
		{name: "gofmt2", dir: local, path: "example.com/gofmt2", goVersion: "go1.27.4", mod: "example.com/gofmt2", modVersion: "v1.0.0"},
		{name: "gitpush", dir: local, path: "example.com/gitsafe/cmd/gitpush", goVersion: "go1.27.4", mod: "example.com/gitsafe", modVersion: "v0.9.0"},
		{name: "gitpush", dir: other, path: "example.com/gitsafe/cmd/gitpush", goVersion: "go1.26.0", mod: "example.com/gitsafe", modVersion: "v0.6.3"},
		{name: "pre-push", dir: hooks, path: "example.com/gitsafe/cmd/guard", goVersion: "go1.27.4", mod: "example.com/gitsafe", modVersion: "v0.3.2"},
		{name: "wip", dir: local, path: "example.com/wip", goVersion: "go1.27.4", mod: "example.com/wip", modVersion: "v0.0.0-20261009191519-0b2875c39dba"},
		{name: "mute", dir: local, path: "example.com/mute", goVersion: "go1.27.4", mod: "example.com/mute", modVersion: "v1.0.0"},
	}
	rels := map[string]release{
		"example.com/gitsafe": {Mod: "example.com/gitsafe", Latest: "v0.10.0",
			Versions: []string{"v0.3.2", "v0.6.3", "v0.9.0", "v0.10.0"}},
		"example.com/gofmt2": {Mod: "example.com/gofmt2", Latest: "v1.0.0", Versions: []string{"v1.0.0"}},
		"example.com/wip":    {Mod: "example.com/wip", Latest: "v0.1.0", Versions: []string{"v0.1.0"}},
		"example.com/mute":   {Mod: "example.com/mute", Err: errors.New("no network")},
		"golang.org/x/tools": {Mod: "golang.org/x/tools", Latest: "v0.31.0", Versions: []string{"v0.30.0", "v0.31.0"}},
	}
	var buf bytes.Buffer
	problem := report(&buf, tools, "go1.27.1", true, false)
	buf.WriteString("--- releases ---\n")
	rp := reportReleasesWith(&buf, tools, func(m string) release { return rels[m] }, hooks, nil)
	if !problem || !rp {
		t.Errorf("problem=%v releasesProblem=%v, want both true", problem, rp)
	}
	got := scrub(buf.Bytes(), hooks, local, other)
	f := filepath.Join("testdata", "cli_output.golden")
	if os.Getenv("UPDATE_GOLDEN") != "" {
		if err := os.MkdirAll("testdata", 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(f, got, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	want, err := os.ReadFile(f)
	if err != nil {
		t.Fatal(err)
	}
	if runtime.GOOS == "windows" {
		// A checkout may turn the file's line ends into CRLF, and paths print
		// with backslashes: neither is what the golden holds.
		want = bytes.ReplaceAll(want, []byte("\r\n"), []byte("\n"))
		got = bytes.ReplaceAll(got, []byte(`\`), []byte("/"))
	}
	if !bytes.Equal(got, want) {
		t.Errorf("CLI output changed.\n--- got ---\n%s\n--- want ---\n%s", got, want)
	}
}

// scrub replaces the per-run temp directories by stable names.
func scrub(b []byte, hooks, local, other string) []byte {
	for _, p := range [][2]string{{hooks, "<hooks>"}, {local, "<local>"}, {other, "<other>"}} {
		b = bytes.ReplaceAll(b, []byte(p[0]), []byte(p[1]))
	}
	return b
}
