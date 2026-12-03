package main

import (
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/go-fleettools/staletools/sumverify"
)

// newSumVerifier builds the production verifier; tests replace it. There is no
// flag or environment variable for the database URL or key: those are the
// knobs the check exists to be immune to.
//
// The second trust anchor, for private modules, is read from
// os.UserConfigDir()/staletools/private-modules (see sumverify.PrivateConfig).
// A config that cannot be read trusts NO private module: its binaries then fail
// as NOSUM, which refuses, so a broken file is never a way in.
var newSumVerifier = func() (*sumverify.Verifier, error) {
	base, err := os.UserCacheDir()
	if err != nil {
		return nil, err
	}
	dir := filepath.Join(base, "staletools", "sumdb")
	v := &sumverify.Verifier{Source: sumverify.NewDBSource(sumverify.NewOps(dir)), CacheDir: dir,
		Rebuilder: &sumverify.Rebuilder{Dir: filepath.Join(base, "staletools", "rebuild")}}
	if cfgDir, err := os.UserConfigDir(); err != nil {
		fmt.Fprintln(os.Stderr, "staletools: no config directory, no private module is trusted:", err)
	} else if v.Private, err = sumverify.LoadPrivateConfig(filepath.Join(cfgDir, "staletools", "private-modules")); err != nil {
		fmt.Fprintln(os.Stderr, "staletools: private-module config unreadable, no private module is trusted:", err)
		v.Private = nil
	}
	return v, nil
}

// installBuild is the seam under installPrivate: tests replace it, because the
// real one clones a repository over the network.
var installBuild = func(v *sumverify.Verifier, pkg, tag, binDir string) (string, error) {
	return v.Rebuilder.Install(v.Private, pkg, tag, binDir)
}

// installPrivate is `staletools -install-private <module>/<cmd>@<tag>`: build
// the package from a clean clone at the tag (-trimpath), install it into
// ~/.local/bin, then verify the installed file like any other.
func installPrivate(spec string, stdout, stderr io.Writer) int {
	pkg, tag, ok := strings.Cut(spec, "@")
	if !ok || pkg == "" || tag == "" || strings.Contains(tag, "@") {
		fmt.Fprintln(stderr, "staletools: want <module>/<cmd>@<tag>, e.g. github.com/go-tex/measure/harness/cmd/measure@harness/v0.1.0")
		return 2
	}
	home, err := os.UserHomeDir()
	if err != nil {
		fmt.Fprintln(stderr, "staletools:", err)
		return 2
	}
	v, err := newSumVerifier()
	if err != nil {
		fmt.Fprintln(stderr, "staletools:", err)
		return 2
	}
	binDir := filepath.Join(home, ".local", "bin")
	dest, err := installBuild(v, pkg, tag, binDir)
	if err != nil {
		fmt.Fprintln(stderr, "staletools:", err)
		return 1
	}
	r, err := v.Verify(dest)
	if err != nil {
		fmt.Fprintln(stderr, "staletools:", err)
		return 1
	}
	fmt.Fprintf(stdout, "%-16s %s  %s\n", r.Verdict, dest, r.Detail)
	if r.Verdict != sumverify.RebuiltOK {
		fmt.Fprintln(stdout, "installed, but NOT verified: the hook will refuse it")
		return 1
	}
	return 0
}

// hookRebuildTimeout stays under the hook's own timeout in settings.json (20 s),
// else the harness kills the hook and the command runs unchecked.
const hookRebuildTimeout = 15 * time.Second

// sumdbCheck is `staletools -sumdb [dir]`.
//
// exit 0 every Go binary VERIFIED or REBUILT-OK; 1 anything else (MISMATCH,
// REBUILD-MISMATCH, UNREBUILDABLE, UNVERIFIED, NOSUM, unreadable: every binary
// needs a trust anchor); 2 refused. Exit 3 (NOSUM alone) was retired when NOSUM
// became a refusal.
func sumdbCheck(dirs []string, stdout, stderr io.Writer) int {
	if len(dirs) == 0 {
		home, err := os.UserHomeDir()
		if err != nil {
			fmt.Fprintln(stderr, "staletools:", err)
			return 2
		}
		dirs = []string{filepath.Join(home, ".local", "bin")}
	}
	v, err := newSumVerifier()
	if err != nil {
		fmt.Fprintln(stderr, "staletools:", err)
		return 2
	}
	counts := map[sumverify.Verdict]int{}
	var bad []string
	unreadable := 0
	for _, dir := range dirs {
		ents, err := os.ReadDir(dir)
		if err != nil {
			fmt.Fprintln(stderr, "staletools:", err)
			return 2
		}
		for _, e := range ents {
			if e.IsDir() {
				continue
			}
			p := filepath.Join(dir, e.Name())
			r, err := v.Verify(p)
			if err != nil {
				unreadable++
				bad = append(bad, e.Name())
				fmt.Fprintf(stdout, "%-10s %-24s %v\n", "UNREADABLE", e.Name(), err)
				continue
			}
			counts[r.Verdict]++
			if r.Verdict == sumverify.NotGo {
				continue
			}
			note := r.Main
			if r.Verdict != sumverify.Verified {
				note = r.Detail
			}
			if r.Verdict == sumverify.RebuiltOK {
				note = r.Main + " (" + r.Detail + ")"
			}
			fmt.Fprintf(stdout, "%-10s %-24s %s\n", r.Verdict, e.Name(), note)
			for _, b := range r.Bad {
				fmt.Fprintf(stdout, "%-10s %-24s   %s\n", "", "", b)
			}
			switch r.Verdict {
			case sumverify.Mismatch, sumverify.Unverified, sumverify.NoSum,
				sumverify.RebuildMismatch, sumverify.Unrebuildable:
				bad = append(bad, e.Name())
			}
		}
	}
	fmt.Fprintf(stdout, "\n%d VERIFIED, %d REBUILT-OK, %d MISMATCH, %d REBUILD-MISMATCH, %d UNREBUILDABLE, %d UNVERIFIED, %d NOSUM, %d unreadable (%d not Go)\n",
		counts[sumverify.Verified], counts[sumverify.RebuiltOK], counts[sumverify.Mismatch],
		counts[sumverify.RebuildMismatch], counts[sumverify.Unrebuildable], counts[sumverify.Unverified],
		counts[sumverify.NoSum], unreadable, counts[sumverify.NotGo])
	sort.Strings(bad)
	if len(bad) == 0 && counts[sumverify.Verified]+counts[sumverify.RebuiltOK] == 0 {
		// A gate that read nothing has not passed: wrong directory, or an
		// unreadable one.
		fmt.Fprintln(stdout, "no Go binaries found — is that the right directory?")
		return 1
	}
	if len(bad) > 0 {
		fmt.Fprintf(stdout, "NOT VERIFIED: %v\n", bad)
		fmt.Fprintln(stdout, "remedy: public module: GOBIN=<dir> go install <module path>@<version>, once sum.golang.org answers for it; private module (listed in the config): staletools -install-private <module>/<cmd>@<tag> (never relax sumdb)")
		return 1
	}
	return 0
}

type hookOutput struct {
	HookSpecificOutput struct {
		HookEventName            string `json:"hookEventName"`
		PermissionDecision       string `json:"permissionDecision"`
		PermissionDecisionReason string `json:"permissionDecisionReason"`
	} `json:"hookSpecificOutput"`
}

// sumdbHook is `staletools -sumdb-hook`: a Claude Code PreToolUse hook. It
// always exits 0; a refusal is a JSON deny on stdout. Anything the hook
// cannot read ALLOWS and says so on stderr.
func sumdbHook(stdin io.Reader, stdout, stderr io.Writer) int {
	cmd, err := sumverify.ParseHookInput(stdin)
	if err != nil {
		fmt.Fprintln(stderr, "staletools -sumdb-hook: cannot read input:", err, "(allowed)")
		return 0
	}
	if cmd == "" {
		return 0
	}
	home, err := os.UserHomeDir()
	if err != nil {
		fmt.Fprintln(stderr, "staletools -sumdb-hook:", err, "(allowed)")
		return 0
	}
	v, err := newSumVerifier()
	if err != nil {
		fmt.Fprintln(stderr, "staletools -sumdb-hook:", err, "(allowed)")
		return 0
	}
	// A rebuild inside a hook must not hold up every Bash call for minutes; once
	// a rebuild succeeds its verdict is cached by SHA-256 and costs nothing.
	if v.Rebuilder != nil {
		v.Rebuilder.Timeout = hookRebuildTimeout
	}
	d := v.Decide(cmd, filepath.Join(home, ".local", "bin"), home)
	for _, n := range d.Notes {
		fmt.Fprintln(stderr, n)
	}
	if d.Deny {
		var o hookOutput
		o.HookSpecificOutput.HookEventName = "PreToolUse"
		o.HookSpecificOutput.PermissionDecision = "deny"
		o.HookSpecificOutput.PermissionDecisionReason = d.Reason
		_ = json.NewEncoder(stdout).Encode(o)
	}
	return 0
}
