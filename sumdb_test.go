package main

import (
	"bytes"
	"io"
	"os"
	"path/filepath"
	"runtime/debug"
	"strings"
	"testing"

	"github.com/go-fleettools/staletools/sumverify"
)

// stubSource answers from a table: "path version" -> h1.
type stubSource map[string]string

func (s stubSource) Lookup(path, vers string) ([]string, sumverify.Status, error) {
	h, ok := s[path+" "+vers]
	if !ok {
		return nil, sumverify.NotFound, os.ErrNotExist
	}
	return []string{path + " " + vers + " " + h}, sumverify.OK, nil
}

func useVerifier(t *testing.T, src stubSource, infoFor func(string) *debug.BuildInfo) {
	t.Helper()
	old := newSumVerifier
	t.Cleanup(func() { newSumVerifier = old })
	newSumVerifier = func() (*sumverify.Verifier, error) {
		return &sumverify.Verifier{Source: src, CacheDir: t.TempDir(),
			Info: func(r io.ReaderAt) (*debug.BuildInfo, error) {
				b := make([]byte, 16)
				n, _ := r.ReadAt(b, 0)
				if !strings.HasPrefix(string(b[:n]), "GO:") {
					return nil, io.EOF
				}
				return infoFor(strings.TrimSpace(string(b[3:n]))), nil
			}}, nil
	}
}

func bi(version, sum string) *debug.BuildInfo {
	return &debug.BuildInfo{Main: debug.Module{Path: "example.com/tool", Version: version, Sum: sum}}
}

func TestSumdbCheckExitCodes(t *testing.T) {
	dir := t.TempDir()
	os.WriteFile(filepath.Join(dir, "script"), []byte("#!/bin/sh\n"), 0o755)
	os.WriteFile(filepath.Join(dir, "good"), []byte("GO:v1.0.0"), 0o755)
	useVerifier(t, stubSource{"example.com/tool v1.0.0": "h1:a", "example.com/tool v2.0.0": "h1:b"},
		func(v string) *debug.BuildInfo {
			if v == "devel" {
				return bi("(devel)", "")
			}
			return bi(v, "h1:a")
		})
	run := func() (int, string) {
		var out, errb bytes.Buffer
		code := sumdbCheck([]string{dir}, &out, &errb)
		return code, out.String()
	}
	if code, out := run(); code != 0 || !strings.Contains(out, "1 VERIFIED") || !strings.Contains(out, "1 not Go") {
		t.Fatalf("all verified: %d\n%s", code, out)
	}
	os.WriteFile(filepath.Join(dir, "wc"), []byte("GO:devel"), 0o755)
	if code, out := run(); code != 1 || !strings.Contains(out, "NOSUM") || !strings.Contains(out, "NOT VERIFIED: [wc]") {
		t.Fatalf("nosum: %d\n%s", code, out)
	}
	os.Remove(filepath.Join(dir, "wc"))
	os.WriteFile(filepath.Join(dir, "unpub"), []byte("GO:v3.0.0"), 0o755)
	if code, out := run(); code != 1 || !strings.Contains(out, "NOT VERIFIED: [unpub]") || !strings.Contains(out, "remedy") {
		t.Fatalf("unverified: %d\n%s", code, out)
	}
	os.WriteFile(filepath.Join(dir, "evil"), []byte("GO:v2.0.0"), 0o755) // h1:a, database says h1:b
	if code, out := run(); code != 1 || !strings.Contains(out, "MISMATCH") || !strings.Contains(out, "[evil unpub]") {
		t.Fatalf("mismatch: %d\n%s", code, out)
	}
	var out, errb bytes.Buffer
	if code := sumdbCheck([]string{filepath.Join(dir, "missing")}, &out, &errb); code != 2 {
		t.Fatalf("missing dir: %d", code)
	}
	empty := t.TempDir()
	if code := sumdbCheck([]string{empty}, &out, &errb); code != 1 {
		t.Fatalf("empty dir passed: %d", code)
	}
}

var realNewSumVerifier = newSumVerifier

// Everything the commands cannot read is reported, never turned into a pass.
func TestSumdbUnreadable(t *testing.T) {
	t.Setenv("HOME", "")
	t.Setenv("USERPROFILE", "")
	t.Setenv("XDG_CACHE_HOME", "")
	t.Setenv("LocalAppData", "")
	if _, err := realNewSumVerifier(); err == nil {
		t.Fatal("verifier built without a cache directory")
	}
	var out, errb bytes.Buffer
	if code := sumdbCheck(nil, &out, &errb); code != 2 || !strings.Contains(errb.String(), "is not defined") {
		t.Fatalf("no home, no dir: %d %q", code, errb.String())
	}
	errb.Reset()
	if code := sumdbHook(strings.NewReader(`{"tool_name":"Bash","tool_input":{"command":"x"}}`), &out, &errb); code != 0 ||
		out.Len() != 0 || !strings.Contains(errb.String(), "(allowed)") || !strings.Contains(errb.String(), "is not defined") {
		t.Fatalf("hook without home: %d %q %q", code, out.String(), errb.String())
	}
}

// The home error alone must refuse: the verifier here is fine, so only the
// home lookup can produce the message.
func TestSumdbNoHomeWithWorkingVerifier(t *testing.T) {
	useVerifier(t, stubSource{}, func(string) *debug.BuildInfo { return bi("v1.0.0", "h1:a") })
	t.Setenv("HOME", "")
	t.Setenv("USERPROFILE", "")
	var out, errb bytes.Buffer
	if code := sumdbCheck(nil, &out, &errb); code != 2 || !strings.Contains(errb.String(), "is not defined") {
		t.Fatalf("check: %d %q", code, errb.String())
	}
	errb.Reset()
	if code := sumdbHook(strings.NewReader(`{"tool_name":"Bash","tool_input":{"command":"x"}}`), &out, &errb); code != 0 ||
		out.Len() != 0 || !strings.Contains(errb.String(), "is not defined") {
		t.Fatalf("hook: %d %q %q", code, out.String(), errb.String())
	}
}

func TestSumdbVerifierFailure(t *testing.T) {
	old := newSumVerifier
	t.Cleanup(func() { newSumVerifier = old })
	newSumVerifier = func() (*sumverify.Verifier, error) { return nil, os.ErrPermission }
	var out, errb bytes.Buffer
	if code := sumdbCheck([]string{t.TempDir()}, &out, &errb); code != 2 {
		t.Fatalf("check: %d", code)
	}
	t.Setenv("HOME", t.TempDir())
	errb.Reset()
	if code := sumdbHook(strings.NewReader(`{"tool_name":"Bash","tool_input":{"command":"x"}}`), &out, &errb); code != 0 ||
		out.Len() != 0 || !strings.Contains(errb.String(), "(allowed)") {
		t.Fatalf("hook: %d %q %q", code, out.String(), errb.String())
	}
}

// Not a Bash call: the hook must not even build a verifier.
func TestSumdbHookIgnoresOtherTools(t *testing.T) {
	old := newSumVerifier
	t.Cleanup(func() { newSumVerifier = old })
	newSumVerifier = func() (*sumverify.Verifier, error) {
		t.Fatal("verifier built for a non-Bash call")
		return nil, nil
	}
	var out, errb bytes.Buffer
	if code := sumdbHook(strings.NewReader(`{"tool_name":"Read","tool_input":{"command":"gitpush"}}`), &out, &errb); code != 0 ||
		out.Len() != 0 || errb.Len() != 0 {
		t.Fatalf("%d %q %q", code, out.String(), errb.String())
	}
}

func TestSumdbHook(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home) // os.UserHomeDir on Windows
	bin := filepath.Join(home, ".local", "bin")
	os.MkdirAll(bin, 0o755)
	os.WriteFile(filepath.Join(bin, "evil"), []byte("GO:v2.0.0"), 0o755)
	os.WriteFile(filepath.Join(bin, "good"), []byte("GO:v1.0.0"), 0o755)
	useVerifier(t, stubSource{"example.com/tool v1.0.0": "h1:a", "example.com/tool v2.0.0": "h1:b"},
		func(v string) *debug.BuildInfo { return bi(v, "h1:a") })

	hook := func(in string) (int, string, string) {
		var out, errb bytes.Buffer
		code := sumdbHook(strings.NewReader(in), &out, &errb)
		return code, out.String(), errb.String()
	}
	if code, out, _ := hook(`{"tool_name":"Bash","tool_input":{"command":"good x && ls"}}`); code != 0 || out != "" {
		t.Fatalf("good: %d %q", code, out)
	}
	code, out, _ := hook(`{"tool_name":"Bash","tool_input":{"command":"cd / && evil"}}`)
	if code != 0 || !strings.Contains(out, `"permissionDecision":"deny"`) || !strings.Contains(out, "NOT the binary") {
		t.Fatalf("evil: %d %q", code, out)
	}
	code, out, errb := hook(`garbage`)
	if code != 0 || out != "" || !strings.Contains(errb, "allowed") {
		t.Fatalf("garbage: %d %q %q", code, out, errb)
	}
}
