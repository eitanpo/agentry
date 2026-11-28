// Package ask puts a plain-words question to a session's turns through
// TypeSafe's Jev model and says where the answer is yes. PRODUCT.md's "Asking
// questions of turns" section owns the behaviour; this package owns the wire
// format, the state each turn sends, the cache and the run record.
package ask

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/rand/v2"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"time"
)

// Endpoint is TypeSafe's System One route. The request and response shapes
// below follow its OpenAPI document at https://docs.typesafe.ai/api.md.
const Endpoint = "https://api.typesafe.ai/v1/systemone"

// KeyVariable is the one place the credential comes from. A flag would put it
// in the process table and the shell's history.
const KeyVariable = "TYPESAFE_API_KEY"

// DefaultModel is pinned rather than the provider's moving jev-latest alias, so
// an answer a caller has tuned a --min against does not shift when the alias
// moves.
const DefaultModel = "jev-1.14.0"

// PricePerToken is TypeSafe's input price, $0.042 per million tokens; output
// tokens are free (docs.typesafe.ai/models.md). It feeds --dry-run's estimate
// only, which carries the `~` every computed figure does.
const PricePerToken = 0.042 / 1_000_000

// CharsPerToken and OverheadTokens size a request before it is sent. Both were
// measured against the live API: 5.38 characters of English prose per billed
// token, and 292 tokens billed for a request of almost nothing.
const (
	CharsPerToken  = 5.38
	OverheadTokens = 292
)

// CeilingTokens is the largest request the provider was seen to accept on its
// smaller budget, which reads the state together with the longest question.
// The provider is what refuses; this only lets --dry-run say which requests
// would likely be refused.
const CeilingTokens = 30_288

// Record is one answer as the machine forms write it: which session and turns
// it covers, the question, and the answer — or why there is none. A choice or
// scale answer carries every option's probability, so a consumer can cut on an
// option rather than on the top pick.
type Record struct {
	Session           string  `json:"session"`
	Turns             [2]int  `json:"turns"`
	Question          string  `json:"question"`
	Answer            *Answer `json:"answer,omitempty"`
	Refused           string  `json:"refused,omitempty"`
	CrossesCompaction bool    `json:"crossesCompaction,omitempty"`
}

// Kind is the type of answer a question asks for.
type Kind string

const (
	YesNo  Kind = "yes-no"
	Choice Kind = "choice"
	Scale  Kind = "scale"
)

// Question is what the caller asked: their own words and, for a choice or a
// scale, the options in the order they gave them. The order matters for a
// scale, whose levels are ranked by position.
type Question struct {
	Kind    Kind
	Text    string
	Options []string
}

// questionName keys the one question every request carries. The provider
// answers under the name it was asked under, so the value only has to agree
// between the request and the read of the response.
const questionName = "q"

// Instructions wraps the caller's text in the fixed frame, so a caller never
// names a part of a turn or a type the provider uses. A yes-or-no question is
// framed as a claim to test, which reads correctly whether the caller wrote a
// question or a statement; a choice or a scale is framed as a question about
// what was shown, since "is this true" has no options to pick from.
func (q Question) Instructions() string {
	if q.Kind == YesNo {
		return "Is this true of the turns shown: " + q.Text
	}
	return "About the turns shown: " + q.Text
}

// wire is the question as the provider's schema spells it: noul for yes or
// no, choice with its options as named criteria, score with its levels as an
// ordered list.
func (q Question) wire() map[string]any {
	out := map[string]any{"instructions": q.Instructions()}
	switch q.Kind {
	case Choice:
		out["type"] = "choice"
		criteria := map[string]any{}
		for _, o := range q.Options {
			// A choice with no description is read by its name alone, which is all
			// a caller gave.
			criteria[o] = nil
		}
		out["criteria"] = criteria
	case Scale:
		out["type"] = "score"
		out["criteria"] = q.Options
	default:
		out["type"] = "noul"
	}
	return out
}

// Request is one call: the state the question is asked of, the question, and
// the model that answers.
type Request struct {
	Model    string
	State    any
	Question Question
}

// Body is the request exactly as it goes on the wire. The cache keys on these
// bytes, so two requests that would be answered alike share one entry and any
// change to what is sent gets a fresh answer.
func (r Request) Body() ([]byte, error) {
	return json.Marshal(struct {
		Model     string                    `json:"model"`
		State     any                       `json:"state"`
		Questions map[string]map[string]any `json:"questions"`
	}{r.Model, r.State, map[string]map[string]any{questionName: r.Question.wire()}})
}

// EstimateTokens is what a body is expected to bill, from the measured ratio.
// It decides nothing the provider decides: a request over the ceiling is
// refused by the provider, and this only sizes --dry-run's figure.
func EstimateTokens(body []byte) int {
	return int(float64(len(body))/CharsPerToken) + OverheadTokens
}

// Answer is one returned answer, in agentry's terms rather than the
// provider's. Yes is the probability of yes, set on a yes-or-no answer. Choice
// is the chosen option or scale level and Probability its probability; Options
// carries every option's probability, so a consumer can cut on an option
// rather than on the top pick.
type Answer struct {
	Kind        Kind               `json:"kind"`
	Yes         *float64           `json:"yes,omitempty"`
	Choice      string             `json:"choice,omitempty"`
	Probability float64            `json:"probability"`
	Options     map[string]float64 `json:"options,omitempty"`
}

// Rank is the number answers are sorted and cut by: the probability of yes,
// or of the chosen option. It ranks; it is not a frequency.
func (a Answer) Rank() float64 {
	if a.Yes != nil {
		return *a.Yes
	}
	return a.Probability
}

// Response is what one call returned: the answer and the tokens it billed.
type Response struct {
	Answer      Answer `json:"answer"`
	InputTokens int    `json:"inputTokens"`
}

// wireResponse is the provider's response body, kept to the fields read.
type wireResponse struct {
	Answers map[string]struct {
		Type          string             `json:"type"`
		Noul          *float64           `json:"noul"`
		Choice        string             `json:"choice"`
		Probabilities map[string]float64 `json:"probabilities"`
	} `json:"answers"`
	Usage struct {
		InputTokens int `json:"input_tokens"`
	} `json:"usage"`
}

// decode reads a response body into an Answer for the question that was
// asked. A response missing the answer, or answering with another type, is an
// error rather than a zero: a zero probability would print as a confident no.
func decode(q Question, body []byte) (Response, error) {
	var w wireResponse
	if err := json.Unmarshal(body, &w); err != nil {
		return Response{}, fmt.Errorf("unreadable response from TypeSafe: %w", err)
	}
	got, ok := w.Answers[questionName]
	if !ok {
		return Response{}, errors.New("TypeSafe's response carried no answer to the question")
	}
	out := Response{InputTokens: w.Usage.InputTokens, Answer: Answer{Kind: q.Kind}}
	switch q.Kind {
	case YesNo:
		if got.Type != "noul" || got.Noul == nil {
			return Response{}, fmt.Errorf("TypeSafe answered a yes-or-no question with type %q", got.Type)
		}
		yes := *got.Noul
		out.Answer.Yes = &yes
		out.Answer.Probability = yes
	case Choice:
		if got.Type != "choice" || got.Choice == "" {
			return Response{}, fmt.Errorf("TypeSafe answered a choice with type %q", got.Type)
		}
		p, ok := got.Probabilities[got.Choice]
		if !ok {
			return Response{}, fmt.Errorf("TypeSafe chose %q but gave it no probability", got.Choice)
		}
		out.Answer.Choice = got.Choice
		out.Answer.Probability = p
		out.Answer.Options = got.Probabilities
	case Scale:
		if got.Type != "score" || len(got.Probabilities) == 0 {
			return Response{}, fmt.Errorf("TypeSafe answered a scale with type %q", got.Type)
		}
		// The provider keys a level by its position, "0" upward, and reports an
		// expected score between levels. The level printed is the likeliest one,
		// named by the caller's own word for it.
		options := map[string]float64{}
		best, bestP := -1, -1.0
		for key, p := range got.Probabilities {
			i, err := strconv.Atoi(key)
			if err != nil || i < 0 || i >= len(q.Options) {
				return Response{}, fmt.Errorf("TypeSafe answered a scale with an unknown level %q", key)
			}
			options[q.Options[i]] = p
			if p > bestP || (p == bestP && i < best) {
				best, bestP = i, p
			}
		}
		out.Answer.Choice = q.Options[best]
		out.Answer.Probability = bestP
		out.Answer.Options = options
	}
	return out, nil
}

// Errors a call can end in. Each maps to its own exit: a refusal is a row and
// the run goes on, the others stop it.
var (
	// ErrOverSize is the provider refusing a request over its size ceiling. It
	// arrives as HTTP 400 with error_type max_tokens_exceeded, which the
	// provider's own error table does not list.
	ErrOverSize = errors.New("over size")
	// ErrUnauthorized is a missing or rejected key.
	ErrUnauthorized = errors.New("TypeSafe rejected the key in " + KeyVariable)
	// ErrBusy is a provider still busy, or still failing with a server error,
	// after every attempt.
	ErrBusy = errors.New("TypeSafe is busy")
	// ErrUnavailable is a provider that could not be reached.
	ErrUnavailable = errors.New("TypeSafe could not be reached")
)

// Provider answers one request. The HTTP client is the real one; Replay
// answers from code, for tests.
type Provider interface {
	Ask(ctx context.Context, r Request) (Response, Attempts, error)
}

// Attempts is how many times a request was retried after a busy response,
// which the run record counts.
type Attempts int

// MaxAttempts bounds the retries of a busy response. The provider publishes no
// rate limits, so the client backs off when told to rather than budgeting.
const MaxAttempts = 5

// Client calls the live endpoint.
type Client struct {
	Key      string
	Endpoint string
	HTTP     *http.Client
	// Sleep waits between attempts and returns early with the context's error
	// once it is cancelled, so an interrupt is not held up by a backoff; tests
	// replace it so a retry costs nothing.
	Sleep func(context.Context, time.Duration) error
}

// NewClient is a client for the live endpoint with the given key.
func NewClient(key string) *Client {
	return &Client{Key: key, Endpoint: Endpoint, HTTP: &http.Client{Timeout: 2 * time.Minute}, Sleep: sleepContext}
}

func sleepContext(ctx context.Context, d time.Duration) error {
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-timer.C:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// Ask sends one request, retrying a busy response or a server error with
// jittered exponential backoff. The jitter matters because --jobs requests run at once: fixed delays
// would send every retry back together and meet the same limit again.
//
// The request is a question about content and changes nothing on the
// provider's side, so retrying it cannot duplicate an effect.
func (c *Client) Ask(ctx context.Context, r Request) (Response, Attempts, error) {
	body, err := r.Body()
	if err != nil {
		return Response{}, 0, err
	}
	var retries Attempts
	for attempt := 1; ; attempt++ {
		status, reply, err := c.post(ctx, body)
		if err != nil {
			// The cause can name the host, never the key, which travels only in a
			// header the transport error does not quote.
			return Response{}, retries, fmt.Errorf("%w: %v", ErrUnavailable, err)
		}
		switch {
		case status == http.StatusOK:
			resp, err := decode(r.Question, reply)
			return resp, retries, err
		case status == http.StatusUnauthorized:
			return Response{}, retries, ErrUnauthorized
		case status == http.StatusBadRequest && strings.Contains(string(reply), "max_tokens_exceeded"):
			return Response{}, retries, ErrOverSize
		case status == http.StatusTooManyRequests || status >= 500:
			if attempt >= MaxAttempts {
				return Response{}, retries, fmt.Errorf("%w after %d attempts (HTTP %d)", ErrBusy, attempt, status)
			}
			retries++
			if err := c.Sleep(ctx, backoff(attempt)); err != nil {
				return Response{}, retries, err
			}
		default:
			return Response{}, retries, fmt.Errorf("TypeSafe answered HTTP %d: %s", status, firstLine(reply))
		}
	}
}

func (c *Client) post(ctx context.Context, body []byte) (int, []byte, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.Endpoint, bytes.NewReader(body))
	if err != nil {
		return 0, nil, err
	}
	req.Header.Set("Authorization", "Bearer "+c.Key)
	req.Header.Set("Content-Type", "application/json")
	resp, err := c.HTTP.Do(req)
	if err != nil {
		return 0, nil, err
	}
	defer resp.Body.Close()
	reply, err := io.ReadAll(resp.Body)
	if err != nil {
		return 0, nil, err
	}
	return resp.StatusCode, reply, nil
}

// backoff is the wait before attempt+1: up to half a second doubled per
// attempt, drawn uniformly from zero to that cap ("full jitter").
func backoff(attempt int) time.Duration {
	ceiling := 500 * time.Millisecond << (attempt - 1)
	return time.Duration(rand.Int64N(int64(ceiling)) + 1)
}

// firstLine keeps an unexpected error body to one short line, since the
// provider's 422 body can quote the request back.
func firstLine(b []byte) string {
	s := strings.TrimSpace(string(b))
	if i := strings.IndexByte(s, '\n'); i >= 0 {
		s = s[:i]
	}
	if len(s) > 200 {
		s = s[:200] + "…"
	}
	return s
}

// Replay answers requests from code, so tests can drive a whole run without a
// network. Answer sees each request and returns what the provider would.
type Replay struct {
	Answer func(r Request) (Response, error)
}

// Ask implements Provider.
func (p Replay) Ask(_ context.Context, r Request) (Response, Attempts, error) {
	resp, err := p.Answer(r)
	return resp, 0, err
}

// SortedOptions lists an answer's options most likely first, ties by name, for
// a render that prints them in a stable order.
func SortedOptions(a Answer) []string {
	names := make([]string, 0, len(a.Options))
	for n := range a.Options {
		names = append(names, n)
	}
	sort.Slice(names, func(i, j int) bool {
		if a.Options[names[i]] != a.Options[names[j]] {
			return a.Options[names[i]] > a.Options[names[j]]
		}
		return names[i] < names[j]
	})
	return names
}
