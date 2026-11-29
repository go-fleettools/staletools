package staleness

import (
	"debug/buildinfo"
	"runtime/debug"
	"strconv"
	"strings"
)

// Release is what the module proxy says about one module.
type Release struct {
	Mod      string
	Latest   string   // the newest released version, "" when there is none
	Versions []string // every released version, oldest first (semver order)
	Err      error    // non-nil: the proxy could not be asked
}

// Has returns the position of v in Versions, or -1.
func (r Release) Has(v string) int {
	for i, got := range r.Versions {
		if got == v {
			return i
		}
	}
	return -1
}

// State is what one installed binary's version means. Each state is distinct;
// none is folded into Current.
type State int

const (
	Current      State = iota // the newest release
	Behind                    // an older release of itself
	Unreleased                // a version that is not a release (pseudo-version)
	BuiltLocally              // no module sum: built from a tree, cannot be compared
	NotMeasured               // the proxy could not be asked, or knows no release
)

func (s State) String() string {
	switch s {
	case Current:
		return "current"
	case Behind:
		return "behind"
	case Unreleased:
		return "unreleased"
	case BuiltLocally:
		return "built locally"
	case NotMeasured:
		return "not measured"
	}
	return "State(" + strconv.Itoa(int(s)) + ")"
}

// Verdict is a State with the facts that justify it.
type Verdict struct {
	State     State
	Installed string // the version string the binary carries, shown as is
	Latest    string // "" when unknown
	Behind    int    // releases back, for Behind only
}

// JudgeVersion classifies an installed version against a Release, without
// looking at how the binary was built. It is NOT a string comparison against
// the newest: a pseudo-version appears nowhere in the list, and calling that
// "behind" would be a mislabel.
func JudgeVersion(installed string, r Release) State {
	switch {
	case r.Err != nil, r.Latest == "":
		return NotMeasured
	case installed == r.Latest:
		return Current
	case r.Has(installed) >= 0:
		return Behind
	default:
		return Unreleased
	}
}

// Judge classifies one binary. A binary built locally is reported as such
// whatever the proxy says: its version string cannot be compared.
func Judge(b Binary, r Release) Verdict {
	v := Verdict{Installed: b.ModVersion, Latest: r.Latest}
	if b.BuiltLocally() {
		v.State = BuiltLocally
		return v
	}
	v.State = JudgeVersion(b.ModVersion, r)
	if v.State == Behind {
		v.Behind = len(r.Versions) - 1 - r.Has(b.ModVersion)
	}
	return v
}

// SelfVerdict compares the running program with the file now on disk and with
// the latest release, so a UI can say "restart me" when it is the stale one.
type SelfVerdict struct {
	Running string // module version of the running build
	OnDisk  string // module version of the file at exe, "" if unreadable
	// Replaced is true when the file on disk is a different build from the
	// one running (different module version or main-module sum).
	Replaced bool
	Verdict  Verdict // the RUNNING build against Latest
}

// CheckSelf compares running (debug.ReadBuildInfo of this process) with the
// executable at exe and with r. A nil running yields NotMeasured.
func CheckSelf(running *debug.BuildInfo, exe string, r Release) SelfVerdict {
	var s SelfVerdict
	if running == nil {
		s.Verdict = Verdict{State: NotMeasured}
		return s
	}
	rb := Binary{ModVersion: running.Main.Version, Sum: running.Main.Sum}
	s.Running = rb.ModVersion
	s.Verdict = Judge(rb, r)
	if disk, err := buildinfo.ReadFile(exe); err == nil {
		s.OnDisk = disk.Main.Version
		s.Replaced = disk.Main.Version != running.Main.Version ||
			disk.Main.Sum != running.Main.Sum ||
			disk.GoVersion != running.GoVersion
	}
	return s
}

// sortVersions orders go-style semantic versions oldest first, in place.
func sortVersions(v []string) {
	// insertion sort: lists are short, and it keeps this file dependency-free.
	for i := 1; i < len(v); i++ {
		for j := i; j > 0 && compareSemver(v[j-1], v[j]) > 0; j-- {
			v[j-1], v[j] = v[j], v[j-1]
		}
	}
}

// compareSemver compares two "vMAJOR.MINOR.PATCH[-pre][+build]" strings per
// semver.org precedence. Invalid versions sort before valid ones, then
// lexically, so the order is total and deterministic.
func compareSemver(a, b string) int {
	pa, oka := parseSemver(a)
	pb, okb := parseSemver(b)
	switch {
	case !oka && !okb:
		return strings.Compare(a, b)
	case !oka:
		return -1
	case !okb:
		return 1
	}
	for i := 0; i < 3; i++ {
		if pa.num[i] != pb.num[i] {
			if pa.num[i] < pb.num[i] {
				return -1
			}
			return 1
		}
	}
	switch {
	case pa.pre == "" && pb.pre == "":
		return 0
	case pa.pre == "":
		return 1
	case pb.pre == "":
		return -1
	}
	xs, ys := strings.Split(pa.pre, "."), strings.Split(pb.pre, ".")
	for i := 0; i < len(xs) && i < len(ys); i++ {
		if c := comparePre(xs[i], ys[i]); c != 0 {
			return c
		}
	}
	switch {
	case len(xs) < len(ys):
		return -1
	case len(xs) > len(ys):
		return 1
	}
	return 0
}

func comparePre(x, y string) int {
	nx, ex := strconv.ParseUint(x, 10, 64)
	ny, ey := strconv.ParseUint(y, 10, 64)
	switch {
	case ex == nil && ey == nil:
		switch {
		case nx < ny:
			return -1
		case nx > ny:
			return 1
		}
		return 0
	case ex == nil:
		return -1
	case ey == nil:
		return 1
	}
	return strings.Compare(x, y)
}

type semver struct {
	num [3]uint64
	pre string
}

func parseSemver(s string) (semver, bool) {
	var v semver
	if !strings.HasPrefix(s, "v") {
		return v, false
	}
	s = s[1:]
	if i := strings.IndexByte(s, '+'); i >= 0 {
		s = s[:i]
	}
	if i := strings.IndexByte(s, '-'); i >= 0 {
		v.pre = s[i+1:]
		s = s[:i]
		if v.pre == "" {
			return v, false
		}
	}
	parts := strings.Split(s, ".")
	if len(parts) != 3 {
		return v, false
	}
	for i, p := range parts {
		n, err := strconv.ParseUint(p, 10, 64)
		if err != nil {
			return v, false
		}
		v.num[i] = n
	}
	return v, true
}
