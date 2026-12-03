package sumverify

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

func TestParsePrivateConfig(t *testing.T) {
	c, err := ParsePrivateConfig(strings.NewReader(`
# comment
github.com/go-tex/measure   # trailing
gitlab.example.com/group/sub/repo

github.com/go-tex/measure
`))
	if err != nil {
		t.Fatal(err)
	}
	if got := strings.Join(c.Prefixes, " "); got != "github.com/go-tex/measure gitlab.example.com/group/sub/repo" {
		t.Fatalf("%q", got)
	}
	for _, bad := range []string{
		"measure",                             // no host
		"github.com/go-tex",                   // no repo
		"github.com/go-tex/measure/harness",   // a package, not the repository
		"github.com/go-tex/measure@v1",        // a version
		"https://github.com/go-tex/measure",   // a URL
		"git@github.com:go-tex/measure",       // ssh
		"user:pw@github.com/go-tex/measure",   // a credential
		"github.com/go-tex/mea sure",          // a space
		"github.com/go-tex/../etc/x",          // traversal
		"github.com/go-tex/measure\x00",       // NUL
		"/abs/path/repo",                      // a path
		"github.com/go-tex/measure?x=1",       // a query
		strings.Repeat("a", 300) + ".com/b/c", // too long
		"example.com/onlyowner",               // two elements, not a github host
		"example.com/o/r\x7f",                 // a control character
		"example.com\\o/r",                    // a backslash
		"example.com/o/r:x",                   // a colon
		"example.com/o/r.",                    // a dot at the end
		"example..com/o/r",                    // an empty host label
	} {
		if _, err := ParsePrivateConfig(strings.NewReader("github.com/ok/ok\n" + bad + "\n")); err == nil {
			t.Errorf("%q accepted", bad)
		}
	}
	if _, err := ParsePrivateConfig(strings.NewReader(strings.Repeat("#", maxConfigBytes+1))); err == nil {
		t.Error("oversized config accepted")
	}
	// many short comment lines: only the size bound refuses them
	if _, err := ParsePrivateConfig(strings.NewReader(strings.Repeat("#\n", maxConfigBytes/2+1))); err == nil || !strings.Contains(err.Error(), "bytes") {
		t.Errorf("oversized config of short lines: %v", err)
	}
	if _, err := ParsePrivateConfig(strings.NewReader(strings.Repeat("#\n", maxConfigBytes/2))); err != nil {
		t.Errorf("a config of exactly the limit: %v", err)
	}
	var many strings.Builder
	for i := 0; i <= maxConfigLines; i++ {
		many.WriteString("example.com/o/r" + strings.Repeat("x", i%7) + string(rune('a'+i%26)) + string(rune('a'+i/26%26)) + string(rune('a'+i/676)) + "\n")
	}
	if _, err := ParsePrivateConfig(strings.NewReader(many.String())); err == nil {
		t.Error("too many entries accepted")
	}
}

func TestLoadPrivateConfig(t *testing.T) {
	dir := t.TempDir()
	c, err := LoadPrivateConfig(filepath.Join(dir, "absent"))
	if err != nil || len(c.Prefixes) != 0 {
		t.Fatalf("missing file: %+v %v", c, err)
	}
	p := filepath.Join(dir, "cfg")
	os.WriteFile(p, []byte("github.com/a/b\n"), 0o600)
	if c, err := LoadPrivateConfig(p); err != nil || len(c.Prefixes) != 1 {
		t.Fatalf("%+v %v", c, err)
	}
	os.WriteFile(p, []byte("nonsense\n"), 0o600)
	if _, err := LoadPrivateConfig(p); err == nil || !strings.Contains(err.Error(), "line 1") {
		t.Fatalf("%v", err)
	}
	if _, err := LoadPrivateConfig(dir); err == nil {
		t.Fatal("a directory read as a config")
	}
	// a file that cannot be opened is an error, not "no config"
	if os.Geteuid() != 0 && runtime.GOOS != "windows" { // chmod 0 does not deny reads there
		if err := os.Chmod(p, 0); err != nil {
			t.Fatal(err)
		}
		if _, err := LoadPrivateConfig(p); !errors.Is(err, fs.ErrPermission) {
			t.Fatalf("unreadable config: %v", err)
		}
	}
}

func TestMatch(t *testing.T) {
	c, _ := ParsePrivateConfig(strings.NewReader("github.com/a/b\ngitlab.com/x/y/z/w\ngitlab.com/x/y/z\n"))
	for in, want := range map[string]string{
		"github.com/a/b":           "github.com/a/b",
		"github.com/a/b/harness":   "github.com/a/b",
		"github.com/a/bc":          "",
		"github.com/a":             "",
		"gitlab.com/x/y/z/w/e":     "gitlab.com/x/y/z/w",
		"gitlab.com/x/y/z/v2":      "gitlab.com/x/y/z",
		"github.com/other/b":       "",
		"":                         "",
		"github.com/a/b/../../c/d": "github.com/a/b",
	} {
		got, ok := c.Match(in)
		if got != want || ok != (want != "") {
			t.Errorf("%q: %q %v, want %q", in, got, ok, want)
		}
	}
	var nilCfg *PrivateConfig
	if _, ok := nilCfg.Match("github.com/a/b"); ok {
		t.Error("nil config matched")
	}
	if RepoURL("github.com/a/b") != "https://github.com/a/b" {
		t.Error(RepoURL("github.com/a/b"))
	}
}

func FuzzParsePrivateConfig(f *testing.F) {
	f.Add("github.com/go-tex/measure\n")
	f.Add("# c\n\n\x00\n")
	f.Add("a/b/c\r\nhttps://x/y/z")
	f.Add(strings.Repeat("github.com/a/b\n", 10))
	f.Fuzz(func(t *testing.T, s string) {
		c, err := ParsePrivateConfig(strings.NewReader(s))
		if err != nil {
			return
		}
		// Whatever is accepted is a clone URL we would be willing to use.
		for _, p := range c.Prefixes {
			if checkPrefix(p) != nil || strings.ContainsAny(p, " \t\r\n@:\\?#") || strings.Contains(p, "..") {
				t.Fatalf("accepted %q", p)
			}
			if got, ok := c.Match(p + "/sub"); !ok || len(got) < len(p) {
				t.Fatalf("%q does not match its own subpath", p)
			}
		}
	})
}
