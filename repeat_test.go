package godog

import (
	"bytes"
	"context"
	"errors"
	"io"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func repeatFeature(contents string) *Options {
	return &Options{
		Strict: true,
		Format: "progress",
		Output: io.Discard,
		FeatureContents: []Feature{
			{Name: "repeat", Contents: []byte(contents)},
		},
	}
}

type repeatCtxKey struct{}

// testPacer is a RepeatPacer and the release of its slots, to be called on every result.
type testPacer struct {
	pace func() bool
	done func()
}

type repeatSum struct{ Started, Passed, Failed int64 }

// repeat runs ts in repeat mode, and returns exit code with the totals of the results.
func repeat(ts TestSuite, p testPacer, onResult func(ScenarioResult)) (sum repeatSum, code int) {
	ts.RepeatPacer = p.pace
	ts.OnResult = func(r ScenarioResult) {
		p.done()

		atomic.AddInt64(&sum.Started, 1)

		if r.Failed {
			atomic.AddInt64(&sum.Failed, 1)
		} else {
			atomic.AddInt64(&sum.Passed, 1)
		}

		if onResult != nil {
			onResult(r)
		}
	}

	code = ts.Run()

	return sum, code
}

// closedLoop starts a run as soon as fewer than max are in flight, n runs in total, 0 is unlimited.
func closedLoop(ctx context.Context, n int64, max int) testPacer {
	var (
		started int64
		sem     = make(chan struct{}, max)
	)

	return testPacer{
		pace: func() bool {
			if ctx.Err() != nil || (n != 0 && started >= n) {
				return false
			}

			select {
			case sem <- struct{}{}:
				started++

				return true
			case <-ctx.Done():
				return false
			}
		},
		done: func() { <-sem },
	}
}

// ratePacer starts rate runs per second by the clock, starts above max in flight are dropped.
func ratePacer(ctx context.Context, rate float64, max int, dropped *int64) testPacer {
	var (
		last     = time.Now()
		credit   float64
		inflight int64
	)

	return testPacer{
		pace: func() bool {
			for ctx.Err() == nil {
				now := time.Now()
				credit += now.Sub(last).Seconds() * rate
				last = now

				if credit >= 1 {
					credit--

					if atomic.LoadInt64(&inflight) >= int64(max) {
						atomic.AddInt64(dropped, 1)

						continue
					}

					atomic.AddInt64(&inflight, 1)

					return true
				}

				time.Sleep(time.Millisecond)
			}

			return false
		},
		done: func() { atomic.AddInt64(&inflight, -1) },
	}
}

func TestRepeat_CountAndInitializersOnce(t *testing.T) {
	var (
		suiteInits, scenarioInits     int32
		beforeSuite, afterSuite       int32
		beforeScenario, afterScenario int32
		stepRuns, results             int32
		mu                            sync.Mutex
		seen                          = map[string]bool{}
	)

	opts := repeatFeature(`
Feature: f
  Scenario: first
    Given a step
    Then another step
`)

	ts := TestSuite{
		TestSuiteInitializer: func(sc *TestSuiteContext) {
			atomic.AddInt32(&suiteInits, 1)
			sc.BeforeSuite(func() { atomic.AddInt32(&beforeSuite, 1) })
			sc.AfterSuite(func() { atomic.AddInt32(&afterSuite, 1) })
		},
		ScenarioInitializer: func(sc *ScenarioContext) {
			atomic.AddInt32(&scenarioInits, 1)
			sc.Before(func(ctx context.Context, _ *Scenario) (context.Context, error) {
				atomic.AddInt32(&beforeScenario, 1)

				return ctx, nil
			})
			sc.After(func(ctx context.Context, _ *Scenario, _ error) (context.Context, error) {
				atomic.AddInt32(&afterScenario, 1)

				return ctx, nil
			})
			sc.Step(`^a step$`, func() { atomic.AddInt32(&stepRuns, 1) })
			sc.Step(`^another step$`, func() { atomic.AddInt32(&stepRuns, 1) })
		},
		Options: opts,
	}

	sum, code := repeat(ts, closedLoop(context.Background(), 50, 8), func(r ScenarioResult) {
		atomic.AddInt32(&results, 1)

		assert.False(t, r.Failed)
		assert.NoError(t, r.Err)
		require.Len(t, r.Steps, 2)
		assert.Equal(t, "a step", r.Steps[0].Text)
		assert.Equal(t, StepPassed, r.Steps[0].Status)
		assert.Equal(t, "another step", r.Steps[1].Text)
		assert.Equal(t, "first", r.Pickle.Name)

		mu.Lock()
		seen[r.Pickle.Id] = true
		mu.Unlock()
	})
	require.Equal(t, 0, code)

	assert.Equal(t, int64(50), sum.Started)
	assert.Equal(t, int64(50), sum.Passed)
	assert.Equal(t, int64(0), sum.Failed)

	assert.Equal(t, int32(1), suiteInits)
	assert.Equal(t, int32(1), scenarioInits, "scenario initializer must be called once, not per run")
	assert.Equal(t, int32(1), beforeSuite)
	assert.Equal(t, int32(1), afterSuite)
	assert.Equal(t, int32(50), beforeScenario)
	assert.Equal(t, int32(50), afterScenario)
	assert.Equal(t, int32(100), stepRuns)
	assert.Equal(t, int32(50), results)
	assert.Len(t, seen, 1)
}

func TestRepeat_RunsPicklesInTurn(t *testing.T) {
	var counts sync.Map // Scenario name -> *int32.

	ts := TestSuite{
		ScenarioInitializer: func(sc *ScenarioContext) {
			sc.Step(`^a step$`, func() {})
		},
		Options: repeatFeature(`
Feature: f
  Scenario: one
    Given a step
  Scenario: two
    Given a step
`),
	}

	_, code := repeat(ts, closedLoop(context.Background(), 10, 1), func(r ScenarioResult) {
		c, _ := counts.LoadOrStore(r.Pickle.Name, new(int32))
		atomic.AddInt32(c.(*int32), 1)
	})
	require.Equal(t, 0, code)

	for _, name := range []string{"one", "two"} {
		c, ok := counts.Load(name)
		require.True(t, ok, name)
		assert.Equal(t, int32(5), atomic.LoadInt32(c.(*int32)), name)
	}
}

// Per run state set up in a Before hook must not leak between concurrent runs of the same shared steps.
func TestRepeat_ContextIsolation(t *testing.T) {
	var (
		seq        int64
		mismatches int32
		peak, cur  int32
	)

	ts := TestSuite{
		ScenarioInitializer: func(sc *ScenarioContext) {
			sc.Before(func(ctx context.Context, _ *Scenario) (context.Context, error) {
				return context.WithValue(ctx, repeatCtxKey{}, atomic.AddInt64(&seq, 1)), nil
			})
			sc.Step(`^a step$`, func(ctx context.Context) context.Context {
				id := ctx.Value(repeatCtxKey{}).(int64)

				n := atomic.AddInt32(&cur, 1)
				for p := atomic.LoadInt32(&peak); n > p && !atomic.CompareAndSwapInt32(&peak, p, n); p = atomic.LoadInt32(&peak) {
				}

				time.Sleep(5 * time.Millisecond) // Let other runs interleave.
				atomic.AddInt32(&cur, -1)

				return context.WithValue(ctx, repeatCtxKey{}, id*1000) // Step own state.
			})
			sc.Step(`^the same run id$`, func(ctx context.Context) {
				time.Sleep(5 * time.Millisecond)

				// Value of this run only: Before hook id (1..200) multiplied by the previous step, never
				// another run's one.
				id := ctx.Value(repeatCtxKey{}).(int64)
				if id%1000 != 0 || id < 1000 || id > 200*1000 {
					atomic.AddInt32(&mismatches, 1)
				}
			})
		},
		Options: repeatFeature(`
Feature: f
  Scenario: s
    Given a step
    Then the same run id
`),
	}

	var (
		mu   sync.Mutex
		seen = map[time.Time]bool{}
	)

	sum, code := repeat(ts, closedLoop(context.Background(), 200, 32), func(r ScenarioResult) {
		assert.False(t, r.Failed)
		mu.Lock()
		seen[r.Started] = true
		mu.Unlock()
	})
	require.Equal(t, 0, code)

	assert.Equal(t, int64(200), sum.Passed)
	assert.Equal(t, int64(200), atomic.LoadInt64(&seq), "before hook must be called for every run")
	assert.Equal(t, int32(0), mismatches)
	assert.Greater(t, atomic.LoadInt32(&peak), int32(1), "runs must be concurrent for the test to mean anything")
}

func TestRepeat_FailedScenario(t *testing.T) {
	boom := errors.New("boom")

	ts := TestSuite{
		ScenarioInitializer: func(sc *ScenarioContext) {
			sc.Step(`^a step$`, func() {})
			sc.Step(`^a failing step$`, func() error { return boom })
			sc.Step(`^a skipped step$`, func() { t.Error("must be skipped") })
		},
		Options: repeatFeature(`
Feature: f
  Scenario: s
    Given a step
    When a failing step
    Then a skipped step
`),
	}

	var got []ScenarioResult

	var mu sync.Mutex

	sum, code := repeat(ts, closedLoop(context.Background(), 3, 4), func(r ScenarioResult) {
		mu.Lock()
		got = append(got, r)
		mu.Unlock()
	})
	require.Equal(t, exitFailure, code)

	assert.Equal(t, int64(3), sum.Started)
	assert.Equal(t, int64(0), sum.Passed)
	assert.Equal(t, int64(3), sum.Failed)
	require.Len(t, got, 3)

	for _, r := range got {
		assert.True(t, r.Failed)
		assert.ErrorIs(t, r.Err, boom)
		require.Len(t, r.Steps, 3)
		assert.Equal(t, StepPassed, r.Steps[0].Status)
		assert.Equal(t, StepFailed, r.Steps[1].Status)
		assert.ErrorIs(t, r.Steps[1].Err, boom)
		assert.Equal(t, StepSkipped, r.Steps[2].Status)
	}
}

func TestRepeat_StepDuration(t *testing.T) {
	ts := TestSuite{
		ScenarioInitializer: func(sc *ScenarioContext) {
			sc.Step(`^a slow step$`, func() { time.Sleep(30 * time.Millisecond) })
		},
		Options: repeatFeature(`
Feature: f
  Scenario: s
    Given a slow step
`),
	}

	var res ScenarioResult

	_, code := repeat(ts, closedLoop(context.Background(), 1, 1), func(r ScenarioResult) { res = r })
	require.Equal(t, 0, code)

	require.Len(t, res.Steps, 1)
	assert.GreaterOrEqual(t, res.Steps[0].Duration, 30*time.Millisecond)
	assert.GreaterOrEqual(t, res.Duration, res.Steps[0].Duration)
}

func TestRepeat_ContextCancelDrainsInflight(t *testing.T) {
	var started, finished int32

	ts := TestSuite{
		ScenarioInitializer: func(sc *ScenarioContext) {
			sc.Step(`^a slow step$`, func() {
				atomic.AddInt32(&started, 1)
				time.Sleep(50 * time.Millisecond)
				atomic.AddInt32(&finished, 1)
			})
		},
		Options: repeatFeature(`
Feature: f
  Scenario: s
    Given a slow step
`),
	}

	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()

	// Closed loop, no limit: runs until the context is done.
	start := time.Now()
	sum, code := repeat(ts, closedLoop(ctx, 0, 4), nil)
	require.Equal(t, 0, code)

	assert.Greater(t, sum.Started, int64(4))
	assert.Equal(t, sum.Started, sum.Passed+sum.Failed, "in flight runs must be finished before return")
	assert.Equal(t, atomic.LoadInt32(&started), atomic.LoadInt32(&finished))
	assert.Less(t, time.Since(start), 2*time.Second)
}

// The cap is the pacer's business: with a pacer that drops starts over it, no more than that many run at once.
func TestRepeat_PacerControlsConcurrency(t *testing.T) {
	var cur, peak int32

	ts := TestSuite{
		ScenarioInitializer: func(sc *ScenarioContext) {
			sc.Step(`^a slow step$`, func() {
				n := atomic.AddInt32(&cur, 1)
				for p := atomic.LoadInt32(&peak); n > p && !atomic.CompareAndSwapInt32(&peak, p, n); p = atomic.LoadInt32(&peak) {
				}

				time.Sleep(50 * time.Millisecond)
				atomic.AddInt32(&cur, -1)
			})
		},
		Options: repeatFeature(`
Feature: f
  Scenario: s
    Given a slow step
`),
	}

	ctx, cancel := context.WithTimeout(context.Background(), 400*time.Millisecond)
	defer cancel()

	var drops int64

	sum, code := repeat(ts, ratePacer(ctx, 500, 2, &drops), nil)
	require.Equal(t, 0, code)

	assert.Greater(t, atomic.LoadInt64(&drops), int64(0), "starts over the cap are dropped by the pacer")
	assert.Greater(t, sum.Started, int64(0))
	assert.Equal(t, sum.Started, sum.Passed+sum.Failed)
	assert.LessOrEqual(t, atomic.LoadInt32(&peak), int32(2))
}

func TestRepeat_ClosedLoopRunsOneAtATime(t *testing.T) {
	ts := TestSuite{
		ScenarioInitializer: func(sc *ScenarioContext) {
			sc.Step(`^a slow step$`, func() { time.Sleep(20 * time.Millisecond) })
		},
		Options: repeatFeature(`
Feature: f
  Scenario: s
    Given a slow step
`),
	}

	start := time.Now()
	sum, code := repeat(ts, closedLoop(context.Background(), 10, 1), nil)
	require.Equal(t, 0, code)

	assert.Equal(t, int64(10), sum.Passed)
	assert.GreaterOrEqual(t, time.Since(start), 200*time.Millisecond, "one at a time")
	assert.Less(t, time.Since(start), 2*time.Second)
}

func TestRepeat_DefaultContextReachesSteps(t *testing.T) {
	var got string

	ts := TestSuite{
		ScenarioInitializer: func(sc *ScenarioContext) {
			sc.Step(`^a step$`, func(ctx context.Context) {
				got, _ = ctx.Value(repeatCtxKey{}).(string)
			})
		},
		Options: repeatFeature(`
Feature: f
  Scenario: s
    Given a step
`),
	}

	ts.Options.DefaultContext = context.WithValue(context.Background(), repeatCtxKey{}, "from options")

	_, code := repeat(ts, closedLoop(context.Background(), 1, 1), nil)
	require.Equal(t, 0, code)

	assert.Equal(t, "from options", got)
}

func TestRepeat_NoScenarios(t *testing.T) {
	ts := TestSuite{
		ScenarioInitializer: func(*ScenarioContext) {},
		Options:             repeatFeature("Feature: empty\n"),
	}

	_, code := repeat(ts, closedLoop(context.Background(), 1, 1), nil)
	assert.Equal(t, exitOptionError, code)
}

func TestRepeat_UndefinedStepFailsInStrictMode(t *testing.T) {
	ts := TestSuite{
		ScenarioInitializer: func(*ScenarioContext) {},
		Options: repeatFeature(`
Feature: f
  Scenario: s
    Given nobody defined this
`),
	}

	var res ScenarioResult

	sum, code := repeat(ts, closedLoop(context.Background(), 1, 1), func(r ScenarioResult) { res = r })
	require.Equal(t, exitFailure, code)

	assert.Equal(t, int64(1), sum.Failed)
	assert.True(t, res.Failed)
	require.Len(t, res.Steps, 1)
	assert.Equal(t, StepUndefined, res.Steps[0].Status)
	assert.ErrorIs(t, res.Err, ErrUndefined)
}

// Without a pacer it is a usual run: every scenario once, formatters are used, results are still reported.
func TestRepeat_NoPacerIsUsualRun(t *testing.T) {
	for _, concurrency := range []int{1, 4} {
		var (
			steps   int32
			mu      sync.Mutex
			results = map[string]ScenarioResult{}
			out     bytes.Buffer
		)

		opts := repeatFeature(`
Feature: f
  Scenario: good
    Given a step
  Scenario: bad
    Given a step
    When a failing step
`)
		opts.Concurrency = concurrency
		opts.Output = &out

		ts := TestSuite{
			ScenarioInitializer: func(sc *ScenarioContext) {
				sc.Step(`^a step$`, func() { atomic.AddInt32(&steps, 1) })
				sc.Step(`^a failing step$`, func() error { return errors.New("boom") })
			},
			OnResult: func(r ScenarioResult) {
				mu.Lock()
				results[r.Pickle.Name] = r
				mu.Unlock()
			},
			Options: opts,
		}

		assert.Equal(t, exitFailure, ts.Run(), concurrency)
		assert.Equal(t, int32(2), steps)
		require.Len(t, results, 2)

		assert.False(t, results["good"].Failed)
		require.Len(t, results["good"].Steps, 1)
		assert.Equal(t, StepPassed, results["good"].Steps[0].Status)

		assert.True(t, results["bad"].Failed)
		require.Len(t, results["bad"].Steps, 2)
		assert.Equal(t, StepFailed, results["bad"].Steps[1].Status)

		assert.Contains(t, out.String(), "2 scenarios", "formatter must still get the events")
	}
}

func repeatPeak(t *testing.T, concurrency int, starts int) int32 {
	var cur, peak int32

	var n int64

	ts := TestSuite{
		ScenarioInitializer: func(sc *ScenarioContext) {
			sc.Step(`^a slow step$`, func() {
				c := atomic.AddInt32(&cur, 1)
				for p := atomic.LoadInt32(&peak); c > p && !atomic.CompareAndSwapInt32(&peak, p, c); p = atomic.LoadInt32(&peak) {
				}

				time.Sleep(30 * time.Millisecond)
				atomic.AddInt32(&cur, -1)
			})
		},
		Options: repeatFeature(`
Feature: f
  Scenario: s
    Given a slow step
`),
	}

	ts.Options.Concurrency = concurrency

	// A plain pacer without own limits: starts as fast as it is allowed.
	sum, code := repeat(ts, testPacer{pace: func() bool { n++; return n <= int64(starts) }, done: func() {}}, nil)
	require.Equal(t, 0, code)
	require.Equal(t, int64(starts), sum.Passed)

	return atomic.LoadInt32(&peak)
}

func TestRepeat_ConcurrencyLimitsRunsInFlight(t *testing.T) {
	assert.LessOrEqual(t, repeatPeak(t, 3, 30), int32(3))
	assert.Equal(t, int32(3), repeatPeak(t, 3, 30), "the limit must be used")
}

func TestRepeat_NoConcurrencyIsUnlimited(t *testing.T) {
	assert.Greater(t, repeatPeak(t, 0, 30), int32(3))
}

func TestRepeat_FormatIsIgnored(t *testing.T) {
	for _, format := range []string{"events", "no-such-format", "cucumber:" + t.TempDir() + "/out.json"} {
		opt := repeatFeature(`
Feature: f
  Scenario: s
    Given a failing step
`)
		opt.Format = format

		ts := TestSuite{
			ScenarioInitializer: func(sc *ScenarioContext) {
				sc.Step(`^a failing step$`, func() error { return errors.New("boom") })
			},
			Options: opt,
		}

		_, code := repeat(ts, closedLoop(context.Background(), 1, 1), nil)
		assert.Equal(t, exitFailure, code, format)
	}
}
