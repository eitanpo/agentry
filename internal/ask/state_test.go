package ask

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"github.com/eitanpo/agentry/internal/model"
)

const boundary = "[context compacted — see session log for full summary]"

// session builds a session of n turns, each with reasoning, a reply and one
// call that ran a subagent. Prompts listed in compacted become boundaries.
func session(n int, compacted ...int) *model.Session {
	s := &model.Session{Meta: model.Meta{ID: "sess-1"}}
	for i := 1; i <= n; i++ {
		prompt := fmt.Sprintf("prompt %d", i)
		for _, c := range compacted {
			if c == i {
				prompt = boundary
			}
		}
		s.Turns = append(s.Turns, model.Turn{Number: i, Prompt: prompt, Events: []model.Event{
			{Kind: model.EventThinking, Text: fmt.Sprintf("secret reasoning %d", i)},
			{Kind: model.EventText, Text: fmt.Sprintf("reply %d", i)},
			{Kind: model.EventTool, Tool: &model.Tool{
				Name: "Agent", Identity: "Explore", Args: "look around", Prompt: "delegated brief",
				Result: "file contents", Subagent: []model.Event{{Kind: model.EventText, Text: "sub reply"}},
			}},
		}})
	}
	return s
}

func encode(t *testing.T, v any) string {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

// The default tier sends what was said and done and never the reasoning, the
// result bodies or the delegated stream; prose drops the calls; all adds the
// rest.
func TestTiers(t *testing.T) {
	s := session(1)
	calls := encode(t, TurnUnits(s, Calls, 0)[0].State)
	for _, want := range []string{"prompt 1", "reply 1", "Agent", "Explore", "look around"} {
		if !strings.Contains(calls, want) {
			t.Errorf("calls state lacks %q: %s", want, calls)
		}
	}
	for _, never := range []string{"secret reasoning", "file contents", "delegated brief", "sub reply"} {
		if strings.Contains(calls, never) {
			t.Errorf("calls state sends %q: %s", never, calls)
		}
	}
	if prose := encode(t, TurnUnits(s, Prose, 0)[0].State); strings.Contains(prose, "Agent") || !strings.Contains(prose, "reply 1") {
		t.Errorf("prose state = %s", prose)
	}
	all := encode(t, TurnUnits(s, All, 0)[0].State)
	for _, want := range []string{"secret reasoning", "file contents", "delegated brief", "sub reply"} {
		if !strings.Contains(all, want) {
			t.Errorf("all state lacks %q: %s", want, all)
		}
	}
}

// --context sends the exchanges before a turn, oldest first, as prompt and reply
// only.
func TestContext(t *testing.T) {
	units := TurnUnits(session(4), Calls, 2)
	if len(units) != 4 {
		t.Fatalf("%d units", len(units))
	}
	before := units[3].State.(map[string]any)["before"].([]exchange)
	if len(before) != 2 || before[0].Turn != 2 || before[1].Turn != 3 || before[1].Reply != "reply 3" {
		t.Errorf("before = %+v", before)
	}
	if _, has := units[0].State.(map[string]any)["before"]; has {
		t.Error("the first turn carries exchanges before it")
	}
}

// A boundary is never asked, and the turn whose context reaches it is marked.
func TestTurnUnitsAtCompaction(t *testing.T) {
	units := TurnUnits(session(4, 2), Calls, 1)
	var numbers []int
	for _, u := range units {
		numbers = append(numbers, u.First)
		if u.First == 3 && !u.CrossesCompaction {
			t.Error("turn 3, whose exchange before is the boundary, is not marked")
		}
		if u.First == 4 && u.CrossesCompaction {
			t.Error("turn 4 is marked though its exchange before is turn 3")
		}
	}
	if fmt.Sprint(numbers) != "[1 3 4]" {
		t.Errorf("asked turns %v, want [1 3 4]", numbers)
	}
}

// Windows of eight move by four and end on the last turn, so any five
// consecutive turns sit whole in one window.
func TestWindows(t *testing.T) {
	var spans []string
	for _, u := range WindowUnits(session(20), Calls, 8) {
		spans = append(spans, u.TurnArg())
	}
	if got := strings.Join(spans, " "); got != "1-8 5-12 9-16 13-20" {
		t.Errorf("spans = %s", got)
	}
	for start := 1; start+4 <= 20; start++ {
		held := false
		for _, u := range WindowUnits(session(20), Calls, 8) {
			if u.First <= start && start+4 <= u.Last {
				held = true
			}
		}
		if !held {
			t.Errorf("turns %d-%d sit whole in no window", start, start+4)
		}
	}
	if n := len(WindowUnits(session(5), Calls, 8)); n != 1 {
		t.Errorf("a five-turn session took %d windows", n)
	}
	if u := WholeUnit(session(30), Calls); len(u) != 1 || u[0].TurnArg() != "1-30" {
		t.Errorf("whole = %+v", u)
	}
}

// A boundary inside a window is left out of what it sends and marks the window.
func TestWindowAtCompaction(t *testing.T) {
	u := WindowUnits(session(6, 3), Calls, 8)[0]
	if !u.CrossesCompaction {
		t.Error("window holding a boundary is not marked")
	}
	if strings.Contains(encode(t, u.State), "context compacted") {
		t.Error("window sends the boundary")
	}
}
