package sumverify

import (
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"golang.org/x/mod/sumdb"
)

// DefaultBase and DefaultKey are the checksum database the Go toolchain
// trusts. The key is cmd/go/internal/modfetch/key.go, copied from the go1.27.4
// source tree; every record and tree head is verified against it by
// golang.org/x/mod/sumdb, so the transport (and any proxy in between) is not
// trusted.
const (
	DefaultBase = "https://sum.golang.org"
	DefaultKey  = "sum.golang.org+033de0ae+Ac4zctda0e5eza+HJyk9SxEdh+s3Ux18htTTAD8OuAn8"
)

// maxBody bounds one remote response. A tile of height 8 is 8 KiB and a lookup
// record is a few lines; 1 MiB is generous and refuses a hostile stream.
const maxBody = 1 << 20

// StatusError is a non-200 answer from the database.
type StatusError struct {
	Path string
	Code int
}

func (e *StatusError) Error() string { return fmt.Sprintf("GET %s: HTTP %d", e.Path, e.Code) }

// NotYetPublished reports the answers that mean "the database does not know
// this module version (yet)", as opposed to "the database could not be asked".
func (e *StatusError) NotYetPublished() bool { return e.Code == 404 || e.Code == 410 }

// Ops implements sumdb.ClientOps over HTTP with durable files under Dir.
//
// It is deliberately NOT configurable from the environment: GOPROXY, GOSUMDB,
// GONOSUMDB and friends are exactly the knobs this package exists to be
// immune to.
type Ops struct {
	Base string // no trailing slash
	Key  string // verifier key
	Dir  string // durable directory (config/ and cache/)
	HTTP *http.Client

	mu      sync.Mutex
	lastErr error
	secErr  string
}

// NewOps returns the production configuration rooted at dir.
func NewOps(dir string) *Ops {
	return &Ops{Base: DefaultBase, Key: DefaultKey, Dir: dir,
		HTTP: &http.Client{Timeout: 20 * time.Second}}
}

func (o *Ops) resetErr() {
	o.mu.Lock()
	o.lastErr, o.secErr = nil, ""
	o.mu.Unlock()
}

func (o *Ops) remoteErr() (error, string) {
	o.mu.Lock()
	defer o.mu.Unlock()
	return o.lastErr, o.secErr
}

func (o *Ops) fail(err error) ([]byte, error) {
	o.mu.Lock()
	o.lastErr = err
	o.mu.Unlock()
	return nil, err
}

// ReadRemote implements sumdb.ClientOps.
func (o *Ops) ReadRemote(path string) ([]byte, error) {
	if !strings.HasPrefix(path, "/lookup/") && !strings.HasPrefix(path, "/tile/") {
		return o.fail(fmt.Errorf("refusing remote path %q", path))
	}
	resp, err := o.HTTP.Get(o.Base + path)
	if err != nil {
		return o.fail(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return o.fail(&StatusError{Path: path, Code: resp.StatusCode})
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, maxBody+1))
	if err != nil {
		return o.fail(err)
	}
	if len(data) > maxBody {
		return o.fail(fmt.Errorf("GET %s: response over %d bytes", path, maxBody))
	}
	return data, nil
}

// file maps a config/cache name onto a path that cannot leave root.
func file(root, name string) (string, error) {
	if name == "" || strings.Contains(name, "..") || strings.ContainsRune(name, 0) || strings.ContainsRune(name, '\\') {
		return "", fmt.Errorf("refusing file name %q", name)
	}
	p := filepath.Join(root, filepath.FromSlash(name))
	if !strings.HasPrefix(p, filepath.Clean(root)+string(filepath.Separator)) {
		return "", fmt.Errorf("refusing file name %q", name)
	}
	return p, nil
}

// ReadConfig implements sumdb.ClientOps: the key, and the latest tree head.
func (o *Ops) ReadConfig(name string) ([]byte, error) {
	if name == "key" {
		return []byte(o.Key), nil
	}
	p, err := file(filepath.Join(o.Dir, "config"), name)
	if err != nil {
		return nil, err
	}
	data, err := os.ReadFile(p)
	if errors.Is(err, os.ErrNotExist) {
		return []byte{}, nil // bootstrap: an empty tree
	}
	return data, err
}

// WriteConfig implements sumdb.ClientOps with compare-then-rename.
func (o *Ops) WriteConfig(name string, old, new []byte) error {
	if name == "key" {
		return errors.New("cannot write key")
	}
	p, err := file(filepath.Join(o.Dir, "config"), name)
	if err != nil {
		return err
	}
	cur, err := os.ReadFile(p)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	if len(cur) > 0 && string(cur) != string(old) {
		return sumdb.ErrWriteConflict
	}
	return writeAtomic(p, new)
}

// ReadCache implements sumdb.ClientOps.
func (o *Ops) ReadCache(name string) ([]byte, error) {
	p, err := file(filepath.Join(o.Dir, "cache"), name)
	if err != nil {
		return nil, err
	}
	data, err := os.ReadFile(p)
	if err == nil && len(data) == 0 {
		err = os.ErrNotExist
	}
	return data, err
}

// WriteCache implements sumdb.ClientOps. A failure only costs a re-fetch.
func (o *Ops) WriteCache(name string, data []byte) {
	if p, err := file(filepath.Join(o.Dir, "cache"), name); err == nil {
		_ = writeAtomic(p, data)
	}
}

// Log implements sumdb.ClientOps.
func (o *Ops) Log(string) {}

// SecurityError implements sumdb.ClientOps: the database lied, or a cached
// tree head contradicts it. Recorded, so the verdict can say so.
func (o *Ops) SecurityError(msg string) {
	o.mu.Lock()
	o.secErr = msg
	o.mu.Unlock()
}

// createTemp is os.CreateTemp; a variable so a test can make the write fail.
var createTemp = os.CreateTemp

func writeAtomic(p string, data []byte) error {
	if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
		return err
	}
	f, err := createTemp(filepath.Dir(p), ".tmp-*")
	if err != nil {
		return err
	}
	_, werr := f.Write(data)
	cerr := f.Close()
	if werr != nil || cerr != nil {
		os.Remove(f.Name())
		return errors.Join(werr, cerr)
	}
	if err := os.Rename(f.Name(), p); err != nil {
		os.Remove(f.Name())
		return err
	}
	return nil
}
