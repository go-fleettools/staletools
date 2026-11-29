package main

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"runtime/debug"
	"strings"
	"testing"

	"github.com/go-fleettools/staletools/sumverify"
)

func stubInstall(t *testing.T, dest string, err error) {
	t.Helper()
	old := installBuild
	t.Cleanup(func() { installBuild = old })
	installBuild = func(*sumverify.Verifier, string, string, string) (string, error) { return dest, err }
}

func TestInstallPrivateRefusals(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	useVerifier(t, stubSource{}, func(string) *debug.BuildInfo { return bi("(devel)", "") })

	for _, spec := range []string{"", "nope", "@v1", "a/b/c@", "a/b/c@v1@v2"} {
		var out, errb bytes.Buffer
		if code := installPrivate(spec, &out, &errb); code != 2 || !strings.Contains(errb.String(), "want <module>/<cmd>@<tag>") {
			t.Errorf("%q: %d %q", spec, code, errb.String())
		}
	}

	// the build itself fails: exit 1, the reason on stderr
	stubInstall(t, "", errors.New("boom"))
	var out, errb bytes.Buffer
	if code := installPrivate("github.com/a/b/cmd/x@v1.0.0", &out, &errb); code != 1 || !strings.Contains(errb.String(), "boom") {
		t.Errorf("install error: %d %q", code, errb.String())
	}

	// the installed file cannot be read back
	stubInstall(t, filepath.Join(home, "absent"), nil)
	out.Reset()
	errb.Reset()
	if code := installPrivate("github.com/a/b/cmd/x@v1.0.0", &out, &errb); code != 1 || errb.Len() == 0 {
		t.Errorf("verify error: %d %q", code, errb.String())
	}

	// installed but without an anchor: exit 1 and the warning
	f := filepath.Join(home, "tool")
	if err := os.WriteFile(f, []byte("GO:x"), 0o755); err != nil {
		t.Fatal(err)
	}
	stubInstall(t, f, nil)
	out.Reset()
	errb.Reset()
	if code := installPrivate("github.com/a/b/cmd/x@v1.0.0", &out, &errb); code != 1 || !strings.Contains(out.String(), "NOT verified") {
		t.Errorf("unanchored: %d %q %q", code, out.String(), errb.String())
	}
}

// A hook that cannot build its verifier allows (a refusal must be a verdict),
// even though a verifier that WOULD deny was handed back beside the error.
func TestSumdbHookAllowsWhenTheVerifierFails(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	bin := filepath.Join(home, ".local", "bin")
	if err := os.MkdirAll(bin, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(bin, "tool"), []byte("GO:x"), 0o755); err != nil {
		t.Fatal(err)
	}
	useVerifier(t, stubSource{}, func(string) *debug.BuildInfo { return bi("(devel)", "") })
	good := newSumVerifier
	newSumVerifier = func() (*sumverify.Verifier, error) {
		v, _ := good()
		return v, errors.New("no cache dir")
	}
	var out, errb bytes.Buffer
	in := `{"tool_name":"Bash","tool_input":{"command":"tool"}}`
	if code := sumdbHook(strings.NewReader(in), &out, &errb); code != 0 || out.Len() != 0 || !strings.Contains(errb.String(), "(allowed)") {
		t.Fatalf("%d %q %q", code, out.String(), errb.String())
	}
}

func TestInstallPrivateNeedsAVerifierAndAHome(t *testing.T) {
	old := newSumVerifier
	t.Cleanup(func() { newSumVerifier = old })
	newSumVerifier = func() (*sumverify.Verifier, error) { return nil, os.ErrPermission }
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	oldBuild := installBuild
	t.Cleanup(func() { installBuild = oldBuild })
	installBuild = func(*sumverify.Verifier, string, string, string) (string, error) {
		t.Error("a build was started without a verifier or a home")
		return "", errors.New("must not be reached")
	}
	var out, errb bytes.Buffer
	if code := installPrivate("github.com/a/b/cmd/x@v1.0.0", &out, &errb); code != 2 || !strings.Contains(errb.String(), "permission") {
		t.Errorf("verifier: %d %q", code, errb.String())
	}
	// no home: refused before anything is built, even with a working verifier
	useVerifier(t, stubSource{}, func(string) *debug.BuildInfo { return bi("(devel)", "") })
	t.Setenv("HOME", "")
	t.Setenv("USERPROFILE", "")
	errb.Reset()
	if code := installPrivate("github.com/a/b/cmd/x@v1.0.0", &out, &errb); code != 2 || errb.Len() == 0 {
		t.Errorf("home: %d %q", code, errb.String())
	}
}
