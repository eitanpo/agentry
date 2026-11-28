package ask

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
)

// Source is one session a run asks. Load reads it and builds its units; it is
// called only once a session slot is free, so a run never holds more than
// RunOptions.Jobs sessions' turns at once.
type Source struct {
	Load func() ([]Unit, error)
}

// Result is one asked unit and what became of it. Its Unit carries no State:
// the turns a request sent are let go once it is answered, so a run's results
// stay small whatever --state sent.
type Result struct {
	Source  int
	Unit    Unit
	Resp    *Response
	Refused bool
	Cached  bool
}

// SessionDone is one session at the end of the run. Reached is false for a
// session the run stopped before reading, which therefore has no units: it was
// never asked, not found to hold no turns. Units carry their State only for the
// length of the OnSession call, for the dry run to size them.
type SessionDone struct {
	Source  int
	Reached bool
	Units   []Unit
	LoadErr error
	// Results are in unit order; a unit absent from them was never asked, an
	// earlier window having said yes or the run having stopped.
	Results []Result
}

// RunOptions is what a run asks and how. A nil Provider is a dry run: sessions
// are read and reported, and nothing is asked.
type RunOptions struct {
	Model    string
	Question Question
	Jobs     int
	// StopAtFirst asks a session's units in order and stops at the first one
	// IsYes accepts, one finding being enough to settle the question.
	StopAtFirst bool
	IsYes       func(Answer) bool
	Cache       *Cache
	NoCache     bool
	Provider    Provider
	// OnAnswer and OnSession are called one at a time, never concurrently, so a
	// writer behind them needs no lock of its own. OnSession is called once for
	// every source, reached or not.
	OnAnswer  func(Result)
	OnSession func(SessionDone)
}

// Counts are what a run did, for its run record.
type Counts struct {
	Asked, Cached, Refused, Retried, InputTokens int
}

// RequestFor is the one place a unit becomes a request and its cache key,
// shared by a run and by the dry run so the dry run's count of cached answers
// is the run's own.
func RequestFor(model string, q Question, u Unit) (Request, []byte, string, error) {
	req := Request{Model: model, State: u.State, Question: q}
	body, err := req.Body()
	if err != nil {
		return req, nil, "", err
	}
	return req, body, Key(body, model), nil
}

// Run asks every source's units through a pool of o.Jobs workers and returns
// what it did, with the first failure that stopped it — any but a refusal,
// since a rejected key, a provider still busy, or one that cannot be reached
// will not answer the next request either. A run whose ctx is cancelled stops
// sending, finishes what is in hand, and returns no error of its own: the
// caller knows why it cancelled.
func Run(ctx context.Context, sources []Source, o RunOptions) (Counts, error) {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	e := &engine{o: o, ctx: ctx, cancel: cancel, tasks: make(chan task)}

	var workers sync.WaitGroup
	if o.Provider != nil {
		for range o.Jobs {
			workers.Add(1)
			go func() {
				defer workers.Done()
				for t := range e.tasks {
					res, ok := e.askOne(t.source, t.unit)
					t.reply <- reply{index: t.index, res: res, ok: ok}
				}
			}()
		}
	}

	active := make(chan struct{}, o.Jobs)
	started := make([]bool, len(sources))
	var sessions sync.WaitGroup
	for i, src := range sources {
		select {
		case active <- struct{}{}:
		case <-ctx.Done():
		}
		if ctx.Err() != nil {
			break
		}
		started[i] = true
		sessions.Add(1)
		go func() {
			defer sessions.Done()
			defer func() { <-active }()
			e.session(i, src)
		}()
	}
	sessions.Wait()
	close(e.tasks)
	workers.Wait()
	for i, s := range started {
		if !s {
			e.sessionDone(SessionDone{Source: i})
		}
	}
	return e.counts(), e.fatal
}

type task struct {
	source, index int
	unit          Unit
	reply         chan<- reply
}

type reply struct {
	index int
	res   Result
	ok    bool
}

type engine struct {
	o      RunOptions
	ctx    context.Context
	cancel context.CancelFunc
	tasks  chan task

	callbacks sync.Mutex

	fatalOnce sync.Once
	fatal     error

	asked, cached, refused, retried, tokens atomic.Int64
}

func (e *engine) stop(err error) {
	e.fatalOnce.Do(func() { e.fatal = err })
	e.cancel()
}

func (e *engine) counts() Counts {
	return Counts{
		Asked: int(e.asked.Load()), Cached: int(e.cached.Load()), Refused: int(e.refused.Load()),
		Retried: int(e.retried.Load()), InputTokens: int(e.tokens.Load()),
	}
}

// session reads one source and asks its units, then reports it. A session
// reached after the run was cancelled is reported unread.
func (e *engine) session(i int, src Source) {
	if e.ctx.Err() != nil {
		e.sessionDone(SessionDone{Source: i})
		return
	}
	units, err := src.Load()
	done := SessionDone{Source: i, Reached: true, Units: units, LoadErr: err}
	if err == nil && e.o.Provider != nil {
		done.Results = e.askUnits(i, units)
	}
	e.sessionDone(done)
}

// askUnits sends a session's units to the pool: in order, stopping at the first
// yes, or all at once. The results come back in unit order whatever order they
// were answered in.
func (e *engine) askUnits(source int, units []Unit) []Result {
	var out []Result
	if e.o.StopAtFirst {
		replies := make(chan reply, 1)
		for k, u := range units {
			if !e.submit(task{source, k, u, replies}) {
				break
			}
			r := <-replies
			if !r.ok {
				break
			}
			out = append(out, r.res)
			if r.res.Resp != nil && e.o.IsYes(r.res.Resp.Answer) {
				break
			}
		}
		return out
	}
	// Buffered for every unit, so a worker never waits to hand back a reply.
	replies := make(chan reply, len(units))
	sent := 0
	for k, u := range units {
		if !e.submit(task{source, k, u, replies}) {
			break
		}
		sent++
	}
	byIndex := make([]*Result, len(units))
	for range sent {
		if r := <-replies; r.ok {
			byIndex[r.index] = &r.res
		}
	}
	for _, r := range byIndex {
		if r != nil {
			out = append(out, *r)
		}
	}
	return out
}

func (e *engine) submit(t task) bool {
	select {
	case e.tasks <- t:
		return true
	case <-e.ctx.Done():
		return false
	}
}

// askOne answers one unit from the cache or the provider, and reports it.
func (e *engine) askOne(source int, u Unit) (Result, bool) {
	if e.ctx.Err() != nil {
		return Result{}, false
	}
	req, _, key, err := RequestFor(e.o.Model, e.o.Question, u)
	if err != nil {
		e.stop(err)
		return Result{}, false
	}
	u.State = nil
	res := Result{Source: source, Unit: u}
	if e.o.Cache != nil && !e.o.NoCache {
		if resp, ok := e.o.Cache.Get(key); ok {
			e.cached.Add(1)
			res.Resp, res.Cached = &resp, true
			e.answer(res)
			return res, true
		}
	}
	resp, retries, err := e.o.Provider.Ask(e.ctx, req)
	e.retried.Add(int64(retries))
	switch {
	case errors.Is(err, ErrOverSize):
		e.refused.Add(1)
		res.Refused = true
		e.answer(res)
		return res, true
	case err != nil:
		if e.ctx.Err() == nil {
			e.stop(err)
		}
		return Result{}, false
	}
	e.asked.Add(1)
	e.tokens.Add(int64(resp.InputTokens))
	if e.o.Cache != nil {
		// A failed write costs a request next time, not this answer.
		_ = e.o.Cache.Put(key, resp)
	}
	res.Resp = &resp
	e.answer(res)
	return res, true
}

func (e *engine) answer(r Result) {
	if e.o.OnAnswer == nil {
		return
	}
	e.callbacks.Lock()
	defer e.callbacks.Unlock()
	e.o.OnAnswer(r)
}

func (e *engine) sessionDone(d SessionDone) {
	if e.o.OnSession == nil {
		return
	}
	e.callbacks.Lock()
	defer e.callbacks.Unlock()
	e.o.OnSession(d)
}
