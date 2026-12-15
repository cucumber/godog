package godog

import (
	"context"
	"fmt"
	"io"
	"reflect"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestNestedScenarioSubtests(t *testing.T) {
	const feature = `Feature: Capacity
  Scenario: baseline
    Given a standalone check

  Rule: scale up
    Scenario: first
      Given a concurrent check
    Scenario Outline: example <kind>
      Given a concurrent check

      Examples:
        | kind |
        | A    |
`

	for _, nest := range []bool{false, true} {
		t.Run(fmt.Sprintf("nested=%v", nest), func(t *testing.T) {
			var mu sync.Mutex
			var names []string
			record := func(ctx context.Context) {
				name := strings.TrimPrefix(T(ctx).Name(), t.Name()+"/")
				mu.Lock()
				defer mu.Unlock()
				names = append(names, name)
			}

			// Both scenarios must start before either returns, even within a rule.
			var started int
			bothStarted := make(chan struct{})
			check := func(ctx context.Context) error {
				record(ctx)
				mu.Lock()
				started++
				if started == 2 {
					close(bothStarted)
				}
				mu.Unlock()
				select {
				case <-bothStarted:
					return nil
				case <-time.After(5 * time.Second):
					return fmt.Errorf("scenarios did not run concurrently")
				}
			}

			suite := TestSuite{
				ScenarioInitializer: func(sc *ScenarioContext) {
					sc.Step("^a standalone check$", func(ctx context.Context) { record(ctx) })
					sc.Step("^a concurrent check$", check)
				},
				Options: &Options{
					Format:          "progress",
					Output:          io.Discard,
					TestingT:        t,
					NestSubtests:    nest,
					Concurrency:     2,
					FeatureContents: []Feature{{Name: "capacity.feature", Contents: []byte(feature)}},
				},
			}
			if code := suite.Run(); code != 0 {
				t.Fatalf("suite status = %d, want 0", code)
			}
			want := []string{"baseline", "example_A", "first"}
			if nest {
				want = []string{
					"Feature:_Capacity/Rule:_scale_up/example_A",
					"Feature:_Capacity/Rule:_scale_up/first",
					"Feature:_Capacity/baseline",
				}
			}
			sort.Strings(names)
			if !reflect.DeepEqual(names, want) {
				t.Errorf("subtest paths = %q, want %q", names, want)
			}
		})
	}
}
