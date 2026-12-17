package godog

import (
	"fmt"
	"sync"
	"sync/atomic"
	"time"

	"github.com/cucumber/godog/formatters"
)

// ScenarioResult is the outcome of a single scenario run in TestSuite.OnResult.
type ScenarioResult struct {
	Pickle   *Scenario
	Started  time.Time
	Duration time.Duration
	Err      error // First error that should fail the scenario, nil if passed.
	Failed   bool
	Steps    []StepResult
}

// StepResult is the outcome of a single step of ScenarioResult.
type StepResult struct {
	Text     string
	Status   StepResultStatus
	Duration time.Duration
	Err      error
}

// repeat runs the pickles over and over, concurrently, as long as the pacer allows, see TestSuite.RepeatPacer.
func (r *runner) repeat(concurrency int) (failed bool, err error) {
	var pickles []*Scenario
	for _, f := range r.features {
		pickles = append(pickles, f.Pickles...)
	}

	if len(pickles) == 0 {
		return false, fmt.Errorf("no scenarios to repeat")
	}

	// The storage is only written to, with ids of the pickles and steps, so it does not grow
	// while the same scenarios are repeated.
	base := &suite{
		storage:        r.storage,
		strict:         r.strict,
		defaultContext: r.defaultContext,
	}

	suiteCtx := TestSuiteContext{suite: base}
	if r.testSuiteInitializer != nil {
		r.testSuiteInitializer(&suiteCtx)
	}

	for _, f := range suiteCtx.beforeSuiteHandlers {
		f()
	}

	if r.scenarioInitializer != nil {
		r.scenarioInitializer(&ScenarioContext{suite: base})
	}

	var (
		started int64
		failedN int64
		wg      sync.WaitGroup
		sem     chan struct{} // Slots of runs in flight, nil is unlimited.
	)

	if concurrency > 0 {
		sem = make(chan struct{}, concurrency)
	}

	startRun := func(p *Scenario) {
		defer wg.Done()

		s := *base // Shares steps and hooks, read-only after initialization.
		res := s.runPickleCollect(p, nil)

		if res.Failed {
			atomic.StoreInt64(&failedN, 1)
		}

		if sem != nil {
			<-sem
		}

		if r.onResult != nil {
			r.onResult(res)
		}
	}

	// A slot is taken before the pacer is called, so that a pacer with accumulating credit
	// does not start a burst when a slot is freed after a wait.
	for {
		if sem != nil {
			sem <- struct{}{}
		}

		if !r.repeatPacer() {
			if sem != nil {
				<-sem
			}

			break
		}

		p := pickles[started%int64(len(pickles))]
		started++

		wg.Add(1)

		go startRun(p)
	}

	wg.Wait()

	for _, f := range suiteCtx.afterSuiteHandlers {
		f()
	}

	return atomic.LoadInt64(&failedN) != 0, nil
}

// runPickleCollect runs the pickle (s must be a per-run copy of the suite) and collects the result.
// Formatter events are forwarded to next, if it is not nil.
func (s *suite) runPickleCollect(p *Scenario, next Formatter) ScenarioResult {
	rf := &resultFormatter{next: next}
	s.fmt = rf

	res := ScenarioResult{Pickle: p, Started: time.Now()}
	rf.mark = res.Started

	err := s.runPickle(p)

	res.Duration = time.Since(res.Started)
	res.Failed = s.shouldFail(err)
	if res.Failed {
		res.Err = err
	}
	res.Steps = rf.steps

	return res
}

// resultFormatter collects step results of a single scenario run, and passes events on to the next formatter.
type resultFormatter struct {
	next  Formatter
	mark  time.Time
	steps []StepResult
}

func (f *resultFormatter) TestRunStarted() {
	if f.next != nil {
		f.next.TestRunStarted()
	}
}

func (f *resultFormatter) Feature(d *GherkinDocument, uri string, c []byte) {
	if f.next != nil {
		f.next.Feature(d, uri, c)
	}
}

func (f *resultFormatter) Pickle(p *Scenario) {
	if f.next != nil {
		f.next.Pickle(p)
	}
}

func (f *resultFormatter) Summary() {
	if f.next != nil {
		f.next.Summary()
	}
}

func (f *resultFormatter) Defined(p *Scenario, s *Step, d *formatters.StepDefinition) {
	f.mark = time.Now()

	if f.next != nil {
		f.next.Defined(p, s, d)
	}
}

func (f *resultFormatter) add(step *Step, status StepResultStatus, err error) {
	now := time.Now()
	f.steps = append(f.steps, StepResult{Text: step.Text, Status: status, Duration: now.Sub(f.mark), Err: err})
	f.mark = now
}

func (f *resultFormatter) Failed(p *Scenario, s *Step, d *formatters.StepDefinition, err error) {
	f.add(s, StepFailed, err)

	if f.next != nil {
		f.next.Failed(p, s, d, err)
	}
}

func (f *resultFormatter) Passed(p *Scenario, s *Step, d *formatters.StepDefinition) {
	f.add(s, StepPassed, nil)

	if f.next != nil {
		f.next.Passed(p, s, d)
	}
}

func (f *resultFormatter) Skipped(p *Scenario, s *Step, d *formatters.StepDefinition) {
	f.add(s, StepSkipped, nil)

	if f.next != nil {
		f.next.Skipped(p, s, d)
	}
}

func (f *resultFormatter) Undefined(p *Scenario, s *Step, d *formatters.StepDefinition) {
	f.add(s, StepUndefined, nil)

	if f.next != nil {
		f.next.Undefined(p, s, d)
	}
}

func (f *resultFormatter) Pending(p *Scenario, s *Step, d *formatters.StepDefinition) {
	f.add(s, StepPending, nil)

	if f.next != nil {
		f.next.Pending(p, s, d)
	}
}

func (f *resultFormatter) Ambiguous(p *Scenario, s *Step, d *formatters.StepDefinition, err error) {
	f.add(s, StepAmbiguous, err)

	if f.next != nil {
		f.next.Ambiguous(p, s, d, err)
	}
}
