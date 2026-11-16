package ask

import (
	"context"
	"encoding/json"
	"os"
	"testing"
)

// TestLive sends one real request, so it costs money and needs a key: it runs
// only with AGENTRY_LIVE=1 and TYPESAFE_API_KEY set, as
//
//	AGENTRY_LIVE=1 make test ARGS='-run TestLive ./internal/ask/'
//
// It checks the transport and the key end to end, and that every key the
// offline fixtures rely on still arrives with the same JSON type. Extra keys in
// the live response are additive and pass.
func TestLive(t *testing.T) {
	if os.Getenv("AGENTRY_LIVE") != "1" {
		t.Skip("set AGENTRY_LIVE=1 to call TypeSafe")
	}
	key := os.Getenv(KeyVariable)
	if key == "" {
		t.Skip(KeyVariable + " is not set")
	}
	c := NewClient(key)
	r := Request{
		Model:    DefaultModel,
		State:    map[string]any{"turn": TurnState{Turn: 1, Prompt: "no, use the other file", Reply: "Sorry, switching to the other file."}},
		Question: Question{Kind: YesNo, Text: "the user corrected the assistant"},
	}
	body, err := r.Body()
	if err != nil {
		t.Fatal(err)
	}
	status, raw, err := c.post(context.Background(), body)
	if err != nil || status != 200 {
		t.Fatalf("HTTP %d, %v: %s", status, err, firstLine(raw))
	}
	var got map[string]any
	if err := json.Unmarshal(raw, &got); err != nil {
		t.Fatal(err)
	}
	answer, _ := got["answers"].(map[string]any)[questionName].(map[string]any)
	usage, _ := got["usage"].(map[string]any)
	for path, ok := range map[string]bool{
		"answers.q.type":     isString(answer["type"]),
		"answers.q.noul":     isNumber(answer["noul"]),
		"usage.input_tokens": isNumber(usage["input_tokens"]),
	} {
		if !ok {
			t.Errorf("%s is missing or changed type in: %s", path, raw)
		}
	}
	resp, err := decode(r.Question, raw)
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("yes %.2f, %d input tokens", *resp.Answer.Yes, resp.InputTokens)
}

func isString(v any) bool { _, ok := v.(string); return ok }
func isNumber(v any) bool { _, ok := v.(float64); return ok }
