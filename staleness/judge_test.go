package staleness

import (
	"errors"
	"runtime/debug"
	"testing"
)

var rel = Release{Mod: "m", Latest: "v0.10.0",
	Versions: []string{"v0.3.2", "v0.6.3", "v0.9.0", "v0.10.0"}}

func TestJudgeKeepsEveryStateDistinct(t *testing.T) {
	cases := []struct {
		name string
		b    Binary
		r    Release
		want State
		back int
	}{
		{"current", Binary{ModVersion: "v0.10.0", Sum: "h1:x"}, rel, Current, 0},
		{"behind by two", Binary{ModVersion: "v0.6.3", Sum: "h1:x"}, rel, Behind, 2},
		{"first release", Binary{ModVersion: "v0.3.2", Sum: "h1:x"}, rel, Behind, 3},
		{"pseudo-version with a sum", Binary{ModVersion: "v0.0.0-20261009191519-0b2875c39dba", Sum: "h1:x"}, rel, Unreleased, 0},
		{"tagged but no sum: built locally", Binary{ModVersion: "v0.18.0"}, rel, BuiltLocally, 0},
		{"(devel)", Binary{ModVersion: "(devel)", Sum: "h1:x"}, rel, BuiltLocally, 0},
		{"empty version", Binary{}, rel, BuiltLocally, 0},
		{"local wins over an unreachable proxy", Binary{ModVersion: "v0.18.0"}, Release{Err: errors.New("x")}, BuiltLocally, 0},
		{"proxy error", Binary{ModVersion: "v0.6.3", Sum: "h1:x"}, Release{Err: errors.New("no network")}, NotMeasured, 0},
		{"no release at all", Binary{ModVersion: "v0.6.3", Sum: "h1:x"}, Release{Mod: "m"}, NotMeasured, 0},
	}
	for _, c := range cases {
		v := Judge(c.b, c.r)
		if v.State != c.want || v.Behind != c.back {
			t.Errorf("%s: got %v/%d, want %v/%d", c.name, v.State, v.Behind, c.want, c.back)
		}
		if v.Installed != c.b.ModVersion {
			t.Errorf("%s: the version string must be shown as is, got %q", c.name, v.Installed)
		}
	}
}

func TestJudgeVersionIgnoresHowItWasBuilt(t *testing.T) {
	if got := JudgeVersion("v0.6.3", rel); got != Behind {
		t.Errorf("got %v, want Behind", got)
	}
}

func TestStateStrings(t *testing.T) {
	for s, want := range map[State]string{Current: "current", Behind: "behind",
		Unreleased: "unreleased", BuiltLocally: "built locally", NotMeasured: "not measured", State(9): "State(9)"} {
		if s.String() != want {
			t.Errorf("%d: %q, want %q", int(s), s.String(), want)
		}
	}
}

func TestVersionsAreOrderedBySemverNotByBytes(t *testing.T) {
	got := []string{"v0.10.0", "v1.0.0-rc.1", "v0.9.0", "v1.0.0", "v1.0.0-rc.10", "v1.0.0-rc.2", "v1.0.0-alpha", "v0.3.0+meta", "v0.1.0", "bad"}
	sortVersions(got)
	want := []string{"bad", "v0.1.0", "v0.3.0+meta", "v0.9.0", "v0.10.0", "v1.0.0-alpha", "v1.0.0-rc.1", "v1.0.0-rc.2", "v1.0.0-rc.10", "v1.0.0"}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("order %v, want %v", got, want)
		}
	}
}

func TestParseSemverRefusesWhatIsNotOne(t *testing.T) {
	for _, s := range []string{"", "v1", "v1.2", "1.2.3", "v1.2.x", "v1.2.3-", "v-1.2.3", "v1.2.3.4"} {
		if _, ok := parseSemver(s); ok {
			t.Errorf("%q parsed", s)
		}
	}
	if _, ok := parseSemver("v1.2.3-rc.1+build"); !ok {
		t.Error("a valid version was refused")
	}
}

func TestCompareSemverTotalOrder(t *testing.T) {
	if compareSemver("v1.0.0", "v1.0.0") != 0 || compareSemver("bad", "bad") != 0 {
		t.Error("equal must compare 0")
	}
	if compareSemver("v1.0.0-a", "v1.0.0-a.1") >= 0 || compareSemver("v1.0.0-a.1", "v1.0.0-a") <= 0 {
		t.Error("a shorter prerelease sorts first")
	}
	if compareSemver("v1.0.0-1", "v1.0.0-a") >= 0 {
		t.Error("numeric identifiers sort before alphanumeric")
	}
	if compareSemver("v2.0.0", "v1.9.9") <= 0 || compareSemver("v1.1.0", "v1.2.0") >= 0 {
		t.Error("numeric fields compare as numbers")
	}
}

func TestCheckSelf(t *testing.T) {
	if v := CheckSelf(nil, "", rel); v.Verdict.State != NotMeasured {
		t.Errorf("nil build info: %v", v.Verdict.State)
	}
	bi, ok := debug.ReadBuildInfo()
	if !ok {
		t.Skip("no build info")
	}
	// A file that is not a Go binary: OnDisk unknown, and NOT reported replaced.
	v := CheckSelf(bi, "/nonexistent/file", rel)
	if v.OnDisk != "" || v.Replaced {
		t.Errorf("unreadable disk file: %+v", v)
	}
	if v.Running != bi.Main.Version {
		t.Errorf("Running = %q", v.Running)
	}
	// The running test binary is not "replaced" by itself.
	exe := testExe(t)
	if v := CheckSelf(bi, exe, rel); v.Replaced {
		t.Errorf("the running binary reads as replaced by itself: %+v", v)
	}
	// A different running build than the disk's is.
	other := *bi
	other.Main.Version = "v9.9.9"
	if v := CheckSelf(&other, exe, rel); !v.Replaced {
		t.Error("a different version on disk must read as replaced")
	}
	other = *bi
	other.Main.Sum = "h1:different"
	if v := CheckSelf(&other, exe, rel); !v.Replaced {
		t.Error("a different sum must read as replaced")
	}
	other = *bi
	other.GoVersion = "go0.0"
	if v := CheckSelf(&other, exe, rel); !v.Replaced {
		t.Error("a different toolchain must read as replaced")
	}
}
