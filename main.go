// staletools reports which installed Go tools were built with an older
// toolchain — and, of those, which actually PARSE GO SOURCE, because only
// for those is staleness a wrong answer rather than an old binary.
//
// # THE DISTINCTION, WHICH IS THE WHOLE TOOL
//
// A CLI built with go1.26 runs perfectly well under a go1.27 toolchain. It
// is old, not broken, and telling somebody to rebuild it is noise.
//
// A tool that analyses Go source embeds go/types, go/parser and friends
// FROM ITS BUILD TOOLCHAIN. Built with go1.26 it cannot read go1.27, and it
// does not fail cleanly — it emits a page of type errors about the standard
// library and then reports on whatever it managed to load:
//
//	rand.go:213:17: method must have no type parameters
//	-: This application uses version go1.26 of the source-processing
//	   packages but runs version go1.27 of 'go list'.
//
// Measured 2026-10-08: `deadcode` did exactly that across go-pkgx, and the
// output reads like findings. After a rebuild it reported 0 — a figure that
// means something only because a deliberately unreachable function was
// added first to prove the tool could still see one.
//
// # IT DOES NOT GUESS WHICH TOOLS THOSE ARE
//
// `go version -m` already prints the toolchain and the module graph. What
// it does not do is say which entries matter. This reads the same build
// info and looks for the source-processing packages in the DEPENDENCY LIST
// — go/types is in the standard library, so the signal is the x/tools and
// analysis modules a source reader must import. That is evidence out of the
// binary, not a list of names somebody maintained.
//
// # AND IT FINDS THE DUPLICATE, WHICH IS THE QUIET ONE
//
// A tool installed in two directories — ~/go/bin because `go install` puts
// it there, ~/.local/bin because somebody put it there deliberately — runs
// whichever PATH reaches first. Observed on this machine: every fleet
// scanner present twice, the ~/.local/bin copies current and the ~/go/bin
// copies four months behind. Nothing was wrong until a shell added
// ~/go/bin.
package main

import (
	"errors"
	"flag"
	"fmt"
	"go/version"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"sort"

	"github.com/go-fleettools/staletools/staleness"
)

const usage = `staletools — two ways an installed Go tool is not what you think

usage:
  staletools [-all] [-want go1.27.1] [-releases] [dir...]
  staletools -sumdb [dir...]    has each binary a trust anchor? sum.golang.org (VERIFIED), or for a
                                private module a byte-identical rebuild at a tag (REBUILT-OK)
  staletools -sumdb-hook        PreToolUse hook: deny a Bash command running a binary with none
  staletools -install-private <module>/<cmd>@<tag>
                                build a private module's command from a clean clone at the tag, install it, verify it

The private modules are listed, one prefix per line, in
<UserConfigDir>/staletools/private-modules (macOS: ~/Library/Application Support).

Two axes, and they are different questions:

  the TOOLCHAIN it was built with (default, local, immediate)
      An analyser built with an older Go than the source it reads does not
      fail — it misreports. Also names tools installed twice with different
      toolchains, where PATH order decides which runs.

  -releases   the RELEASE it is (asks the module proxy, so it needs the network)
      A tool several releases behind does the wrong thing entirely. It marks
      with → the ones SOMETHING RUNS, because one release behind in a
      directory that runs beats sixty-five behind in one nothing reads.

      ⛔ And what runs a file is not only the shell. git executes
      <core.hooksPath>/<hook-name>, a directory PATH never holds: point this
      at it and pre-push is ranked as what it is. A file sitting there under
      a name git does not know — an older homonym of the tool, a .bak copy
      — is reported apart, since git cannot run it.

With no directory it looks at $GOBIN or $GOPATH/bin, and ~/.local/bin.

exit status:
  0  no SOURCE-READING tool is behind, no duplicates, and (with -releases)
     nothing on an older release
  1  something is behind or shadowed — the message says which
  2  refused: a directory that cannot be read
`

type tool struct {
	name, dir, path, goVersion string
	// mod and modVersion are the MODULE the command came from, which is what
	// the proxy can be asked about. bi.Path is the command's import path and
	// names no version.
	mod, modVersion string
	readsSource     bool
}

func main() {
	fs := flag.NewFlagSet("staletools", flag.ContinueOnError)
	fs.SetOutput(os.Stderr)
	fs.Usage = func() { fmt.Fprint(os.Stderr, usage) }
	all := fs.Bool("all", false, "list every Go tool, not only the ones behind")
	releases := fs.Bool("releases", false, "also ask the module proxy which tools are an OLDER "+
		"RELEASE of themselves; this one needs the network, so the default run stays local")
	want := fs.String("want", runtime.Version(), "the toolchain to compare against")
	sums := fs.Bool("sumdb", false, "verify every Go binary against sum.golang.org (tlog-verified); default dir ~/.local/bin")
	sumsHook := fs.Bool("sumdb-hook", false, "Claude Code PreToolUse hook: deny a Bash command that runs a ~/.local/bin binary sum.golang.org does not confirm")
	install := fs.String("install-private", "", "build <module>/<cmd>@<tag> of a private module (listed in the private-module config) from a clean clone at the tag, install it into ~/.local/bin and verify it by rebuilding")
	if err := fs.Parse(os.Args[1:]); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			os.Exit(0)
		}
		os.Exit(2)
	}
	if *sumsHook {
		os.Exit(sumdbHook(os.Stdin, os.Stdout, os.Stderr))
	}
	if *install != "" {
		os.Exit(installPrivate(*install, os.Stdout, os.Stderr))
	}
	if *sums {
		os.Exit(sumdbCheck(fs.Args(), os.Stdout, os.Stderr))
	}
	dirs := fs.Args()
	if len(dirs) == 0 {
		dirs = defaultDirs()
	}
	tools, err := scan(dirs)
	if err != nil {
		fmt.Fprintln(os.Stderr, "staletools:", err)
		os.Exit(2)
	}
	if report(os.Stdout, tools, *want, *all, *releases) {
		os.Exit(1)
	}
}

func defaultDirs() []string {
	var out []string
	if v := os.Getenv("GOBIN"); v != "" {
		out = append(out, v)
	} else if v := os.Getenv("GOPATH"); v != "" {
		out = append(out, filepath.Join(v, "bin"))
	} else if home, err := os.UserHomeDir(); err == nil {
		out = append(out, filepath.Join(home, "go", "bin"))
	}
	if home, err := os.UserHomeDir(); err == nil {
		out = append(out, filepath.Join(home, ".local", "bin"))
	}
	return out
}

// scan reads the build info of every regular file in each directory.
//
// A file that is not a Go binary is skipped in silence: these directories
// hold shell scripts and symlinks too, and a tool that complained about
// each one would bury its own answer.
//
// The reading itself is staleness.Scan, which also bounds it: regular files
// only, nothing over 256 MiB, symlinks kept only when their target stays under
// the user's home.
func scan(dirs []string) ([]tool, error) {
	bins, err := staleness.Scan(dirs)
	if err != nil {
		return nil, err
	}
	out := make([]tool, 0, len(bins))
	for _, b := range bins {
		out = append(out, tool{name: b.Name, dir: b.Dir, path: b.Path, goVersion: b.GoVersion,
			mod: b.Module, modVersion: b.ModVersion, readsSource: b.ReadsSource})
	}
	return out, nil
}

// report prints, and says whether anything needs doing.
func report(w io.Writer, tools []tool, want string, all bool, releases bool) (problem bool) {
	byName := map[string][]tool{}
	for _, t := range tools {
		byName[t.name] = append(byName[t.name], t)
	}

	var stale, staleSource []tool
	for _, t := range tools {
		if !behind(t.goVersion, want) {
			continue
		}
		stale = append(stale, t)
		if t.readsSource {
			staleSource = append(staleSource, t)
		}
	}

	// THE ONES THAT MATTER FIRST. A page of old CLIs would bury them.
	if len(staleSource) > 0 {
		problem = true
		fmt.Fprintf(w, "READ GO SOURCE and are behind %s — these do not fail, they MISREPORT:\n", want)
		for _, t := range staleSource {
			fmt.Fprintf(w, "  %-22s %-12s %s\n", t.name, t.goVersion, t.dir)
			fmt.Fprintf(w, "  %-22s go install %s@latest\n", "", t.path)
		}
	}

	var dups []string
	for name, ts := range byName {
		if len(ts) < 2 {
			continue
		}
		same := true
		for _, t := range ts[1:] {
			if t.goVersion != ts[0].goVersion {
				same = false
			}
		}
		if !same {
			dups = append(dups, name)
		}
	}
	sort.Strings(dups)
	if len(dups) > 0 {
		problem = true
		fmt.Fprintf(w, "\nINSTALLED TWICE with different toolchains — PATH order decides which runs:\n")
		for _, name := range dups {
			fmt.Fprintf(w, "  %s\n", name)
			for _, t := range byName[name] {
				fmt.Fprintf(w, "      %-12s %s\n", t.goVersion, t.dir)
			}
		}
	}

	if all {
		fmt.Fprintf(w, "\nevery Go tool found:\n")
		for _, t := range tools {
			mark := " "
			if behind(t.goVersion, want) {
				mark = "·"
			}
			src := ""
			if t.readsSource {
				src = "  reads Go source"
			}
			fmt.Fprintf(w, "%s %-22s %-12s %s%s\n", mark, t.name, t.goVersion, t.dir, src)
		}
	}

	// THE TOTALS ALWAYS, including the zeros. A command that prints nothing
	// when all is well is indistinguishable from one that failed to look —
	// and this one walks directories that may not exist.
	fmt.Fprintf(w, "\n%d Go tool(s), %d behind %s, %d of those read Go source\n",
		len(tools), len(stale), want, len(staleSource))
	if len(tools) == 0 {
		fmt.Fprintln(w, "no Go binaries found — is that the right directory?")
	}
	// ⛔ The release axis LAST, because the toolchain one is what makes an
	// analyser lie and this one is what makes a tool do the wrong thing — and a
	// page of network answers would bury the first.
	if releases && reportReleases(w, tools) {
		problem = true
	}
	return problem
}

// readsGoSource reports whether a module list belongs to a tool that parses
// Go source.
//
// Extracted so it can be tested without building a binary that imports
// x/tools: the rule is the interesting part, and a test that had to compile
// gopls to check it would never run.
//
// A PREFIX MATCH, with the slash. "golang.org/x/tools" must match
// "golang.org/x/tools/gopls" and must NOT match
// "golang.org/x/toolsomething" — the slash is what separates a submodule
// from a different module whose name starts the same way.
func readsGoSource(deps []string) bool { return staleness.ReadsGoSource(deps) }

// behind reports whether a tool's toolchain is OLDER than the wanted one.
//
// ⛔ It used to be `t.goVersion != want`, a string inequality, and that is not the
// question this command asks. The founding case is an analyser built with an OLDER
// Go than the source it reads: it does not fail, it misreports. A NEWER one does
// not have that problem — it understands everything the older source can contain.
//
// Measured on 2026-10-17, on a machine running go1.27.1: thirteen tools built with
// go1.27.2 were listed under "READ GO SOURCE and are behind go1.27.1 — these do not
// fail, they MISREPORT". They were ahead. A command whose whole purpose is to say
// who misreports was misreporting, and the word in its own output said so: the
// header says "behind", and `!=` cannot answer that.
//
// go/version is the standard library's answer and knows that go1.27.10 is newer
// than go1.27.2, which a lexicographic comparison gets wrong in the other
// direction. An unparseable version compares less than a valid one, so a binary
// whose toolchain cannot be read is reported rather than quietly passed.
func behind(got, want string) bool {
	return version.Compare(got, want) < 0
}
