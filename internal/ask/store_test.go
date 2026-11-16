package ask

import (
	"bufio"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// A stored answer reads back under its key, and a key for other bytes or another
// model misses.
func TestCacheRoundTrip(t *testing.T) {
	c := Cache{Dir: filepath.Join(t.TempDir(), "ask")}
	yes := 0.8
	key := Key([]byte(`{"state":1}`), "jev-1.14.0")
	if _, ok := c.Get(key); ok {
		t.Fatal("empty cache hit")
	}
	if err := c.Put(key, Response{Answer: Answer{Kind: YesNo, Yes: &yes, Probability: yes}, InputTokens: 9}); err != nil {
		t.Fatal(err)
	}
	got, ok := c.Get(key)
	if !ok || got.Answer.Yes == nil || *got.Answer.Yes != 0.8 || got.InputTokens != 9 {
		t.Fatalf("got %+v, %v", got, ok)
	}
	for _, other := range []string{Key([]byte(`{"state":2}`), "jev-1.14.0"), Key([]byte(`{"state":1}`), "jev-1.13.0")} {
		if _, ok := c.Get(other); ok {
			t.Errorf("key %s hit an entry stored under another", other)
		}
	}
	entries, _ := os.ReadDir(c.Dir)
	for _, e := range entries {
		if strings.HasSuffix(e.Name(), ".tmp") {
			t.Errorf("temporary file left behind: %s", e.Name())
		}
	}
}

// A corrupt entry is a miss, not an error.
func TestCacheCorruptEntryMisses(t *testing.T) {
	c := Cache{Dir: t.TempDir()}
	if err := os.WriteFile(filepath.Join(c.Dir, "k.json"), []byte("{not json"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, ok := c.Get("k"); ok {
		t.Error("a corrupt entry was read as a hit")
	}
}

// The cache and the run log follow the XDG variables, and fall back under home
// when a variable is relative.
func TestXDGPaths(t *testing.T) {
	base := t.TempDir()
	t.Setenv("XDG_CACHE_HOME", base)
	t.Setenv("XDG_STATE_HOME", base)
	c, _ := OpenCache()
	if c.Dir != filepath.Join(base, "agentry", "ask") {
		t.Errorf("cache dir = %s", c.Dir)
	}
	if p, _ := RunLogPath(); p != filepath.Join(base, "agentry", "ask-runs.jsonl") {
		t.Errorf("run log = %s", p)
	}
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("XDG_STATE_HOME", "relative/dir")
	if p, _ := RunLogPath(); p != filepath.Join(home, ".local", "state", "agentry", "ask-runs.jsonl") {
		t.Errorf("relative XDG_STATE_HOME gave %s", p)
	}
}

// Each run appends one line of counts.
func TestAppendRun(t *testing.T) {
	path := filepath.Join(t.TempDir(), "agentry", "ask-runs.jsonl")
	for i := range 2 {
		if err := AppendRun(path, RunRecord{Start: time.Unix(0, 0).UTC(), Form: "turn", Asked: i}); err != nil {
			t.Fatal(err)
		}
	}
	f, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	var lines int
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		var r RunRecord
		if err := json.Unmarshal(sc.Bytes(), &r); err != nil {
			t.Fatalf("line %d: %v", lines+1, err)
		}
		if r.Asked != lines {
			t.Errorf("line %d asked = %d", lines+1, r.Asked)
		}
		lines++
	}
	if lines != 2 {
		t.Errorf("%d lines, want 2", lines)
	}
}
