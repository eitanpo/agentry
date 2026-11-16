package cli

import (
	"bufio"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/eitanpo/agentry/internal/ask"
	"github.com/eitanpo/agentry/internal/locate"
	"github.com/eitanpo/agentry/internal/parse"
)

const askFixtureID = "ba6b3ded-475b-4c3a-96fe-99698a557d14"

// replayRun points a run at a replay provider, a key, and a cache and run log
// of its own, and returns the requests the provider saw. answer decides each
// reply from the turns a request covers.
func replayRun(t *testing.T, answer func(turns []int) (ask.Response, error)) *[]ask.Request {
	t.Helper()
	t.Setenv(ask.KeyVariable, "test-key-not-real")
	home := t.TempDir()
	t.Setenv("XDG_CACHE_HOME", filepath.Join(home, "cache"))
	t.Setenv("XDG_STATE_HOME", filepath.Join(home, "state"))
	var mu sync.Mutex
	var seen []ask.Request
	orig := newAskProvider
	newAskProvider = func(key string) ask.Provider {
		if key != "test-key-not-real" {
			t.Errorf("provider built with key %q", key)
		}
		return ask.Replay{Answer: func(r ask.Request) (ask.Response, error) {
			mu.Lock()
			seen = append(seen, r)
			mu.Unlock()
			return answer(turnsOf(t, r.State))
		}}
	}
	t.Cleanup(func() { newAskProvider = orig })
	origTTY := stdoutIsTerminal
	stdoutIsTerminal = func() bool { return true }
	t.Cleanup(func() { stdoutIsTerminal = origTTY })
	return &seen
}

// turnsOf reads back which turns a request's state covers.
func turnsOf(t *testing.T, state any) []int {
	raw, _ := json.Marshal(state)
	var s struct {
		Turn  *struct{ Turn int }  `json:"turn"`
		Turns []struct{ Turn int } `json:"turns"`
	}
	if err := json.Unmarshal(raw, &s); err != nil {
		t.Fatal(err)
	}
	if s.Turn != nil {
		return []int{s.Turn.Turn}
	}
	var out []int
	for _, x := range s.Turns {
		out = append(out, x.Turn)
	}
	return out
}

func yesNo(p float64) ask.Response {
	return ask.Response{Answer: ask.Answer{Kind: ask.YesNo, Yes: &p, Probability: p}, InputTokens: 100}
}

// yesOn answers 0.9 for a request covering turn n and 0.1 otherwise.
func yesOn(n int) func([]int) (ask.Response, error) {
	return func(turns []int) (ask.Response, error) {
		for _, x := range turns {
			if x == n {
				return yesNo(0.9), nil
			}
		}
		return yesNo(0.1), nil
	}
}

func fixtureTurns(t *testing.T) int {
	s, err := parse.Load(filepath.Join(parseTestdata, "sample.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	return len(s.Turns)
}

// An unset key stops the run before any session is read, naming the variable.
func TestAskWithoutKeyExits78(t *testing.T) {
	searchFixture(t, "sample.jsonl", askFixtureID)
	seen := replayRun(t, yesOn(1))
	t.Setenv(ask.KeyVariable, "")
	code, _, stderr := exec("ask", "the user corrected the assistant")
	if code != exConfig || !strings.Contains(stderr, ask.KeyVariable) {
		t.Fatalf("code %d, stderr %q", code, stderr)
	}
	if len(*seen) != 0 {
		t.Errorf("sent %d requests without a key", len(*seen))
	}
}

// The bare form asks every turn of the session view would render and prints
// only the likely yes, closing on how many turns were asked.
func TestAskBareFormPrintsLikelyYes(t *testing.T) {
	searchFixture(t, "sample.jsonl", askFixtureID)
	n := fixtureTurns(t)
	seen := replayRun(t, yesOn(2))
	code, stdout, stderr := exec("ask", "the user corrected the assistant")
	if code != 0 {
		t.Fatalf("code %d: %s", code, stderr)
	}
	if len(*seen) != n {
		t.Errorf("asked %d turns of %d", len(*seen), n)
	}
	if !strings.Contains(stdout, "0.90  turn 2") || strings.Contains(stdout, "turn 1\n") {
		t.Errorf("stdout:\n%s", stdout)
	}
	if want := "1 of " + itoa(n) + " turns"; !strings.Contains(stdout, want) {
		t.Errorf("stdout lacks %q:\n%s", want, stdout)
	}
	q := (*seen)[0].Question
	if q.Kind != ask.YesNo || q.Text != "the user corrected the assistant" || (*seen)[0].Model != ask.DefaultModel {
		t.Errorf("request = %+v", (*seen)[0])
	}
}

func itoa(n int) string {
	b, _ := json.Marshal(n)
	return string(b)
}

// --all prints every turn; a run with nothing likely yes says so at a terminal
// and prints nothing through a pipe.
func TestAskAllAndNothingFound(t *testing.T) {
	searchFixture(t, "sample.jsonl", askFixtureID)
	n := fixtureTurns(t)
	replayRun(t, yesOn(-1))
	_, stdout, _ := exec("ask", "x", "--all")
	if got := strings.Count(stdout, "0.10  turn"); got != n {
		t.Errorf("--all printed %d rows of %d:\n%s", got, n, stdout)
	}
	code, stdout, _ := exec("ask", "x")
	if code != 0 || !strings.Contains(stdout, "no turn is likely yes") {
		t.Errorf("code %d, stdout %q", code, stdout)
	}
	stdoutIsTerminal = func() bool { return false }
	if _, stdout, _ := exec("ask", "x"); stdout != "" {
		t.Errorf("piped empty run printed %q", stdout)
	}
}

// longFixture writes a session of n plain turns into the project folder for a
// fresh working directory. No checked-in log is long enough to hold several
// windows.
func longFixture(t *testing.T, n int, id string) {
	t.Helper()
	t.Chdir(t.TempDir())
	cwd, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	root := t.TempDir()
	orig := locate.ProjectsRoot
	locate.ProjectsRoot = root
	t.Cleanup(func() { locate.ProjectsRoot = orig })
	dir := filepath.Join(root, locate.ProjectDirName(cwd))
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	var b strings.Builder
	for i := 1; i <= n; i++ {
		fmt.Fprintf(&b, `{"type":"user","timestamp":"2026-05-27T10:%02d:00Z","cwd":%q,"message":{"role":"user","content":"prompt %d"}}`+"\n", i, cwd, i)
		fmt.Fprintf(&b, `{"type":"assistant","timestamp":"2026-05-27T10:%02d:05Z","cwd":%q,"message":{"role":"assistant","model":"claude-opus-4-7","usage":{"input_tokens":1,"output_tokens":1},"content":[{"type":"text","text":"reply %d"}]}}`+"\n", i, cwd, i)
	}
	if err := os.WriteFile(filepath.Join(dir, id+".jsonl"), []byte(b.String()), 0o644); err != nil {
		t.Fatal(err)
	}
}

// ask session reads windows in order and stops at the first yes, then prints the
// commands to go next with the id and span filled in.
func TestAskSessionStopsAtFirstYes(t *testing.T) {
	const id = "0a7c19f0-0000-4000-8000-000000000001"
	longFixture(t, 10, id)
	seen := replayRun(t, yesOn(6))
	code, stdout, stderr := exec("ask", "session", "the user corrected the assistant", "--window", "4")
	if code != 0 {
		t.Fatalf("code %d: %s", code, stderr)
	}
	if len(*seen) != 2 {
		t.Errorf("sent %d windows, want 2: the second, turns 3-6, holds the yes", len(*seen))
	}
	for _, want := range []string{"yes 0.90", "turns 3–6", "agentry ask 'the user corrected the assistant' " + id, "agentry view " + id + " --turn 3-6"} {
		if !strings.Contains(stdout, want) {
			t.Errorf("stdout lacks %q:\n%s", want, stdout)
		}
	}
	*seen = nil
	exec("ask", "session", "the user corrected the assistant", "--window", "4", "--all-windows", "--no-cache")
	if len(*seen) != 4 {
		t.Errorf("--all-windows sent %d windows, want 4", len(*seen))
	}
}

// A request over the size ceiling is a row, the run goes on, and it exits 1
// listing the refusal.
func TestAskRefusalExitsOne(t *testing.T) {
	searchFixture(t, "sample.jsonl", askFixtureID)
	replayRun(t, func(turns []int) (ask.Response, error) {
		if turns[0] == 1 {
			return ask.Response{}, ask.ErrOverSize
		}
		return yesNo(0.9), nil
	})
	code, stdout, stderr := exec("ask", "x")
	if code != 1 {
		t.Fatalf("code %d", code)
	}
	if !hasRow(stdout, "refused: over size", "turn 1") || !hasRow(stdout, "0.90", "turn 2") {
		t.Errorf("stdout:\n%s", stdout)
	}
	if !strings.Contains(stderr, "1 request refused") || !strings.Contains(stderr, "--context") {
		t.Errorf("stderr: %s", stderr)
	}
}

// Each run-stopping failure exits with its own code.
func TestAskFailureExits(t *testing.T) {
	for _, tc := range []struct {
		err  error
		code int
	}{{ask.ErrBusy, exTempFail}, {ask.ErrUnavailable, exUnavailable}, {ask.ErrUnauthorized, exConfig}} {
		t.Run(tc.err.Error(), func(t *testing.T) {
			searchFixture(t, "sample.jsonl", askFixtureID)
			replayRun(t, func([]int) (ask.Response, error) { return ask.Response{}, tc.err })
			if code, _, stderr := exec("ask", "x"); code != tc.code || strings.Contains(stderr, "test-key-not-real") {
				t.Errorf("code %d, want %d; stderr %q", code, tc.code, stderr)
			}
		})
	}
}

// jsonl writes one answer record per turn under the standard envelope, its
// sessionId naming the session.
func TestAskJSONL(t *testing.T) {
	searchFixture(t, "sample.jsonl", askFixtureID)
	n := fixtureTurns(t)
	replayRun(t, yesOn(2))
	_, stdout, _ := exec("ask", "x", "--format", "jsonl")
	sc := bufio.NewScanner(strings.NewReader(stdout))
	lines := 0
	for sc.Scan() {
		var rec struct {
			Type      string     `json:"type"`
			SessionID string     `json:"sessionId"`
			Payload   ask.Record `json:"payload"`
		}
		if err := json.Unmarshal(sc.Bytes(), &rec); err != nil {
			t.Fatal(err)
		}
		if rec.Type != "answer" || rec.SessionID != askFixtureID || rec.Payload.Question != "x" || rec.Payload.Answer == nil {
			t.Errorf("record %+v", rec)
		}
		lines++
	}
	if lines != n {
		t.Errorf("%d records for %d turns", lines, n)
	}
}

// A second run of the same question is answered from the cache.
func TestAskCaches(t *testing.T) {
	searchFixture(t, "sample.jsonl", askFixtureID)
	seen := replayRun(t, yesOn(2))
	exec("ask", "x")
	first := len(*seen)
	exec("ask", "x", "--min", "0.05")
	if len(*seen) != first {
		t.Errorf("a re-cut run sent %d more requests", len(*seen)-first)
	}
	exec("ask", "x", "--no-cache")
	if len(*seen) != 2*first {
		t.Errorf("--no-cache sent %d, want %d", len(*seen)-first, first)
	}
}

// --dry-run sends nothing, needs no key, and estimates the cost.
func TestAskDryRun(t *testing.T) {
	searchFixture(t, "sample.jsonl", askFixtureID)
	seen := replayRun(t, yesOn(2))
	t.Setenv(ask.KeyVariable, "")
	code, stdout, stderr := exec("ask", "session", "x", "--dry-run")
	if code != 0 || len(*seen) != 0 {
		t.Fatalf("code %d, sent %d: %s", code, len(*seen), stderr)
	}
	if !strings.Contains(stdout, "would ask up to") || !strings.Contains(stdout, "~$") {
		t.Errorf("stdout: %s", stdout)
	}
}

// Each run appends one line of counts, holding no question or answer.
func TestAskRecordsTheRun(t *testing.T) {
	searchFixture(t, "sample.jsonl", askFixtureID)
	replayRun(t, yesOn(2))
	exec("ask", "a secret question")
	path, _ := ask.RunLogPath()
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Count(string(raw), "\n") != 1 || strings.Contains(string(raw), "secret") {
		t.Errorf("run log: %s", raw)
	}
	var rec ask.RunRecord
	if err := json.Unmarshal(raw, &rec); err != nil || rec.Asked != fixtureTurns(t) || rec.Form != "one" {
		t.Errorf("record %+v, %v", rec, err)
	}
}

// A choice is sent as a choice and printed with its option.
func TestAskChoice(t *testing.T) {
	searchFixture(t, "sample.jsonl", askFixtureID)
	seen := replayRun(t, func([]int) (ask.Response, error) {
		return ask.Response{Answer: ask.Answer{Kind: ask.Choice, Choice: "edit", Probability: 0.7, Options: map[string]float64{"edit": 0.7, "answer": 0.3}}}, nil
	})
	_, stdout, _ := exec("ask", "what was it doing", "--choices", "edit,answer")
	if q := (*seen)[0].Question; q.Kind != ask.Choice || len(q.Options) != 2 {
		t.Errorf("question %+v", q)
	}
	if !strings.Contains(stdout, "edit 0.70") {
		t.Errorf("stdout: %s", stdout)
	}
}

// Flags that belong to another form, or contradict each other, are usage errors
// before anything is read or sent.
func TestAskUsageErrors(t *testing.T) {
	t.Setenv(ask.KeyVariable, "test-key-not-real")
	for _, args := range [][]string{
		{"ask", "x", "--whole"},
		{"ask", "turn", "x", "--window", "4"},
		{"ask", "session", "x", "--context", "2"},
		{"ask", "x", "--choices", "a,b", "--scale", "c,d"},
		{"ask", "x", "--choices", "a"},
		{"ask", "session", "x", "--choices", "a,b"},
		{"ask", "x", "--session", "abc"},
		{"ask", "turn", "x", "--session", "abc", "--since", "7d"},
		{"ask", "x", "abc", "--from", "cli"},
		{"ask", "x", "--state", "everything"},
		{"ask", "x", "--min", "2"},
		{"ask", "x", "--dry-run", "--format", "json"},
		{"ask", "turn"},
		{"ask", "  "},
	} {
		if code, _, stderr := exec(args...); code != exUsage {
			t.Errorf("%v: code %d, stderr %q", args, code, stderr)
		}
	}
}

// `agentry schema answer` describes the record.
func TestAskSchema(t *testing.T) {
	code, stdout, _ := exec("schema", "answer")
	if code != 0 || !strings.Contains(stdout, "crossesCompaction") || !strings.Contains(stdout, "turns") {
		t.Errorf("code %d:\n%s", code, stdout)
	}
}

// hasRow reports whether some line of out holds these fields in order, however
// the columns pad them.
func hasRow(out string, fields ...string) bool {
	for _, line := range strings.Split(out, "\n") {
		if strings.Join(strings.Fields(line), " ") == strings.Join(fields, " ") ||
			strings.HasPrefix(strings.Join(strings.Fields(line), " "), strings.Join(fields, " ")+" ") {
			return true
		}
	}
	return false
}

// The settings file's ask section sets the verb's defaults, and a value its flag
// would reject is refused as a settings error.
func TestAskConfig(t *testing.T) {
	searchFixture(t, "sample.jsonl", askFixtureID)
	seen := replayRun(t, yesOn(2))
	set := fileSettings(nil, map[string]map[string]string{"ask": {"provider-model": "jev-test", "state": "prose", "context": "0"}})
	if code, _, stderr := execWith(set, "ask", "x"); code != 0 {
		t.Fatalf("code %d: %s", code, stderr)
	}
	r := (*seen)[0]
	if r.Model != "jev-test" {
		t.Errorf("model %q, want the file's", r.Model)
	}
	if raw, _ := json.Marshal(r.State); strings.Contains(string(raw), `"calls"`) || strings.Contains(string(raw), `"before"`) {
		t.Errorf("state ignores the file's state and context: %s", raw)
	}
	for key, bad := range map[string]string{"window": "1", "min": "1.5", "jobs": "0", "context": "-1", "state": "everything"} {
		err := validateConfig(fileSettings(nil, map[string]map[string]string{"ask": {key: bad}}))
		if err == nil || !strings.Contains(err.Error(), "ask."+key) {
			t.Errorf("ask.%s = %q: %v", key, bad, err)
		}
	}
}

// --state completes to its values, and the session id completes after the
// question but never in its place.
func TestAskCompletion(t *testing.T) {
	searchFixture(t, "sample.jsonl", askFixtureID)
	if _, out, _ := exec("__complete", "ask", "x", "--state", ""); !strings.Contains(out, "prose") || !strings.Contains(out, "all") {
		t.Errorf("--state completion:\n%s", out)
	}
	if _, out, _ := exec("__complete", "ask", ""); strings.Contains(out, askFixtureID) {
		t.Errorf("the question's place completed to an id:\n%s", out)
	}
	for _, args := range [][]string{{"__complete", "ask", "x", ""}, {"__complete", "ask", "turn", "x", ""}} {
		if _, out, _ := exec(args...); !strings.Contains(out, askFixtureID) {
			t.Errorf("%v did not complete the id:\n%s", args, out)
		}
	}
}
