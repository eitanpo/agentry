package ask

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// fakeServer answers every request with the status and body the handler picks,
// recording each request body it received.
func fakeServer(t *testing.T, handle func(n int, body map[string]any) (int, string)) (*Client, *[]map[string]any, *[]string) {
	t.Helper()
	var bodies []map[string]any
	var auths []string
	var n atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		var body map[string]any
		_ = json.Unmarshal(raw, &body)
		bodies = append(bodies, body)
		auths = append(auths, r.Header.Get("Authorization"))
		status, reply := handle(int(n.Add(1)), body)
		w.WriteHeader(status)
		_, _ = io.WriteString(w, reply)
	}))
	t.Cleanup(srv.Close)
	c := &Client{Key: "test-key-not-real", Endpoint: srv.URL, HTTP: srv.Client(), Sleep: func(context.Context, time.Duration) error { return nil }}
	return c, &bodies, &auths
}

const noulReply = `{"model":"jev-1.14.0","answers":{"q":{"type":"noul","noul":0.91}},"usage":{"input_tokens":1200,"output_tokens":3}}`

// A yes-or-no question goes out as a noul question carrying the framed text, the
// pinned model and the state, with the key as a bearer token.
func TestYesNoWireFormat(t *testing.T) {
	c, bodies, auths := fakeServer(t, func(int, map[string]any) (int, string) { return 200, noulReply })
	resp, _, err := c.Ask(context.Background(), Request{
		Model: "jev-1.14.0", State: map[string]any{"turn": 3},
		Question: Question{Kind: YesNo, Text: "the user corrected the assistant"},
	})
	if err != nil {
		t.Fatal(err)
	}
	if resp.Answer.Yes == nil || *resp.Answer.Yes != 0.91 || resp.InputTokens != 1200 {
		t.Fatalf("answer = %+v", resp)
	}
	body := (*bodies)[0]
	if body["model"] != "jev-1.14.0" {
		t.Errorf("model = %v", body["model"])
	}
	if body["state"].(map[string]any)["turn"] != 3.0 {
		t.Errorf("state = %v", body["state"])
	}
	q := body["questions"].(map[string]any)["q"].(map[string]any)
	if q["type"] != "noul" || q["instructions"] != "Is this true of the turns shown: the user corrected the assistant" {
		t.Errorf("question = %v", q)
	}
	if (*auths)[0] != "Bearer test-key-not-real" {
		t.Errorf("authorization header = %q", (*auths)[0])
	}
}

// A choice sends its options as named criteria and reads back every option's
// probability; a scale sends its levels in order and names the likeliest level by
// the caller's word for it.
func TestChoiceAndScale(t *testing.T) {
	c, bodies, _ := fakeServer(t, func(n int, _ map[string]any) (int, string) {
		if n == 1 {
			return 200, `{"answers":{"q":{"type":"choice","choice":"edit","confidence":0.7,"probabilities":{"edit":0.7,"investigate":0.2,"answer":0.1}}},"usage":{"input_tokens":10}}`
		}
		return 200, `{"answers":{"q":{"type":"score","score":1.7,"probabilities":{"0":0.1,"1":0.15,"2":0.75}}},"usage":{"input_tokens":10}}`
	})
	choice, _, err := c.Ask(context.Background(), Request{Question: Question{Kind: Choice, Text: "what was it doing", Options: []string{"edit", "investigate", "answer"}}})
	if err != nil {
		t.Fatal(err)
	}
	if choice.Answer.Choice != "edit" || choice.Answer.Probability != 0.7 || len(choice.Answer.Options) != 3 {
		t.Errorf("choice = %+v", choice.Answer)
	}
	q := (*bodies)[0]["questions"].(map[string]any)["q"].(map[string]any)
	if q["type"] != "choice" || len(q["criteria"].(map[string]any)) != 3 {
		t.Errorf("choice question = %v", q)
	}

	scale, _, err := c.Ask(context.Background(), Request{Question: Question{Kind: Scale, Text: "how urgent", Options: []string{"low", "mid", "high"}}})
	if err != nil {
		t.Fatal(err)
	}
	if scale.Answer.Choice != "high" || scale.Answer.Probability != 0.75 || scale.Answer.Options["low"] != 0.1 {
		t.Errorf("scale = %+v", scale.Answer)
	}
	sq := (*bodies)[1]["questions"].(map[string]any)["q"].(map[string]any)
	levels := sq["criteria"].([]any)
	if sq["type"] != "score" || len(levels) != 3 || levels[0] != "low" {
		t.Errorf("scale question = %v", sq)
	}
}

// Each failure the provider can answer with becomes its own error, so the caller
// can give each its own row or exit.
func TestFailures(t *testing.T) {
	cases := []struct {
		name   string
		status int
		body   string
		want   error
	}{
		{"over size", 400, `{"detail":{"error_type":"max_tokens_exceeded"}}`, ErrOverSize},
		{"rejected key", 401, `{"detail":"bad key"}`, ErrUnauthorized},
		{"overloaded throughout", 529, `{}`, ErrBusy},
		{"server error throughout", 502, `bad gateway`, ErrBusy},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			c, bodies, _ := fakeServer(t, func(int, map[string]any) (int, string) { return tc.status, tc.body })
			_, _, err := c.Ask(context.Background(), Request{Question: Question{Kind: YesNo, Text: "x"}})
			if !errors.Is(err, tc.want) {
				t.Fatalf("err = %v, want %v", err, tc.want)
			}
			if tc.want == ErrBusy && len(*bodies) != MaxAttempts {
				t.Errorf("sent %d attempts, want %d", len(*bodies), MaxAttempts)
			}
			if strings.Contains(err.Error(), "test-key-not-real") {
				t.Errorf("error carries the key: %v", err)
			}
		})
	}
}

// A busy response is retried, and an answer after it is returned with the retry
// counted.
func TestBusyThenAnswered(t *testing.T) {
	c, bodies, _ := fakeServer(t, func(n int, _ map[string]any) (int, string) {
		if n < 3 {
			return 429, `{}`
		}
		return 200, noulReply
	})
	resp, retries, err := c.Ask(context.Background(), Request{Question: Question{Kind: YesNo, Text: "x"}})
	if err != nil {
		t.Fatal(err)
	}
	if retries != 2 || len(*bodies) != 3 || resp.Answer.Yes == nil {
		t.Errorf("retries = %d, sent = %d, answer = %+v", retries, len(*bodies), resp.Answer)
	}
}

// A server error is retried like a busy response, so one bad gateway does not
// end a run.
func TestServerErrorThenAnswered(t *testing.T) {
	c, bodies, _ := fakeServer(t, func(n int, _ map[string]any) (int, string) {
		if n == 1 {
			return 503, `unavailable`
		}
		return 200, noulReply
	})
	_, retries, err := c.Ask(context.Background(), Request{Question: Question{Kind: YesNo, Text: "x"}})
	if err != nil || retries != 1 || len(*bodies) != 2 {
		t.Errorf("err = %v, retries = %d, sent = %d", err, retries, len(*bodies))
	}
}

// A run cancelled during a backoff stops waiting at once, ending in the
// cancellation rather than in another attempt.
func TestBackoffStopsOnCancel(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	c, bodies, _ := fakeServer(t, func(int, map[string]any) (int, string) { return 429, `{}` })
	// Cancelled as the backoff starts, which is where an interrupt lands while a
	// busy provider is being waited out.
	c.Sleep = func(ctx context.Context, d time.Duration) error {
		cancel()
		return sleepContext(ctx, d)
	}
	_, _, err := c.Ask(ctx, Request{Question: Question{Kind: YesNo, Text: "x"}})
	if !errors.Is(err, context.Canceled) || len(*bodies) != 1 {
		t.Errorf("err = %v after %d attempts, want the cancellation after 1", err, len(*bodies))
	}
}

// A chosen option the response gives no probability for is an error, not a
// 0.00 that would print as a confident answer.
func TestChoiceWithoutProbabilityIsAnError(t *testing.T) {
	c, _, _ := fakeServer(t, func(int, map[string]any) (int, string) {
		return 200, `{"answers":{"q":{"type":"choice","choice":"edit","probabilities":{"answer":0.6}}},"usage":{"input_tokens":1}}`
	})
	_, _, err := c.Ask(context.Background(), Request{Question: Question{Kind: Choice, Text: "x", Options: []string{"edit", "answer"}}})
	if err == nil || !strings.Contains(err.Error(), "no probability") {
		t.Fatalf("err = %v", err)
	}
}

// An unreachable endpoint is told apart from a busy one.
func TestUnreachable(t *testing.T) {
	c := &Client{Key: "k", Endpoint: "http://127.0.0.1:1", HTTP: &http.Client{Timeout: time.Second}, Sleep: func(context.Context, time.Duration) error { return nil }}
	_, _, err := c.Ask(context.Background(), Request{Question: Question{Kind: YesNo, Text: "x"}})
	if !errors.Is(err, ErrUnavailable) {
		t.Fatalf("err = %v", err)
	}
}

// A response answering with the wrong type is an error, not a zero probability
// that would print as a confident no.
func TestWrongTypeIsAnError(t *testing.T) {
	c, _, _ := fakeServer(t, func(int, map[string]any) (int, string) {
		return 200, `{"answers":{"q":{"type":"choice","choice":"a","probabilities":{"a":1}}},"usage":{"input_tokens":1}}`
	})
	if _, _, err := c.Ask(context.Background(), Request{Question: Question{Kind: YesNo, Text: "x"}}); err == nil {
		t.Fatal("a choice answer to a yes-or-no question was accepted")
	}
}

// Backoff stays inside its doubling ceiling and is never zero.
func TestBackoffBounds(t *testing.T) {
	for attempt := 1; attempt < MaxAttempts; attempt++ {
		ceiling := 500 * time.Millisecond << (attempt - 1)
		for range 50 {
			if d := backoff(attempt); d <= 0 || d > ceiling {
				t.Fatalf("backoff(%d) = %v, outside (0, %v]", attempt, d, ceiling)
			}
		}
	}
}
