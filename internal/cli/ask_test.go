package cli

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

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

// sessionsFixture writes one project holding a session per id, each with the
// given number of turns, the first id the oldest and each next one a day later.
func sessionsFixture(t *testing.T, turns map[string]int, order []string) {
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
	for day, id := range order {
		var b strings.Builder
		for i := 1; i <= turns[id]; i++ {
			fmt.Fprintf(&b, `{"type":"user","timestamp":"2026-05-%02dT10:%02d:00Z","cwd":%q,"message":{"role":"user","content":"prompt %d of %s"}}`+"\n", 10+day, i, cwd, i, id[:4])
			fmt.Fprintf(&b, `{"type":"assistant","timestamp":"2026-05-%02dT10:%02d:05Z","cwd":%q,"message":{"role":"assistant","model":"claude-opus-4-7","usage":{"input_tokens":1,"output_tokens":1},"content":[{"type":"text","text":"reply %d"}]}}`+"\n", 10+day, i, cwd, i)
		}
		if err := os.WriteFile(filepath.Join(dir, id+".jsonl"), []byte(b.String()), 0o644); err != nil {
			t.Fatal(err)
		}
	}
}

// Rows across several sessions keep the order they print in whatever order
// their answers arrive: ask turn ranks and breaks ties by session, and ask
// session lists sessions oldest first. Answers here arrive in reverse.
func TestAskManySessionsKeepOrder(t *testing.T) {
	ids := []string{"aaaa0000-0000-4000-8000-000000000001", "bbbb0000-0000-4000-8000-000000000002", "cccc0000-0000-4000-8000-000000000003"}
	sessionsFixture(t, map[string]int{ids[0]: 3, ids[1]: 3, ids[2]: 3}, ids)
	replayRun(t, func(turns []int) (ask.Response, error) {
		// Later turns answer first, so arrival order is not row order.
		time.Sleep(time.Duration(4-turns[0]) * 5 * time.Millisecond)
		return yesNo(0.9), nil
	})
	_, stdout, _ := exec("ask", "turn", "x")
	var order []string
	for _, line := range strings.Split(stdout, "\n") {
		for _, id := range ids {
			if strings.Contains(line, id[:4]) {
				order = append(order, id[:4])
			}
		}
	}
	if strings.Join(order, " ") != "cccc cccc cccc bbbb bbbb bbbb aaaa aaaa aaaa" {
		t.Errorf("ask turn row order %v:\n%s", order, stdout)
	}
	_, stdout, _ = exec("ask", "session", "x")
	if a, c := strings.Index(stdout, "aaaa"), strings.Index(stdout, "cccc"); a < 0 || c < 0 || a > c {
		t.Errorf("ask session rows not oldest first:\n%s", stdout)
	}
	// --format json is a document read whole, so it keeps selection order and,
	// within a session, turn order — not the order answers came back in.
	_, stdout, _ = exec("ask", "turn", "x", "--format", "json", "--all")
	var records []ask.Record
	if err := json.Unmarshal([]byte(stdout), &records); err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, r := range records {
		got = append(got, fmt.Sprintf("%s%d", r.Session[:1], r.Turns[0]))
	}
	if strings.Join(got, " ") != "c1 c2 c3 b1 b2 b3 a1 a2 a3" {
		t.Errorf("json order %v, want selection then turn order", got)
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
	// At the default context of 0 there is no smaller --context to suggest.
	if !strings.Contains(stderr, "1 request refused") || !strings.Contains(stderr, "--state prose") || strings.Contains(stderr, "--context") {
		t.Errorf("stderr: %s", stderr)
	}
	if _, _, stderr := exec("ask", "x", "--context", "1"); !strings.Contains(stderr, "a smaller --context") {
		t.Errorf("with --context 1, stderr: %s", stderr)
	}
}

// A turn goes alone unless --context asks for the exchanges before it: sent
// with the turn before, it is answered for what that turn did.
func TestAskSendsTurnAlone(t *testing.T) {
	searchFixture(t, "sample.jsonl", askFixtureID)
	seen := replayRun(t, yesOn(2))
	if code, _, stderr := exec("ask", "x"); code != 0 {
		t.Fatalf("code %d: %s", code, stderr)
	}
	if len(*seen) < 2 {
		t.Fatalf("%d requests, want one per turn", len(*seen))
	}
	for _, r := range *seen {
		if raw, _ := json.Marshal(r.State); strings.Contains(string(raw), `"before"`) {
			t.Errorf("default run sent an earlier exchange: %s", raw)
		}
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

// An interrupt mid-run prints the answers that finished, records the run and
// exits 130, rather than killing the process and losing what was paid for. The
// test sends itself a real SIGINT, so a run that stopped catching it would end
// the test binary, which fails as loudly as an assertion.
func TestAskInterruptKeepsFinishedAnswers(t *testing.T) {
	searchFixture(t, "sample.jsonl", askFixtureID)
	firstAnswered := make(chan struct{})
	interrupt := interrupter()
	providerRun(t, func(ctx context.Context, turns []int) (ask.Response, error) {
		if turns[0] == 1 {
			close(firstAnswered)
			return yesNo(0.9), nil
		}
		<-firstAnswered
		return ask.Response{}, interrupt(ctx)
	})
	code, stdout, stderr := exec("ask", "x")
	if code != exInterrupted {
		t.Fatalf("code %d, stderr: %s", code, stderr)
	}
	if !hasRow(stdout, "0.90", "turn 1") || !strings.Contains(stdout, "1 of 3 turns, 2 not asked") || !strings.Contains(stderr, "interrupted") {
		t.Errorf("stdout:\n%s\nstderr: %s", stdout, stderr)
	}
	path, _ := ask.RunLogPath()
	if raw, err := os.ReadFile(path); err != nil || !strings.Contains(string(raw), `"exit":130`) {
		t.Errorf("run log: %s, %v", raw, err)
	}
}

// A session whose windows were cut off before any said yes is not finished,
// not a no: its later windows were never asked. Both run-stopping exits that
// print what finished — an interrupt and a provider busy throughout — are held
// to it.
func TestAskSessionUnfinishedIsNotANo(t *testing.T) {
	for _, tc := range []struct {
		name string
		stop func(ctx context.Context) error
		code int
	}{
		{"interrupted", interrupter(), exInterrupted},
		{"busy", func(context.Context) error { return ask.ErrBusy }, exTempFail},
	} {
		t.Run(tc.name, func(t *testing.T) {
			longFixture(t, 10, "0a7c19f0-0000-4000-8000-000000000002")
			providerRun(t, func(ctx context.Context, turns []int) (ask.Response, error) {
				if turns[0] == 1 {
					return yesNo(0.1), nil
				}
				return ask.Response{}, tc.stop(ctx)
			})
			code, stdout, stderr := exec("ask", "session", "x", "--window", "4")
			if code != tc.code {
				t.Fatalf("code %d, stderr: %s", code, stderr)
			}
			if !strings.Contains(stdout, "not finished") || strings.Contains(stdout, "no 0.10") {
				t.Errorf("stdout:\n%s", stdout)
			}
		})
	}
}

// --format jsonl writes each answer as it arrives, so a reader can act on the
// first record while later requests are still out. The provider holds every
// answer after the first until stdout has been written to; a run that buffers
// its records never writes, and the held requests give up at the ceiling.
func TestAskJSONLStreams(t *testing.T) {
	searchFixture(t, "sample.jsonl", askFixtureID)
	out := &firstWriteSignal{written: make(chan struct{})}
	providerRun(t, func(ctx context.Context, turns []int) (ask.Response, error) {
		if turns[0] == 1 {
			return yesNo(0.9), nil
		}
		select {
		case <-out.written:
			return yesNo(0.1), nil
		case <-time.After(5 * time.Second): // a ceiling only a buffering run reaches
			return ask.Response{}, errors.New("no record was written while this request was out")
		case <-ctx.Done():
			return ask.Response{}, ctx.Err()
		}
	})
	root := newRootCmd("test", nil)
	root.SetOut(out)
	var errBuf strings.Builder
	root.SetErr(&errBuf)
	if code := run(root, []string{"ask", "x", "--format", "jsonl"}); code != 0 {
		t.Fatalf("code %d: %s", code, errBuf.String())
	}
	if n := strings.Count(out.String(), "\n"); n != fixtureTurns(t) {
		t.Errorf("%d records, want one per turn:\n%s", n, out.String())
	}
}

// firstWriteSignal is a writer that closes written on its first write.
type firstWriteSignal struct {
	mu      sync.Mutex
	b       strings.Builder
	written chan struct{}
	once    sync.Once
}

func (w *firstWriteSignal) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.once.Do(func() { close(w.written) })
	return w.b.Write(p)
}

func (w *firstWriteSignal) String() string {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.b.String()
}

// Sessions a stopped run never read are not asked, never "no turns" and never a
// no, and the turn forms' closing count names them apart, having no turns of
// theirs to count. One job holds one session, so an interrupt on the first
// request leaves the other four unread.
func TestAskUnreachedSessions(t *testing.T) {
	ids := []string{
		"aaaa0000-0000-4000-8000-000000000001", "bbbb0000-0000-4000-8000-000000000002",
		"cccc0000-0000-4000-8000-000000000003", "dddd0000-0000-4000-8000-000000000004",
		"eeee0000-0000-4000-8000-000000000005",
	}
	for _, form := range []string{"turn", "session"} {
		t.Run(form, func(t *testing.T) {
			turns := map[string]int{}
			for _, id := range ids {
				turns[id] = 3
			}
			sessionsFixture(t, turns, ids)
			interrupt := interrupter()
			providerRun(t, func(ctx context.Context, _ []int) (ask.Response, error) {
				return ask.Response{}, interrupt(ctx)
			})
			code, stdout, stderr := exec("ask", form, "x", "--jobs", "1")
			if code != exInterrupted {
				t.Fatalf("code %d: %s", code, stderr)
			}
			if form == "turn" && !strings.Contains(stdout, "4 sessions not reached") {
				t.Errorf("closing count does not name the unreached sessions:\n%s", stdout)
			}
			if form == "session" && (strings.Count(stdout, "not asked") != len(ids) || strings.Contains(stdout, "no turns")) {
				t.Errorf("want every session not asked:\n%s", stdout)
			}
		})
	}
}

// A dry run stopped before reading every session says its figures leave those
// out, rather than printing a partial estimate as the whole one. A context
// cancelled before the run stands in for the interrupt.
func TestAskDryRunStoppedSaysSo(t *testing.T) {
	searchFixture(t, "sample.jsonl", askFixtureID)
	replayRun(t, yesOn(2))
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	root := newRootCmd("test", nil)
	root.SetContext(ctx)
	var out, errBuf strings.Builder
	root.SetOut(&out)
	root.SetErr(&errBuf)
	code := run(root, []string{"ask", "x", "--dry-run"})
	if code != exInterrupted || !strings.Contains(out.String(), "stopped before reading 1 session") || !strings.Contains(errBuf.String(), "estimate above covers only") {
		t.Errorf("code %d\nstdout: %s\nstderr: %s", code, out.String(), errBuf.String())
	}
}

// At a terminal the run draws a progress line on stderr and erases it before
// anything else prints; elsewhere it draws nothing.
func TestAskProgressLine(t *testing.T) {
	for _, tty := range []bool{true, false} {
		searchFixture(t, "sample.jsonl", askFixtureID)
		replayRun(t, yesOn(2))
		orig := stderrIsTerminal
		stderrIsTerminal = func() bool { return tty }
		_, _, stderr := exec("ask", "x", "--no-cache")
		stderrIsTerminal = orig
		drawn, erased := strings.LastIndex(stderr, "asking: "), strings.LastIndex(stderr, "\r\x1b[K")
		switch {
		case tty && (drawn < 0 || erased < drawn):
			t.Errorf("at a terminal, the progress line was not drawn and then erased: %q", stderr)
		case !tty && drawn >= 0:
			t.Errorf("off a terminal, a progress line was drawn: %q", stderr)
		}
	}
}

// providerRun is replayRun with a provider that sees the run's context, for a
// test that has to wait on the run's own cancellation.
func providerRun(t *testing.T, answer func(ctx context.Context, turns []int) (ask.Response, error)) {
	t.Helper()
	replayRun(t, nil) // its key, cache, run log and terminal; the provider is replaced below
	newAskProvider = func(string) ask.Provider { return contextProvider{t, answer} }
}

type contextProvider struct {
	t      *testing.T
	answer func(ctx context.Context, turns []int) (ask.Response, error)
}

func (p contextProvider) Ask(ctx context.Context, r ask.Request) (ask.Response, ask.Attempts, error) {
	resp, err := p.answer(ctx, turnsOf(p.t, r.State))
	return resp, 0, err
}

// interrupter returns a stop that sends this process one real SIGINT and then
// waits for the run to cancel itself in answer. The ten seconds are a ceiling
// only a run that stopped catching the signal reaches; a working run cancels
// within milliseconds, and a run with no handler at all is killed outright.
func interrupter() func(ctx context.Context) error {
	var once sync.Once
	return func(ctx context.Context) error {
		once.Do(func() { _ = syscall.Kill(os.Getpid(), syscall.SIGINT) })
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(10 * time.Second):
			return errors.New("the interrupt never cancelled the run")
		}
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
// before anything is read or sent. Each case also checks the message names what
// it is about: a run that got past the check fails to find a project here, which
// exits with the same usage code and would pass on the code alone.
func TestAskUsageErrors(t *testing.T) {
	t.Setenv(ask.KeyVariable, "test-key-not-real")
	for _, tc := range []struct {
		args  []string
		names string
	}{
		{[]string{"ask", "x", "--whole"}, "--whole"},
		{[]string{"ask", "turn", "x", "--window", "4"}, "--window"},
		{[]string{"ask", "session", "x", "--context", "2"}, "--context"},
		{[]string{"ask", "session", "x", "--all"}, "--all"},
		{[]string{"ask", "x", "--choices", "a,b", "--scale", "c,d"}, "--choices and --scale"},
		{[]string{"ask", "x", "--choices", "a"}, "at least two"},
		{[]string{"ask", "session", "x", "--choices", "a,b"}, "--whole"},
		{[]string{"ask", "x", "--session", "abc"}, "--session"},
		{[]string{"ask", "turn", "x", "--session", "abc", "--since", "7d"}, "--since"},
		{[]string{"ask", "x", "abc", "--from", "cli"}, "--from"},
		{[]string{"ask", "x", "--state", "everything"}, "--state"},
		{[]string{"ask", "x", "--min", "2"}, "--min"},
		{[]string{"ask", "x", "--dry-run", "--format", "json"}, "--dry-run"},
		{[]string{"ask", "turn"}, "no question"},
		{[]string{"ask", "  "}, "empty"},
	} {
		if code, _, stderr := exec(tc.args...); code != exUsage || !strings.Contains(stderr, tc.names) {
			t.Errorf("%v: code %d, stderr %q, want a usage error naming %q", tc.args, code, stderr, tc.names)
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
	set := fileSettings(nil, map[string]map[string]string{"ask": {"provider-model": "jev-test", "state": "prose", "context": "1"}})
	if code, _, stderr := execWith(set, "ask", "x"); code != 0 {
		t.Fatalf("code %d: %s", code, stderr)
	}
	sentBefore := false
	for _, r := range *seen {
		if r.Model != "jev-test" {
			t.Errorf("model %q, want the file's", r.Model)
		}
		raw, _ := json.Marshal(r.State)
		if strings.Contains(string(raw), `"calls"`) {
			t.Errorf("state ignores the file's state: %s", raw)
		}
		sentBefore = sentBefore || strings.Contains(string(raw), `"before"`)
	}
	if !sentBefore {
		t.Errorf("no request carried an earlier exchange: the file's context was ignored")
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
