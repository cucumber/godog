package load_test

// This example shows how to use a scenario as a load test: the scenario is parsed and its steps are registered
// once, and then it is started over and over, concurrently, at a pace of your choice.
//
// Run with: go test -v -rate 500 -duration 5s

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/cucumber/godog"
)

var (
	rate     = flag.Float64("rate", 200, "scenarios to start per second")
	duration = flag.Duration("duration", 3*time.Second, "how long to start scenarios")
	inflight = flag.Int("inflight", 1000, "max scenarios in flight, 0 for no limit")
)

// newService is a tiny in-memory service under test.
func newService() *httptest.Server {
	var (
		mu    sync.Mutex
		items = map[int]string{}
	)

	mux := http.NewServeMux()
	mux.HandleFunc("POST /items", func(w http.ResponseWriter, r *http.Request) {
		var req struct{ Name string }
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)

			return
		}

		mu.Lock()
		id := len(items) + 1
		items[id] = req.Name
		mu.Unlock()

		time.Sleep(5 * time.Millisecond) // Pretend to work.

		_ = json.NewEncoder(w).Encode(map[string]any{"id": id})
	})
	mux.HandleFunc("GET /items/{id}", func(w http.ResponseWriter, r *http.Request) {
		var id int

		_, _ = fmt.Sscan(r.PathValue("id"), &id)

		mu.Lock()
		name, ok := items[id]
		mu.Unlock()

		if !ok {
			http.NotFound(w, r)

			return
		}

		_ = json.NewEncoder(w).Encode(map[string]any{"id": id, "name": name})
	})

	return httptest.NewServer(mux)
}

// run is the state of a single scenario run. Steps are registered once and shared by all the runs,
// so whatever belongs to a run is kept in its context.
type run struct {
	baseURL string
	itemID  int
}

type runKey struct{}

func TestLoad(t *testing.T) {
	srv := newService()
	defer srv.Close()

	// Everything is shared between runs, so it has to be safe for concurrent use.
	client := &http.Client{Transport: &http.Transport{MaxIdleConnsPerHost: 1000}}

	ctx, cancel := context.WithTimeout(context.Background(), *duration)
	defer cancel()

	var (
		mu        sync.Mutex
		latencies []time.Duration
		failures  = map[string]int{}
		started   int
		failed    int
	)

	// The pacer decides when the next scenario is started. This one is a plain rate limit that catches up
	// when it is late. It returns false to stop, then the scenarios in flight are finished.
	interval := time.Duration(float64(time.Second) / *rate)
	next := time.Now()

	pacer := func() bool {
		next = next.Add(interval)

		select {
		case <-time.After(time.Until(next)):
			started++

			return true
		case <-ctx.Done():
			return false
		}
	}

	status := godog.TestSuite{
		Name: "load",
		ScenarioInitializer: func(sc *godog.ScenarioContext) {
			// Runs for every scenario run, to set up its own state.
			sc.Before(func(ctx context.Context, _ *godog.Scenario) (context.Context, error) {
				return context.WithValue(ctx, runKey{}, &run{baseURL: srv.URL}), nil
			})

			sc.Step(`^an item service client$`, func() {})
			sc.Step(`^I create an item named "([^"]*)"$`, func(ctx context.Context, name string) error {
				r := ctx.Value(runKey{}).(*run)

				resp, err := client.Post(r.baseURL+"/items", "application/json", strings.NewReader(fmt.Sprintf(`{"name":%q}`, name)))
				if err != nil {
					return err
				}
				defer resp.Body.Close()

				var body struct{ ID int }
				if err := json.NewDecoder(resp.Body).Decode(&body); err != nil {
					return err
				}

				r.itemID = body.ID

				return nil
			})
			sc.Step(`^the item can be read back with name "([^"]*)"$`, func(ctx context.Context, name string) error {
				r := ctx.Value(runKey{}).(*run)

				resp, err := client.Get(fmt.Sprintf("%s/items/%d", r.baseURL, r.itemID))
				if err != nil {
					return err
				}
				defer resp.Body.Close()

				b, _ := io.ReadAll(resp.Body)
				if !strings.Contains(string(b), fmt.Sprintf("%q", name)) {
					return fmt.Errorf("unexpected response: %s", b)
				}

				return nil
			})
		},
		Options: &godog.Options{
			Strict:      true,
			Paths:       []string{"features"},
			Format:      "progress", // Formatters are not used in repeat mode, but the name must be valid.
			Output:      io.Discard,
			Concurrency: *inflight, // Limit of scenarios in flight, 0 is no limit in repeat mode.
		},
		RepeatPacer: pacer,
		// Called for every finished scenario run, concurrently.
		OnResult: func(res godog.ScenarioResult) {
			mu.Lock()
			defer mu.Unlock()

			latencies = append(latencies, res.Duration)

			if res.Failed {
				failed++
				failures[res.Err.Error()]++
			}
		},
	}.Run()

	if status != 0 && len(failures) == 0 {
		t.Fatalf("godog failed to run, status %d", status)
	}

	slices.Sort(latencies)

	if len(latencies) == 0 {
		t.Fatal("no scenarios completed; increase -duration or -rate")
	}

	pct := func(p float64) time.Duration { return latencies[int(float64(len(latencies)-1)*p)] }

	t.Logf("started %d scenarios in %s (%.0f/s), failed %d", started, *duration, float64(started)/duration.Seconds(), failed)
	t.Logf("latency p50=%s p95=%s max=%s", pct(0.5), pct(0.95), latencies[len(latencies)-1])

	for msg, n := range failures {
		t.Errorf("failed %d times: %s", n, msg)
	}
}
