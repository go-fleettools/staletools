package main

import (
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"

	"github.com/go-fleettools/staletools/sumverify"
)

// newSumVerifier builds the production verifier; tests replace it. There is no
// flag or environment variable for the database URL or key: those are the
// knobs the check exists to be immune to.
var newSumVerifier = func() (*sumverify.Verifier, error) {
	base, err := os.UserCacheDir()
	if err != nil {
		return nil, err
	}
	dir := filepath.Join(base, "staletools", "sumdb")
	return &sumverify.Verifier{Source: sumverify.NewDBSource(sumverify.NewOps(dir)), CacheDir: dir}, nil
}

// sumdbCheck is `staletools -sumdb [dir]`.
//
// exit 0 every Go binary VERIFIED; 1 a MISMATCH, UNVERIFIED or unreadable one;
// 3 nothing worse than NOSUM (built from a working tree); 2 refused.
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
	var bad, nosum []string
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
			fmt.Fprintf(stdout, "%-10s %-24s %s\n", r.Verdict, e.Name(), note)
			for _, b := range r.Bad {
				fmt.Fprintf(stdout, "%-10s %-24s   %s\n", "", "", b)
			}
			switch r.Verdict {
			case sumverify.Mismatch, sumverify.Unverified:
				bad = append(bad, e.Name())
			case sumverify.NoSum:
				nosum = append(nosum, e.Name())
			}
		}
	}
	fmt.Fprintf(stdout, "\n%d VERIFIED, %d MISMATCH, %d UNVERIFIED, %d NOSUM, %d unreadable (%d not Go)\n",
		counts[sumverify.Verified], counts[sumverify.Mismatch], counts[sumverify.Unverified],
		counts[sumverify.NoSum], unreadable, counts[sumverify.NotGo])
	sort.Strings(bad)
	if len(bad) == 0 && len(nosum) == 0 && counts[sumverify.Verified] == 0 {
		// A gate that read nothing has not passed: wrong directory, or an
		// unreadable one.
		fmt.Fprintln(stdout, "no Go binaries found — is that the right directory?")
		return 1
	}
	if len(bad) > 0 {
		fmt.Fprintf(stdout, "NOT VERIFIED: %v\n", bad)
		fmt.Fprintln(stdout, "remedy: GOBIN=<dir> go install <module path>@<version>, once sum.golang.org answers for it (never GONOSUMDB / GOSUMDB=off)")
		return 1
	}
	if len(nosum) > 0 {
		sort.Strings(nosum)
		fmt.Fprintf(stdout, "NOSUM (built from a working tree, nothing to verify against): %v\n", nosum)
		return 3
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
