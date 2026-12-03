package sumverify

import (
	"errors"
	"fmt"
	"io"
	"os"
	"strings"

	"golang.org/x/mod/module"
)

// Limits on the private-module config: it is read by the hook before every Bash
// call, and it is the one input that names where code is cloned from.
const (
	maxConfigBytes = 64 << 10
	maxConfigLines = 256
	maxConfigLine  = 256
)

// PrivateConfig lists the module prefixes whose binaries cannot be confirmed by
// sum.golang.org (a private repository is never in the database) and are
// verified by REBUILDING them from the repository instead.
//
// File format, one prefix per line, '#' starts a comment:
//
//	github.com/go-tex/measure
//
// A prefix names the repository: its clone URL is "https://" + prefix, never
// anything else, so the file cannot point a clone at ssh, a local path, a URL
// carrying a credential, or a host the line does not spell out.
type PrivateConfig struct {
	Prefixes []string
}

// ParsePrivateConfig reads the file format above. Any malformed line is an
// error naming the line: a config that is only half understood would trust a
// different set of modules than the one its author wrote.
func ParsePrivateConfig(r io.Reader) (*PrivateConfig, error) {
	data, err := io.ReadAll(io.LimitReader(r, maxConfigBytes+1))
	if err != nil {
		return nil, err
	}
	if len(data) > maxConfigBytes {
		return nil, fmt.Errorf("private-module config over %d bytes", maxConfigBytes)
	}
	var c PrivateConfig
	seen := map[string]bool{}
	for n, line := range strings.Split(string(data), "\n") {
		n++
		if i := strings.IndexByte(line, '#'); i >= 0 {
			line = line[:i]
		}
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		if len(c.Prefixes) >= maxConfigLines {
			return nil, fmt.Errorf("line %d: more than %d entries", n, maxConfigLines)
		}
		if err := checkPrefix(line); err != nil {
			return nil, fmt.Errorf("line %d: %w", n, err)
		}
		if !seen[line] {
			seen[line] = true
			c.Prefixes = append(c.Prefixes, line)
		}
	}
	return &c, nil
}

// checkPrefix accepts host/owner/repo (at least three elements, a dotted host),
// and for github.com exactly three: anything longer is a package inside the
// repository, not the repository.
func checkPrefix(p string) error {
	if len(p) > maxConfigLine {
		return errors.New("line too long")
	}
	// Whitespace, '@', ':', '\\', '?' and control characters are all refused by
	// module.CheckPath below ('#' starts a comment, so it never reaches here);
	// TestParsePrivateConfig holds each of them.
	// module.CheckPath accepts "a..b" in the host; a clone URL with an empty
	// DNS label is nobody's repository (found by the fuzzer).
	if strings.Contains(p, "..") || strings.HasSuffix(p, ".") {
		return fmt.Errorf("%q: empty path or host element", p)
	}
	if err := module.CheckPath(p); err != nil {
		return fmt.Errorf("%q: %w", p, err)
	}
	el := strings.Split(p, "/")
	if len(el) < 3 {
		return fmt.Errorf("%q: want host/owner/repo", p)
	}
	if el[0] == "github.com" && len(el) != 3 {
		return fmt.Errorf("%q: a github.com repository is github.com/owner/repo", p)
	}
	return nil
}

// LoadPrivateConfig reads the file at path. A missing file is an empty config:
// no private module is trusted.
func LoadPrivateConfig(path string) (*PrivateConfig, error) {
	f, err := os.Open(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return &PrivateConfig{}, nil
		}
		return nil, err
	}
	defer f.Close()
	return ParsePrivateConfig(f)
}

// Match returns the configured prefix that modPath belongs to: the prefix
// itself or a path below it (with the slash, so "github.com/a/bc" does not
// belong to "github.com/a/b"). The longest wins.
func (c *PrivateConfig) Match(modPath string) (string, bool) {
	var prefixes []string
	if c != nil {
		prefixes = c.Prefixes
	}
	best := ""
	for _, p := range prefixes {
		if (modPath == p || strings.HasPrefix(modPath, p+"/")) && len(p) > len(best) {
			best = p
		}
	}
	return best, best != ""
}

// RepoURL is the clone URL of a configured prefix.
func RepoURL(prefix string) string { return "https://" + prefix }
