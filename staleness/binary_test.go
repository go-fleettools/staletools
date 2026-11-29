package staleness

import (
	"bytes"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

func testExe(t *testing.T) string {
	t.Helper()
	exe, err := os.Executable()
	if err != nil {
		t.Skip(err)
	}
	return exe
}

func copyFile(t *testing.T, src, dst string) {
	t.Helper()
	b, err := os.ReadFile(src)
	if err != nil {
		t.Skip(err)
	}
	if err := os.WriteFile(dst, b, 0o755); err != nil {
		t.Fatal(err)
	}
}

func TestBuiltLocally(t *testing.T) {
	for _, c := range []struct {
		v, sum string
		want   bool
	}{
		{"v1.0.0", "h1:abc", false},
		{"v1.0.0", "", true},
		{"(devel)", "h1:abc", true},
		{"", "h1:abc", true},
		{"v0.0.0-20261009191519-0b2875c39dba+dirty", "", true},
	} {
		if got := (Binary{ModVersion: c.v, Sum: c.sum}).BuiltLocally(); got != c.want {
			t.Errorf("%q/%q: %v", c.v, c.sum, got)
		}
	}
}

func TestReadsGoSourceMatchesWholeModulesOnly(t *testing.T) {
	if !ReadsGoSource([]string{"golang.org/x/tools/gopls", "x"}) || !ReadsGoSource([]string{"mvdan.cc/gofumpt"}) {
		t.Error("source readers missed")
	}
	if ReadsGoSource([]string{"golang.org/x/toolsomething", "golang.org/x/net"}) || ReadsGoSource(nil) {
		t.Error("false positive")
	}
}

// A REAL fixture: a tiny module built by the toolchain running the test, so the
// build info is what `go build` writes and not what a test imagined. Built
// from a tree, it has no module sum: the built-locally state, from the source.
func TestAFixtureBuiltFromATreeIsBuiltLocally(t *testing.T) {
	if _, err := exec.LookPath("go"); err != nil {
		t.Skip("no go command")
	}
	src := t.TempDir()
	write(t, filepath.Join(src, "go.mod"), "module example.com/fixture\n\ngo 1.21\n")
	write(t, filepath.Join(src, "main.go"), "package main\n\nfunc main() {}\n")
	bin := t.TempDir()
	for _, flags := range [][]string{{}, {"-trimpath"}, {"-buildvcs=false"}} {
		out := filepath.Join(bin, "fixture"+strings.Join(flags, ""))
		args := append([]string{"build"}, flags...)
		cmd := exec.Command("go", append(args, "-o", out, ".")...)
		cmd.Dir = src
		cmd.Env = append(os.Environ(), "GOFLAGS=", "GOWORK=off")
		if b, err := cmd.CombinedOutput(); err != nil {
			t.Skipf("cannot build the fixture: %v\n%s", err, b)
		}
	}
	bins, err := ScanWith([]string{bin}, ScanOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if len(bins) != 3 {
		t.Fatalf("scanned %d, want 3: %+v", len(bins), bins)
	}
	for _, b := range bins {
		if b.Module != "example.com/fixture" || !b.BuiltLocally() || b.Sum != "" {
			t.Errorf("%s: %+v, want built locally from example.com/fixture", b.Name, b)
		}
		if !strings.HasPrefix(b.GoVersion, "go1.") || b.Size == 0 || b.ModTime.IsZero() {
			t.Errorf("%s: incomplete %+v", b.Name, b)
		}
		if v := Judge(b, Release{Latest: "v1.0.0", Versions: []string{"v1.0.0"}}); v.State != BuiltLocally {
			t.Errorf("%s: %v", b.Name, v.State)
		}
	}
}

func write(t *testing.T, p, s string) {
	t.Helper()
	if err := os.WriteFile(p, []byte(s), 0o644); err != nil {
		t.Fatal(err)
	}
}

func TestScanSkipsWhatIsNotAGoBinaryAndWhatIsTooBig(t *testing.T) {
	dir := t.TempDir()
	copyFile(t, testExe(t), filepath.Join(dir, "atool"))
	write(t, filepath.Join(dir, "script"), "#!/bin/sh\necho hi\n")
	if err := os.Mkdir(filepath.Join(dir, "subdir"), 0o755); err != nil {
		t.Fatal(err)
	}
	bins, err := ScanWith([]string{dir, filepath.Join(dir, "absent")}, ScanOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if len(bins) != 1 || bins[0].Name != "atool" {
		t.Fatalf("scanned %+v, want only atool", bins)
	}
	small, err := ScanWith([]string{dir}, ScanOptions{MaxSize: 1024})
	if err != nil || len(small) != 0 {
		t.Errorf("a file over the bound was read: %v %v", small, err)
	}
}

func TestScanSortsByNameThenDir(t *testing.T) {
	a, b := t.TempDir(), t.TempDir()
	for _, d := range []string{a, b} {
		copyFile(t, testExe(t), filepath.Join(d, "zz"))
		copyFile(t, testExe(t), filepath.Join(d, "aa"))
	}
	bins, err := ScanWith([]string{b, a}, ScanOptions{})
	if err != nil || len(bins) != 4 {
		t.Fatal(bins, err)
	}
	// a < b as directories (TempDir numbers them in creation order).
	want := [][2]string{{"aa", a}, {"aa", b}, {"zz", a}, {"zz", b}}
	for i, w := range want {
		if bins[i].Name != w[0] || bins[i].Dir != w[1] {
			t.Fatalf("order: %v, want %v", bins, want)
		}
	}
	// Many directories under ONE name: the order must be total, not lucky.
	var dirs []string
	for i := 0; i < 6; i++ {
		d := t.TempDir()
		copyFile(t, testExe(t), filepath.Join(d, "same"))
		dirs = append(dirs, d) // handed over in order: a reversing sort must fail
	}
	many, err := ScanWith(dirs, ScanOptions{})
	if err != nil || len(many) != 6 {
		t.Fatal(many, err)
	}
	for i := 1; i < len(many); i++ {
		if many[i-1].Dir >= many[i].Dir {
			t.Fatalf("same name, directories out of order: %v", many)
		}
	}
}

func TestScanSkipsAFileItCannotOpen(t *testing.T) {
	if os.Geteuid() == 0 || runtime.GOOS == "windows" {
		t.Skip("root opens anything, and windows ignores permission bits")
	}
	dir := t.TempDir()
	copyFile(t, testExe(t), filepath.Join(dir, "ok"))
	copyFile(t, testExe(t), filepath.Join(dir, "locked"))
	if err := os.Chmod(filepath.Join(dir, "locked"), 0); err != nil {
		t.Fatal(err)
	}
	bins, err := ScanWith([]string{dir}, ScanOptions{})
	if err != nil || len(bins) != 1 || bins[0].Name != "ok" {
		t.Errorf("%v %v", bins, err)
	}
}

func TestScanFollowsASymlinkOnlyInsideHome(t *testing.T) {
	home, outside, dir := t.TempDir(), t.TempDir(), t.TempDir()
	copyFile(t, testExe(t), filepath.Join(home, "real"))
	copyFile(t, testExe(t), filepath.Join(outside, "real"))
	for name, target := range map[string]string{
		"inside":   filepath.Join(home, "real"),
		"outside":  filepath.Join(outside, "real"),
		"dangling": filepath.Join(home, "nope"),
	} {
		if err := os.Symlink(target, filepath.Join(dir, name)); err != nil {
			t.Skip(err)
		}
	}
	bins, err := ScanWith([]string{dir}, ScanOptions{Home: home})
	if err != nil {
		t.Fatal(err)
	}
	if len(bins) != 1 || bins[0].Name != "inside" {
		t.Errorf("scanned %+v, want only the symlink whose target stays under home", names(bins))
	}
	none, _ := ScanWith([]string{dir}, ScanOptions{})
	if len(none) != 0 {
		t.Errorf("with no home no symlink may be followed: %v", names(none))
	}
}

func names(bs []Binary) []string {
	var out []string
	for _, b := range bs {
		out = append(out, b.Name)
	}
	return out
}

func TestScanRefusesAnUnreadableDirectory(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("windows reports a file read as a directory as a path that does not exist")
	}
	f := filepath.Join(t.TempDir(), "afile")
	write(t, f, "x")
	if _, err := ScanWith([]string{f}, ScanOptions{}); err == nil {
		t.Error("a path that is not a directory must be an error, not an empty answer")
	}
}

func TestDefaultScanOptionsHasHome(t *testing.T) {
	if h, err := os.UserHomeDir(); err == nil && DefaultScanOptions().Home != h {
		t.Error("home not taken")
	}
}

func TestReadOfNothingIsAnError(t *testing.T) {
	if _, err := Read(bytes.NewReader(nil), "x", "d"); err == nil {
		t.Error("empty input read as a binary")
	}
}

// FuzzRead drives the build-info reader with arbitrary bytes: it must return an
// error or a Binary, never panic or hang. Corpus: testdata/fuzz/FuzzRead.
func FuzzRead(f *testing.F) {
	f.Add([]byte("\xff Go buildinf:\x08\x02"))
	f.Add([]byte("#!/bin/sh\n"))
	f.Add([]byte{})
	f.Fuzz(func(t *testing.T, data []byte) {
		_, _ = Read(bytes.NewReader(data), "f", "d")
	})
}
