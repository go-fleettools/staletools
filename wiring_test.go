package main

import (
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

// A module nobody asked about is an answer with an error, never a zero release
// that would read as "up to date".
func TestAskProxyAnswersForAnUnaskedModuleWithAnError(t *testing.T) {
	r := askProxy(nil)("example.com/never-asked")
	if r.Err == nil || r.Mod != "example.com/never-asked" {
		t.Errorf("%+v", r)
	}
}

// A module that WAS asked keeps the proxy layer's own answer (here a refusal of
// a name that is no module path), not the fallback's message.
func TestAskProxyKeepsTheAnswerOfAModuleItAsked(t *testing.T) {
	r := askProxy([]string{"command-line-arguments"})("command-line-arguments")
	if r.Err == nil || strings.Contains(r.Err.Error(), "cannot ask the proxy") {
		t.Errorf("%+v", r)
	}
}

// A path that is not a directory is an error, not an empty inventory.
func TestScanRefusesAPathThatIsNotADirectory(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("windows reports a file read as a directory as a path that does not exist")
	}
	f := filepath.Join(t.TempDir(), "afile")
	if err := os.WriteFile(f, []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := scan([]string{f}); err == nil {
		t.Error("scan of a regular file returned no error")
	}
}
