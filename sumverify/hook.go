package sumverify

import (
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"strings"
)

// Hook limits: the command arrives from a model, and the hook runs before
// every Bash call.
const (
	maxStdin    = 1 << 20
	maxCommand  = 64 << 10
	maxSegments = 64
	maxPrograms = 16
	maxDepth    = 2 // shells inside shells: outer, and two levels of -c
)

// Decision is a hook answer.
type Decision struct {
	Deny   bool
	Reason string   // shown to the model when Deny
	Notes  []string // for stderr: NOSUM reports, cannot-read allowances
}

type hookInput struct {
	ToolName  string `json:"tool_name"`
	ToolInput struct {
		Command string `json:"command"`
	} `json:"tool_input"`
}

// ParseHookInput reads a Claude Code PreToolUse payload and returns the Bash
// command, or "" when it is not a Bash call. It never panics, whatever it is
// given (fuzzed).
func ParseHookInput(r io.Reader) (string, error) {
	data, err := io.ReadAll(io.LimitReader(r, maxStdin+1))
	if err != nil {
		return "", err
	}
	if len(data) > maxStdin {
		return "", io.ErrShortBuffer
	}
	var in hookInput
	if err := json.Unmarshal(data, &in); err != nil {
		return "", err
	}
	if in.ToolName != "Bash" || len(in.ToolInput.Command) > maxCommand {
		return "", nil
	}
	return in.ToolInput.Command, nil
}

// Programs returns the files under binDir that the command would run: the
// first word of every simple command, looking through env assignments,
// launchers (env, sudo, command, exec, nohup, time, nice, xargs, sh -c ...),
// pipes, lists and $( ) / backtick substitutions. No shell is run.
//
// It is a best-effort reading of what the command LINE runs. It cannot see a
// program started by another program; the cache, not this parser, is what
// makes an installed binary trustworthy.
func Programs(command, binDir, home string) []string {
	seen := map[string]bool{}
	var out []string
	var walk func(cmd string, depth int)
	walk = func(cmd string, depth int) {
		for _, seg := range split(cmd) {
			words := seg
			for len(words) > 0 {
				w := words[0]
				switch {
				case isAssign(w):
					words = words[1:]
					continue
				case launcher(w):
					words = words[1:]
					for len(words) > 0 && strings.HasPrefix(words[0], "-") {
						if (w == "sh" || w == "bash" || w == "zsh") && words[0] == "-c" && len(words) > 1 && depth < maxDepth {
							walk(words[1], depth+1)
						}
						words = words[1:]
					}
					continue
				}
				break
			}
			if len(words) == 0 {
				continue
			}
			if p := resolve(words[0], binDir, home); p != "" && !seen[p] && len(out) < maxPrograms {
				seen[p] = true
				out = append(out, p)
			}
		}
	}
	walk(command, 0)
	return out
}

func launcher(w string) bool {
	switch filepath.Base(w) {
	case "env", "sudo", "command", "exec", "nohup", "time", "nice", "xargs", "builtin", "sh", "bash", "zsh":
		return true
	}
	return false
}

func isAssign(w string) bool {
	i := strings.IndexByte(w, '=')
	if i <= 0 {
		return false
	}
	for _, c := range w[:i] {
		if !(c == '_' || c >= 'A' && c <= 'Z' || c >= 'a' && c <= 'z' || c >= '0' && c <= '9') {
			return false
		}
	}
	return true
}

// resolve maps a command word to a file in binDir, or "".
func resolve(w, binDir, home string) string {
	switch {
	case strings.HasPrefix(w, "~/"):
		w = filepath.Join(home, w[2:])
	case strings.HasPrefix(w, "$HOME/"):
		w = filepath.Join(home, w[6:])
	case strings.HasPrefix(w, "${HOME}/"):
		w = filepath.Join(home, w[8:])
	case !strings.Contains(w, "/"):
		w = filepath.Join(binDir, w)
	}
	if strings.ContainsAny(w, "$`*?[") {
		return "" // the shell would expand it: what runs cannot be known here
	}
	w = filepath.Clean(w)
	if filepath.Dir(w) != filepath.Clean(binDir) {
		return ""
	}
	if st, err := os.Stat(w); err != nil || !st.Mode().IsRegular() {
		return ""
	}
	return w
}

// split cuts a command line into simple commands, each a list of unquoted
// words. Separators: newline ; & | ( ) { } ` and $( . Quotes group words and
// are removed; backslash escapes the next byte outside single quotes.
func split(cmd string) [][]string {
	var segs [][]string
	var words []string
	var cur strings.Builder
	inWord := false
	flushWord := func() {
		if inWord {
			words = append(words, cur.String())
			cur.Reset()
			inWord = false
		}
	}
	flushSeg := func() {
		flushWord()
		if len(words) > 0 && len(segs) < maxSegments {
			segs = append(segs, words)
		}
		words = nil
	}
	for i := 0; i < len(cmd); i++ {
		c := cmd[i]
		switch c {
		case '\'':
			inWord = true
			for i++; i < len(cmd) && cmd[i] != '\''; i++ {
				cur.WriteByte(cmd[i])
			}
		case '"':
			inWord = true
			for i++; i < len(cmd) && cmd[i] != '"'; i++ {
				if cmd[i] == '\\' && i+1 < len(cmd) {
					i++
				}
				cur.WriteByte(cmd[i])
			}
		case '\\':
			if i+1 < len(cmd) {
				i++
				inWord = true
				cur.WriteByte(cmd[i])
			}
		case ' ', '\t':
			flushWord()
		case '\n', ';', '&', '|', '(', ')', '{', '}', '`':
			flushSeg()
		case '$':
			if i+1 < len(cmd) && cmd[i+1] == '(' {
				flushSeg()
				i++
			} else {
				inWord = true
				cur.WriteByte(c)
			}
		default:
			inWord = true
			cur.WriteByte(c)
		}
	}
	flushSeg()
	return segs
}

// Decide applies the policy to every program the command runs from binDir.
//
//	MISMATCH   deny
//	UNVERIFIED deny (unless the database simply could not be reached: then the
//	           hook could not read, and a refusal must be a verdict)
//	NOSUM      deny (no trust anchor at all: it was allow+note until the private
//	           modules had a second anchor, the rebuild)
//	REBUILD-MISMATCH, UNREBUILDABLE  deny (unless the repository could not be
//	           reached or the rebuild ran out of time: that is a hook that could
//	           not read)
//	error      allow, noted
func (v *Verifier) Decide(command, binDir, home string) Decision {
	var d Decision
	for _, p := range Programs(command, binDir, home) {
		r, err := v.Verify(p)
		name := filepath.Base(p)
		switch {
		case err != nil:
			d.Notes = append(d.Notes, "sumdb: cannot read "+name+": "+oneLine(err.Error())+" (allowed)")
		case r.Verdict == Mismatch:
			d.Deny = true
			d.Reason = "sumdb: " + name + " is NOT the binary sum.golang.org knows: " + strings.Join(r.Bad, ", ") +
				". Do not run it; reinstall with GOBIN=" + binDir + " go install <path>@<version>"
		case r.Verdict == Unverified && r.Unreachable:
			d.Notes = append(d.Notes, "sumdb: "+name+" unverified, sum.golang.org unreachable (allowed)")
		case r.Verdict == Unverified:
			d.Deny = true
			d.Reason = "sumdb: " + name + " was installed before sum.golang.org could verify it (" + r.Detail +
				"); reinstall the verified version with GOBIN=" + binDir + " go install <path>@<version> once sumdb answers. Never GONOSUMDB."
		case r.Verdict == RebuildMismatch:
			d.Deny = true
			d.Reason = "sumdb: " + name + " is NOT what its repository builds: " + r.Detail +
				". Do not run it; reinstall with staletools -install-private <module>/<cmd>@<tag>"
		case r.Verdict == Unrebuildable && r.Unreachable:
			d.Notes = append(d.Notes, "sumdb: "+name+" could not be rebuilt in time or the repository is unreachable ("+r.Detail+") (allowed)")
		case r.Verdict == Unrebuildable:
			d.Deny = true
			d.Reason = "sumdb: " + name + " is a private-module binary that cannot be rebuilt (" + r.Detail +
				"); reinstall with staletools -install-private <module>/<cmd>@<tag>. Never relax sumdb."
		case r.Verdict == NoSum:
			d.Deny = true
			d.Reason = "sumdb: " + name + " has no trust anchor (" + r.Detail +
				"); public module: reinstall with GOBIN=" + binDir + " go install <path>@<version>; private module (listed in the config): staletools -install-private <module>/<cmd>@<tag>"
		}
		if d.Deny {
			return d
		}
	}
	return d
}
