package ask

import (
	"fmt"
	"strings"

	"github.com/eitanpo/agentry/internal/model"
	"github.com/eitanpo/agentry/internal/parse"
)

// Tier is how much of a turn a request sends — the --state flag.
type Tier string

const (
	// Prose is the prompt and the reply.
	Prose Tier = "prose"
	// Calls adds each call's name, identity and one-line argument summary, the
	// default: prose alone cannot show what ran.
	Calls Tier = "calls"
	// All adds the assistant's reasoning, each call's result body and delegated
	// instruction, and the streams delegated calls ran — file contents and
	// command output among them.
	All Tier = "all"
)

// Tiers are the --state values, in the order help lists them.
var Tiers = []string{string(Prose), string(Calls), string(All)}

// TurnState is one turn as a request sends it. Reasoning and the call fields
// past Args are filled only at the All tier.
type TurnState struct {
	Turn      int         `json:"turn"`
	Prompt    string      `json:"prompt"`
	Reasoning []string    `json:"reasoning,omitempty"`
	Reply     string      `json:"reply,omitempty"`
	Calls     []CallState `json:"calls,omitempty"`
}

// CallState is one tool call as a request sends it.
type CallState struct {
	Tool        string  `json:"tool"`
	Identity    string  `json:"identity,omitempty"`
	Args        string  `json:"args,omitempty"`
	Instruction string  `json:"instruction,omitempty"`
	Result      string  `json:"result,omitempty"`
	Stream      *Stream `json:"stream,omitempty"`
}

// Stream is what a delegated call ran, at the All tier.
type Stream struct {
	Reasoning []string    `json:"reasoning,omitempty"`
	Reply     string      `json:"reply,omitempty"`
	Calls     []CallState `json:"calls,omitempty"`
}

// stateOf builds one turn's state at the given tier.
func stateOf(t model.Turn, tier Tier) TurnState {
	reasoning, reply, calls := streamOf(t.Events, tier)
	return TurnState{Turn: t.Number, Prompt: t.Prompt, Reasoning: reasoning, Reply: reply, Calls: calls}
}

// streamOf splits an event stream into what the tier sends. The reply's blocks
// are joined in order; their interleaving with calls is not kept, since a
// question about what was said and done turns on the content rather than on
// which block came between which call.
func streamOf(events []model.Event, tier Tier) (reasoning []string, reply string, calls []CallState) {
	var text []string
	for _, e := range events {
		switch e.Kind {
		case model.EventText:
			text = append(text, e.Text)
		case model.EventThinking:
			if tier == All {
				reasoning = append(reasoning, e.Text)
			}
		case model.EventTool:
			if tier == Prose || e.Tool == nil {
				continue
			}
			c := CallState{Tool: e.Tool.Name, Identity: e.Tool.Identity, Args: e.Tool.Args}
			if tier == All {
				c.Instruction = e.Tool.Prompt
				c.Result = e.Tool.Result
				if len(e.Tool.Subagent) > 0 {
					r, t, cs := streamOf(e.Tool.Subagent, tier)
					c.Stream = &Stream{Reasoning: r, Reply: t, Calls: cs}
				}
			}
			calls = append(calls, c)
		}
	}
	return reasoning, strings.Join(text, "\n\n"), calls
}

// exchange is a turn before the one asked about: its prompt and its reply, the
// part a later prompt answers.
type exchange struct {
	Turn   int    `json:"turn"`
	Prompt string `json:"prompt"`
	Reply  string `json:"reply,omitempty"`
}

// Unit is one request's worth of a session: the turns it covers, by number,
// the state it sends, and whether the history it is read against reaches back
// across a compaction boundary — where that history is a placeholder.
type Unit struct {
	Session           string
	First, Last       int
	State             any
	CrossesCompaction bool
}

// TurnUnits is one unit per turn, each sent with up to `context` exchanges
// before it. A compaction boundary is never asked, being a summary standing in
// for turns rather than a turn anybody took; the exchanges before a turn stop at
// one, and the turn is marked as crossing it.
func TurnUnits(s *model.Session, tier Tier, context int) []Unit {
	var out []Unit
	for i, t := range s.Turns {
		if parse.IsCompactionBoundary(t.Prompt) {
			continue
		}
		var before []exchange
		crosses := false
		for j := i - 1; j >= 0 && len(before) < context; j-- {
			prev := s.Turns[j]
			if parse.IsCompactionBoundary(prev.Prompt) {
				crosses = true
				break
			}
			_, reply, _ := streamOf(prev.Events, Prose)
			before = append([]exchange{{Turn: prev.Number, Prompt: prev.Prompt, Reply: reply}}, before...)
		}
		state := map[string]any{"turn": stateOf(t, tier)}
		if len(before) > 0 {
			state["before"] = before
		}
		out = append(out, Unit{Session: s.Meta.ID, First: t.Number, Last: t.Number, State: state, CrossesCompaction: crosses})
	}
	return out
}

// WindowUnits covers a session in windows of `size` consecutive turns, each
// starting size/2 turns after the last, so any run of up to size/2+1
// consecutive turns sits whole inside one window. The last window ends at the
// session's last turn; a session no longer than one window is one window.
//
// A compaction boundary inside a window is left out of what it sends, and the
// window is marked as crossing it.
func WindowUnits(s *model.Session, tier Tier, size int) []Unit {
	n := len(s.Turns)
	if n == 0 {
		return nil
	}
	if size < 1 || size > n {
		size = n
	}
	stride := max(size/2, 1)
	var out []Unit
	for start := 0; ; start += stride {
		end := min(start+size, n)
		if u, ok := windowUnit(s, s.Turns[start:end], tier); ok {
			out = append(out, u)
		}
		if end >= n {
			return out
		}
	}
}

// WholeUnit is the whole session as one request, for --whole.
func WholeUnit(s *model.Session, tier Tier) []Unit {
	return WindowUnits(s, tier, len(s.Turns))
}

func windowUnit(s *model.Session, turns []model.Turn, tier Tier) (Unit, bool) {
	var states []TurnState
	crosses := false
	for _, t := range turns {
		if parse.IsCompactionBoundary(t.Prompt) {
			crosses = true
			continue
		}
		states = append(states, stateOf(t, tier))
	}
	if len(states) == 0 {
		return Unit{}, false
	}
	return Unit{
		Session: s.Meta.ID, First: states[0].Turn, Last: states[len(states)-1].Turn,
		State: map[string]any{"turns": states}, CrossesCompaction: crosses,
	}, true
}

// Span names the turns a unit covers the way `view --turn` takes them.
func (u Unit) Span() string {
	if u.First == u.Last {
		return fmt.Sprintf("turn %d", u.First)
	}
	return fmt.Sprintf("turns %d–%d", u.First, u.Last)
}

// TurnArg is the span as `agentry view --turn` takes it.
func (u Unit) TurnArg() string {
	if u.First == u.Last {
		return fmt.Sprint(u.First)
	}
	return fmt.Sprintf("%d-%d", u.First, u.Last)
}
