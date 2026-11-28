package ask

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// funcProvider answers each request with a function of the run's context.
type funcProvider func(ctx context.Context, r Request) (Response, error)

func (f funcProvider) Ask(ctx context.Context, r Request) (Response, Attempts, error) {
	resp, err := f(ctx, r)
	return resp, 0, err
}

func yes(p float64) Response {
	return Response{Answer: Answer{Kind: YesNo, Yes: &p, Probability: p}}
}

// sources builds n sessions of `units` units each. loaded and maxLoaded count
// sessions read and not yet reported, for the memory bound.
func sources(n, units int, loaded, maxLoaded *atomic.Int64) []Source {
	out := make([]Source, n)
	for i := range out {
		out[i] = Source{Load: func() ([]Unit, error) {
			now := loaded.Add(1)
			for {
				old := maxLoaded.Load()
				if now <= old || maxLoaded.CompareAndSwap(old, now) {
					break
				}
			}
			us := make([]Unit, units)
			for k := range us {
				us[k] = Unit{Session: string(rune('a' + i)), First: k + 1, Last: k + 1, State: map[string]any{"turn": k + 1, "session": i}}
			}
			return us, nil
		}}
	}
	return out
}

// No more than Jobs requests are ever out at once, and the pool does fill.
// Every request is held until the pool has been full for a window, so a
// surplus worker, which would pick up a request at once, is out alongside them
// when it is counted. The window is that detection time, paid once by a
// passing run; the ceiling is reached only by a pool that never fills.
func TestRunBoundsRequestsInFlight(t *testing.T) {
	const jobs = 3
	var inFlight, most atomic.Int64
	release := make(chan struct{})
	var once sync.Once
	var loaded, maxLoaded atomic.Int64
	_, err := Run(context.Background(), sources(4, 5, &loaded, &maxLoaded), RunOptions{
		Jobs: jobs, IsYes: func(Answer) bool { return false },
		OnSession: func(SessionDone) { loaded.Add(-1) },
		Provider: funcProvider(func(ctx context.Context, _ Request) (Response, error) {
			now := inFlight.Add(1)
			defer inFlight.Add(-1)
			for {
				old := most.Load()
				if now <= old || most.CompareAndSwap(old, now) {
					break
				}
			}
			if now >= jobs {
				once.Do(func() { time.AfterFunc(100*time.Millisecond, func() { close(release) }) })
			}
			select {
			case <-release:
			case <-time.After(5 * time.Second):
			}
			return yes(0.1), nil
		}),
	})
	if err != nil {
		t.Fatal(err)
	}
	if most.Load() != jobs {
		t.Errorf("at most %d requests were out at once, want exactly %d", most.Load(), jobs)
	}
}

// A run reads no more than Jobs sessions before letting one go, whatever the
// selection's size.
func TestRunBoundsSessionsHeld(t *testing.T) {
	var loaded, maxLoaded atomic.Int64
	reported := 0
	_, err := Run(context.Background(), sources(12, 3, &loaded, &maxLoaded), RunOptions{
		Jobs: 2, IsYes: func(Answer) bool { return false },
		OnSession: func(SessionDone) { reported++; loaded.Add(-1) },
		Provider: funcProvider(func(context.Context, Request) (Response, error) {
			time.Sleep(time.Millisecond) // lets sessions overlap, so a missing bound shows
			return yes(0.1), nil
		}),
	})
	if err != nil {
		t.Fatal(err)
	}
	if maxLoaded.Load() > 2 || reported != 12 {
		t.Errorf("held %d sessions at once (want at most 2), reported %d of 12", maxLoaded.Load(), reported)
	}
}

// A failure stops the run without hanging, even with one worker, and every
// session is still reported — those never read as not reached.
func TestRunStopsOnFailure(t *testing.T) {
	var loaded, maxLoaded atomic.Int64
	var calls atomic.Int64
	var done []SessionDone
	_, err := Run(context.Background(), sources(5, 4, &loaded, &maxLoaded), RunOptions{
		Jobs: 1, IsYes: func(Answer) bool { return false },
		OnSession: func(d SessionDone) { done = append(done, d) },
		Provider: funcProvider(func(context.Context, Request) (Response, error) {
			if calls.Add(1) == 2 {
				return Response{}, ErrUnavailable
			}
			return yes(0.1), nil
		}),
	})
	if !errors.Is(err, ErrUnavailable) {
		t.Fatalf("err = %v", err)
	}
	unreached := 0
	for _, d := range done {
		if !d.Reached {
			unreached++
		}
	}
	if len(done) != 5 || unreached == 0 {
		t.Errorf("reported %d sessions (want 5), %d not reached (want some)", len(done), unreached)
	}
}

// A cancelled run returns no error of its own and reports every session.
func TestRunCancelled(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	var loaded, maxLoaded atomic.Int64
	reported := 0
	_, err := Run(ctx, sources(6, 3, &loaded, &maxLoaded), RunOptions{
		Jobs: 2, IsYes: func(Answer) bool { return false },
		OnSession: func(SessionDone) { reported++ },
		Provider: funcProvider(func(ctx context.Context, _ Request) (Response, error) {
			cancel()
			<-ctx.Done()
			return Response{}, ctx.Err()
		}),
	})
	if err != nil || reported != 6 {
		t.Errorf("err = %v, reported %d of 6", err, reported)
	}
}

// A result keeps no state: the turns a request sent are let go once answered.
func TestRunLetsStateGo(t *testing.T) {
	var loaded, maxLoaded atomic.Int64
	held := 0
	_, err := Run(context.Background(), sources(2, 3, &loaded, &maxLoaded), RunOptions{
		Jobs: 2, IsYes: func(Answer) bool { return false },
		OnAnswer: func(r Result) {
			if r.Unit.State != nil {
				held++
			}
		},
		Provider: funcProvider(func(context.Context, Request) (Response, error) { return yes(0.1), nil }),
	})
	if err != nil || held != 0 {
		t.Errorf("err = %v, %d results kept their state", err, held)
	}
}
