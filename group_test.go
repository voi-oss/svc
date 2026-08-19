package svc

import (
	"errors"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
)

// minimalWorker implements only the required Worker interface, none of the
// optional Aliver/Healther/Gatherer ones -- used to verify Group treats
// those as no-opinion rather than panicking or misbehaving.
type minimalWorker struct {
	initErr error
	runErr  error
	termErr error
}

func (w *minimalWorker) Init(*zap.Logger) error { return w.initErr }
func (w *minimalWorker) Run() error             { return w.runErr }
func (w *minimalWorker) Terminate() error       { return w.termErr }

// gathererWorker wraps a WorkerMock with a Gatherer implementation, so
// tests can exercise Group's optional-Gatherer aggregation without
// modifying the shared WorkerMock used across svc_test.go.
type gathererWorker struct {
	*WorkerMock
	registry *prometheus.Registry
}

func newGathererWorker(t *testing.T, metricName string) *gathererWorker {
	t.Helper()
	registry := prometheus.NewRegistry()
	counter := prometheus.NewCounter(prometheus.CounterOpts{Name: metricName})
	registry.MustRegister(counter)
	counter.Inc()

	return &gathererWorker{
		WorkerMock: &WorkerMock{
			InitFunc:      func(*zap.Logger) error { return nil },
			RunFunc:       func() error { return nil },
			TerminateFunc: func() error { return nil },
		},
		registry: registry,
	}
}

func (w *gathererWorker) Gatherer() prometheus.Gatherer { return w.registry }

func TestGroup_Init(t *testing.T) {
	t.Run("runs every worker's Init concurrently instead of sequentially", func(t *testing.T) {
		// Uses a barrier instead of a wall-clock threshold: each worker's
		// Init signals it has started, then blocks until released. If Init
		// ran sequentially, only the first worker would ever reach the
		// barrier (the rest would be waiting for it to finish first), so
		// started.Wait() would never return. This avoids the CI-flakiness
		// risk of asserting an upper bound on elapsed wall-clock time.
		const workerCount = 3
		var started sync.WaitGroup
		started.Add(workerCount)
		release := make(chan struct{})

		group := NewGroup()
		for i := 0; i < workerCount; i++ {
			group.Add(fmt.Sprintf("worker-%d", i), &WorkerMock{
				InitFunc: func(*zap.Logger) error {
					started.Done()
					<-release
					return nil
				},
				RunFunc:       func() error { return nil },
				TerminateFunc: func() error { return nil },
			})
		}

		done := make(chan error, 1)
		go func() { done <- group.Init(zap.NewNop()) }()

		startedCh := make(chan struct{})
		go func() {
			started.Wait()
			close(startedCh)
		}()

		select {
		case <-startedCh:
			// every worker's Init started concurrently
		case <-time.After(2 * time.Second):
			t.Fatal("not every worker's Init started concurrently")
		}

		close(release)
		require.NoError(t, <-done)
	})

	t.Run("propagates an error but still waits for every worker", func(t *testing.T) {
		wantErr := errors.New("boom")
		var slowInitCalled bool

		group := NewGroup().
			Add("failing", &WorkerMock{
				InitFunc:      func(*zap.Logger) error { return wantErr },
				RunFunc:       func() error { return nil },
				TerminateFunc: func() error { return nil },
			}).
			Add("slow-but-ok", &WorkerMock{
				InitFunc: func(*zap.Logger) error {
					time.Sleep(50 * time.Millisecond)
					slowInitCalled = true
					return nil
				},
				RunFunc:       func() error { return nil },
				TerminateFunc: func() error { return nil },
			})

		err := group.Init(zap.NewNop())

		require.ErrorIs(t, err, wantErr)
		require.True(t, slowInitCalled)
	})

	t.Run("combines errors from multiple failing workers instead of keeping only the first", func(t *testing.T) {
		errA := errors.New("worker a boom")
		errB := errors.New("worker b boom")

		group := NewGroup().
			Add("a", &WorkerMock{
				InitFunc:      func(*zap.Logger) error { return errA },
				RunFunc:       func() error { return nil },
				TerminateFunc: func() error { return nil },
			}).
			Add("b", &WorkerMock{
				InitFunc:      func(*zap.Logger) error { return errB },
				RunFunc:       func() error { return nil },
				TerminateFunc: func() error { return nil },
			})

		err := group.Init(zap.NewNop())

		require.ErrorIs(t, err, errA)
		require.ErrorIs(t, err, errB)
	})

	t.Run("wraps the error with the failing worker's name", func(t *testing.T) {
		wantErr := errors.New("boom")
		group := NewGroup().Add("my-worker", &WorkerMock{
			InitFunc:      func(*zap.Logger) error { return wantErr },
			RunFunc:       func() error { return nil },
			TerminateFunc: func() error { return nil },
		})

		err := group.Init(zap.NewNop())

		require.ErrorIs(t, err, wantErr)
		require.Contains(t, err.Error(), "my-worker")
	})

	t.Run("converts a panicking worker's Init into an error instead of crashing", func(t *testing.T) {
		group := NewGroup().Add("panics", &WorkerMock{
			InitFunc:      func(*zap.Logger) error { panic("init boom") },
			RunFunc:       func() error { return nil },
			TerminateFunc: func() error { return nil },
		})

		err := group.Init(zap.NewNop())

		require.Error(t, err)
		require.Contains(t, err.Error(), "init boom")
		require.Contains(t, err.Error(), "panics")
	})

	t.Run("does not terminate any worker when Init fully succeeds", func(t *testing.T) {
		var terminated bool
		group := NewGroup().Add("worker", &WorkerMock{
			InitFunc: func(*zap.Logger) error { return nil },
			RunFunc:  func() error { return nil },
			TerminateFunc: func() error {
				terminated = true
				return nil
			},
		})

		err := group.Init(zap.NewNop())

		require.NoError(t, err)
		require.False(t, terminated)
	})

	t.Run("terminates already-succeeded siblings when another worker fails to init", func(t *testing.T) {
		wantErr := errors.New("init boom")
		var succeededTerminated bool

		group := NewGroup().
			Add("succeeds", &WorkerMock{
				InitFunc: func(*zap.Logger) error { return nil },
				RunFunc:  func() error { return nil },
				TerminateFunc: func() error {
					succeededTerminated = true
					return nil
				},
			}).
			Add("fails", &WorkerMock{
				InitFunc:      func(*zap.Logger) error { return wantErr },
				RunFunc:       func() error { return nil },
				TerminateFunc: func() error { return nil },
			})

		err := group.Init(zap.NewNop())

		require.ErrorIs(t, err, wantErr)
		require.True(t, succeededTerminated)
	})

	t.Run("merges a cleanup Terminate error with the original Init failure", func(t *testing.T) {
		initErr := errors.New("init boom")
		termErr := errors.New("cleanup terminate boom")

		group := NewGroup().
			Add("succeeds-but-fails-cleanup", &WorkerMock{
				InitFunc:      func(*zap.Logger) error { return nil },
				RunFunc:       func() error { return nil },
				TerminateFunc: func() error { return termErr },
			}).
			Add("fails", &WorkerMock{
				InitFunc:      func(*zap.Logger) error { return initErr },
				RunFunc:       func() error { return nil },
				TerminateFunc: func() error { return nil },
			})

		err := group.Init(zap.NewNop())

		require.ErrorIs(t, err, initErr)
		require.ErrorIs(t, err, termErr)
	})
}

func TestGroup_Run(t *testing.T) {
	t.Run("returns the first error immediately, without waiting for the rest", func(t *testing.T) {
		wantErr := errors.New("run boom")
		block := make(chan struct{})
		defer close(block) // avoid leaking the goroutine after the test

		group := NewGroup().
			Add("fails-fast", &WorkerMock{
				InitFunc:      func(*zap.Logger) error { return nil },
				RunFunc:       func() error { return wantErr },
				TerminateFunc: func() error { return nil },
			}).
			Add("still-running", &WorkerMock{
				InitFunc: func(*zap.Logger) error { return nil },
				RunFunc: func() error {
					<-block
					return nil
				},
				TerminateFunc: func() error { return nil },
			})

		done := make(chan error, 1)
		go func() { done <- group.Run() }()

		select {
		case err := <-done:
			require.ErrorIs(t, err, wantErr)
		case <-time.After(time.Second):
			t.Fatal("Run did not return promptly after one worker errored")
		}
	})

	t.Run("does not return until every worker has finished, even if one exits early", func(t *testing.T) {
		const delay = 100 * time.Millisecond

		group := NewGroup().
			Add("fast-clean-exit", &WorkerMock{
				InitFunc:      func(*zap.Logger) error { return nil },
				RunFunc:       func() error { return nil },
				TerminateFunc: func() error { return nil },
			}).
			Add("slower-clean-exit", &WorkerMock{
				InitFunc: func(*zap.Logger) error { return nil },
				RunFunc: func() error {
					time.Sleep(delay)
					return nil
				},
				TerminateFunc: func() error { return nil },
			})

		start := time.Now()
		err := group.Run()
		elapsed := time.Since(start)

		require.NoError(t, err)
		require.GreaterOrEqual(t, elapsed, delay)
	})

	t.Run("a later error from a sibling worker still surfaces after another already exited cleanly", func(t *testing.T) {
		wantErr := errors.New("late boom")

		group := NewGroup().
			Add("fast-clean-exit", &WorkerMock{
				InitFunc:      func(*zap.Logger) error { return nil },
				RunFunc:       func() error { return nil },
				TerminateFunc: func() error { return nil },
			}).
			Add("late-error", &WorkerMock{
				InitFunc: func(*zap.Logger) error { return nil },
				RunFunc: func() error {
					time.Sleep(50 * time.Millisecond)
					return wantErr
				},
				TerminateFunc: func() error { return nil },
			})

		err := group.Run()

		require.ErrorIs(t, err, wantErr)
	})

	t.Run("wraps the error with the failing worker's name", func(t *testing.T) {
		wantErr := errors.New("run boom")
		group := NewGroup().Add("my-worker", &WorkerMock{
			InitFunc:      func(*zap.Logger) error { return nil },
			RunFunc:       func() error { return wantErr },
			TerminateFunc: func() error { return nil },
		})

		err := group.Run()

		require.ErrorIs(t, err, wantErr)
		require.Contains(t, err.Error(), "my-worker")
	})

	t.Run("converts a panicking worker's Run into an error instead of crashing", func(t *testing.T) {
		group := NewGroup().Add("panics", &WorkerMock{
			InitFunc:      func(*zap.Logger) error { return nil },
			RunFunc:       func() error { panic("run boom") },
			TerminateFunc: func() error { return nil },
		})

		err := group.Run()

		require.Error(t, err)
		require.Contains(t, err.Error(), "run boom")
		require.Contains(t, err.Error(), "panics")
	})

	t.Run("does not silently drop an error that finishes at the same moment as the group", func(t *testing.T) {
		// Regression test for a race in the final select between errs and
		// done: a worker whose Run fails instantly (e.g. a listener bind
		// error) sends to errs and then, via its deferred wg.Done(), lets
		// done become ready in short order too -- so by the time the
		// select runs, both channels can be simultaneously ready, and a
		// naive `select { case <-errs: ...; case <-done: return nil }`
		// picks between them pseudo-randomly. Repeat many times: with the
		// old code this would return nil on a meaningful fraction of
		// iterations; it must always return the error.
		for i := 0; i < 200; i++ {
			wantErr := errors.New("instant boom")
			group := NewGroup().Add("fails-instantly", &WorkerMock{
				InitFunc:      func(*zap.Logger) error { return nil },
				RunFunc:       func() error { return wantErr },
				TerminateFunc: func() error { return nil },
			})

			err := group.Run()
			require.ErrorIs(t, err, wantErr)
		}
	})
}

func TestGroup_Terminate(t *testing.T) {
	t.Run("terminates every worker and propagates the error", func(t *testing.T) {
		wantErr := errors.New("terminate boom")
		var okTerminated bool

		group := NewGroup().
			Add("failing", &WorkerMock{
				InitFunc:      func(*zap.Logger) error { return nil },
				RunFunc:       func() error { return nil },
				TerminateFunc: func() error { return wantErr },
			}).
			Add("ok", &WorkerMock{
				InitFunc: func(*zap.Logger) error { return nil },
				RunFunc:  func() error { return nil },
				TerminateFunc: func() error {
					okTerminated = true
					return nil
				},
			})

		err := group.Terminate()

		require.ErrorIs(t, err, wantErr)
		require.True(t, okTerminated)
	})

	t.Run("combines errors from multiple failing workers instead of keeping only the first", func(t *testing.T) {
		errA := errors.New("worker a terminate boom")
		errB := errors.New("worker b terminate boom")

		group := NewGroup().
			Add("a", &WorkerMock{
				InitFunc:      func(*zap.Logger) error { return nil },
				RunFunc:       func() error { return nil },
				TerminateFunc: func() error { return errA },
			}).
			Add("b", &WorkerMock{
				InitFunc:      func(*zap.Logger) error { return nil },
				RunFunc:       func() error { return nil },
				TerminateFunc: func() error { return errB },
			})

		err := group.Terminate()

		require.ErrorIs(t, err, errA)
		require.ErrorIs(t, err, errB)
	})

	t.Run("wraps the error with the failing worker's name", func(t *testing.T) {
		wantErr := errors.New("terminate boom")
		group := NewGroup().Add("my-worker", &WorkerMock{
			InitFunc:      func(*zap.Logger) error { return nil },
			RunFunc:       func() error { return nil },
			TerminateFunc: func() error { return wantErr },
		})

		err := group.Terminate()

		require.ErrorIs(t, err, wantErr)
		require.Contains(t, err.Error(), "my-worker")
	})

	t.Run("converts a panicking worker's Terminate into an error instead of crashing", func(t *testing.T) {
		group := NewGroup().Add("panics", &WorkerMock{
			InitFunc:      func(*zap.Logger) error { return nil },
			RunFunc:       func() error { return nil },
			TerminateFunc: func() error { panic("terminate boom") },
		})

		err := group.Terminate()

		require.Error(t, err)
		require.Contains(t, err.Error(), "terminate boom")
		require.Contains(t, err.Error(), "panics")
	})
}

func TestGroup_Gatherer(t *testing.T) {
	t.Run("merges every worker's registry", func(t *testing.T) {
		group := NewGroup().
			Add("one", newGathererWorker(t, "fake_worker_one_calls_total")).
			Add("two", newGathererWorker(t, "fake_worker_two_calls_total"))

		families, err := group.Gatherer().Gather()
		require.NoError(t, err)

		var names []string
		for _, f := range families {
			names = append(names, f.GetName())
		}
		require.ElementsMatch(t, []string{"fake_worker_one_calls_total", "fake_worker_two_calls_total"}, names)
	})

	t.Run("skips workers that don't implement Gatherer", func(t *testing.T) {
		group := NewGroup().
			Add("gatherer", newGathererWorker(t, "fake_worker_calls_total")).
			Add("not-a-gatherer", &minimalWorker{})

		families, err := group.Gatherer().Gather()
		require.NoError(t, err)
		require.Len(t, families, 1)
		require.Equal(t, "fake_worker_calls_total", families[0].GetName())
	})
}

func TestGroup_Healthy(t *testing.T) {
	t.Run("unhealthy if any worker implementing Healther reports unhealthy", func(t *testing.T) {
		wantErr := errors.New("boom")
		group := NewGroup().
			Add("healthy", &WorkerMock{HealthyFunc: func() error { return nil }}).
			Add("unhealthy", &WorkerMock{HealthyFunc: func() error { return wantErr }})

		err := group.Healthy()
		require.ErrorIs(t, err, wantErr)
		require.Contains(t, err.Error(), "unhealthy")
	})

	t.Run("healthy by default when no worker implements Healther", func(t *testing.T) {
		group := NewGroup().
			Add("minimal", &minimalWorker{})

		require.NoError(t, group.Healthy())
	})
}

func TestGroup_Alive(t *testing.T) {
	t.Run("not alive if any worker implementing Aliver reports not alive", func(t *testing.T) {
		wantErr := errors.New("boom")
		group := NewGroup().
			Add("alive", &WorkerMock{AliveFunc: func() error { return nil }}).
			Add("not-alive", &WorkerMock{AliveFunc: func() error { return wantErr }})

		err := group.Alive()
		require.ErrorIs(t, err, wantErr)
		require.Contains(t, err.Error(), "not-alive")
	})

	t.Run("alive by default when no worker implements Aliver", func(t *testing.T) {
		group := NewGroup().
			Add("minimal", &minimalWorker{})

		require.NoError(t, group.Alive())
	})
}

func TestGroup_Add(t *testing.T) {
	t.Run("returns the same group for chaining", func(t *testing.T) {
		group := NewGroup()
		got := group.Add("worker", &minimalWorker{})
		require.Same(t, group, got)
	})

	t.Run("panics on a duplicate worker name", func(t *testing.T) {
		group := NewGroup().Add("worker", &minimalWorker{})

		require.Panics(t, func() {
			group.Add("worker", &minimalWorker{})
		})
	})
}
