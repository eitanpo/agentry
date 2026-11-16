package ask

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"time"
)

// xdgDir is $<variable>/agentry, or ~/<fallback>/agentry where the variable is
// unset, empty or relative — the Base Directory Specification's rule for an
// invalid value, and the one agentry's settings file already follows.
func xdgDir(variable, fallback string) (string, error) {
	if base := os.Getenv(variable); filepath.IsAbs(base) {
		return filepath.Join(base, "agentry"), nil
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return "", fmt.Errorf("no home directory for agentry's %s: %w", variable, err)
	}
	return filepath.Join(home, fallback, "agentry"), nil
}

// Cache holds answers already paid for, one file per request.
type Cache struct {
	Dir string
}

// OpenCache is the cache under $XDG_CACHE_HOME/agentry/ask/.
func OpenCache() (Cache, error) {
	dir, err := xdgDir("XDG_CACHE_HOME", ".cache")
	if err != nil {
		return Cache{}, err
	}
	return Cache{Dir: filepath.Join(dir, "ask")}, nil
}

// Key names a request's entry: the exact bytes sent and the model. Any change
// to the turns, the window, the context, the tier, the question or the model
// changes the bytes, so it gets a fresh answer; a change to --min or --all does
// not, so re-cutting a run costs nothing.
func Key(body []byte, model string) string {
	h := sha256.New()
	h.Write(body)
	h.Write([]byte{0})
	h.Write([]byte(model))
	return hex.EncodeToString(h.Sum(nil))
}

// Get returns the cached response for a key. An entry that will not read is a
// miss rather than an error: the cost of a bad entry is one request.
func (c Cache) Get(key string) (Response, bool) {
	raw, err := os.ReadFile(filepath.Join(c.Dir, key+".json"))
	if err != nil {
		return Response{}, false
	}
	var r Response
	if err := json.Unmarshal(raw, &r); err != nil {
		return Response{}, false
	}
	return r, true
}

// Put stores a response. It writes a temporary file beside the entry and
// renames it into place, so a run reading the same key at the same moment sees
// the whole entry or none.
func (c Cache) Put(key string, r Response) error {
	if err := os.MkdirAll(c.Dir, 0o700); err != nil {
		return err
	}
	raw, err := json.Marshal(r)
	if err != nil {
		return err
	}
	tmp, err := os.CreateTemp(c.Dir, key+".*.tmp")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name()) // a no-op once the rename has moved it
	if _, err := tmp.Write(raw); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	return os.Rename(tmp.Name(), filepath.Join(c.Dir, key+".json"))
}

// RunRecord is one line of the run log: counts only, never a question, a turn
// or an answer. What it lets a later reader judge is cost: how many requests a
// form of the verb sends, how many the cache saved, and how often the provider
// pushed back.
type RunRecord struct {
	Start       time.Time `json:"start"`
	Seconds     float64   `json:"seconds"`
	Form        string    `json:"form"`
	Exit        int       `json:"exit"`
	DryRun      bool      `json:"dryRun,omitempty"`
	Sessions    int       `json:"sessions"`
	Requests    int       `json:"requests"`
	Asked       int       `json:"asked"`
	Cached      int       `json:"cached"`
	Refused     int       `json:"refused"`
	Retried     int       `json:"retried"`
	InputTokens int       `json:"inputTokens"`
}

// RunLogPath is $XDG_STATE_HOME/agentry/ask-runs.jsonl.
func RunLogPath() (string, error) {
	dir, err := xdgDir("XDG_STATE_HOME", filepath.Join(".local", "state"))
	if err != nil {
		return "", err
	}
	return filepath.Join(dir, "ask-runs.jsonl"), nil
}

// AppendRun adds one record to the run log in a single write to a file opened
// for appending, so two runs finishing together do not interleave their lines.
func AppendRun(path string, r RunRecord) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	line, err := json.Marshal(r)
	if err != nil {
		return err
	}
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_APPEND, 0o600)
	if err != nil {
		return err
	}
	if _, err := f.Write(append(line, '\n')); err != nil {
		f.Close()
		return err
	}
	return f.Close()
}
