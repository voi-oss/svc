package svc

import (
	"fmt"
	"runtime/debug"
	"sync"

	"github.com/prometheus/client_golang/prometheus"
	"go.uber.org/multierr"
	"go.uber.org/zap"
)

type namedWorker struct {
	name   string
	worker Worker
}

// Group bundles multiple Workers behind a single Worker, running their
// Init/Run/Terminate concurrently instead of sequentially.
//
// SVC.Run() initializes registered workers strictly sequentially, one
// Init() at a time, and only starts serving the health endpoint after every
// worker's Init() has returned. For services with several workers whose
// Init() each does non-trivial I/O (e.g. reconciling external resource
// state), registering them individually costs N times that latency in
// serial, gating startup behind it -- and can exceed a Kubernetes liveness
// probe's budget. Registering them instead as one Group runs Init/Run/
// Terminate concurrently, bounding total startup cost to the slowest
// single worker rather than the sum of all of them.
//
// If Group is combined with SVC.AddWorkerWithInitRetry, note that a retry
// re-runs Init on every grouped worker, including ones that already
// succeeded on a previous attempt -- only do this if every grouped
// worker's Init is idempotent (safe to run more than once).
type Group struct {
	workers []namedWorker
}

var (
	_ Worker   = (*Group)(nil)
	_ Aliver   = (*Group)(nil)
	_ Healther = (*Group)(nil)
	_ Gatherer = (*Group)(nil)
)

func NewGroup() *Group {
	return &Group{}
}

// Add registers a named worker in the group and returns the group for
// chaining. name is used as the child-logger name for that worker's Init,
// mirroring SVC.Run()'s own logger.Named(name) convention.
//
// Add must only be called during setup, before the group is handed to
// SVC.AddWorker -- matching SVC.AddWorker's own setup-only contract (see
// SVC.workers, which is likewise never protected against concurrent
// mutation). It is not safe to call Add concurrently with Init, Run,
// Terminate, Gatherer, Healthy, or Alive.
func (g *Group) Add(name string, w Worker) *Group {
	for _, nw := range g.workers {
		if nw.name == name {
			panic(fmt.Sprintf("svc: Group.Add: duplicate worker name %q", name))
		}
	}
	g.workers = append(g.workers, namedWorker{name: name, worker: w})
	return g
}

// to get the stack trace at the point of the panic is captured
func callRecovering(fn func() error) (err error) {
	defer func() {
		if r := recover(); r != nil {
			stack := debug.Stack()
			if e, ok := r.(error); ok {
				err = fmt.Errorf("panic: %w\n%s", e, stack)
			} else {
				err = fmt.Errorf("panic: %v\n%s", r, stack)
			}
		}
	}()
	return fn()
}

// Init runs every worker's Init concurrently and waits for all of them.
//
// If any worker's Init fails, Init terminates the workers that already
// succeeded before returning
func (g *Group) Init(logger *zap.Logger) error {
	var wg sync.WaitGroup
	var mu sync.Mutex
	var combined error
	succeeded := make([]namedWorker, 0, len(g.workers))

	for _, nw := range g.workers {
		wg.Add(1)
		go func(nw namedWorker) {
			defer wg.Done()
			err := callRecovering(func() error { return nw.worker.Init(logger.Named(nw.name)) })

			mu.Lock()
			defer mu.Unlock()
			if err != nil {
				combined = multierr.Append(combined, fmt.Errorf("%s: %w", nw.name, err))
				return
			}
			succeeded = append(succeeded, nw)
		}(nw)
	}
	wg.Wait()

	if combined == nil {
		return nil
	}

	if termErr := terminateAll(succeeded); termErr != nil {
		combined = multierr.Append(combined, termErr)
	}
	return combined
}

// Run starts every worker's Run concurrently.
func (g *Group) Run() error {
	errs := make(chan error, len(g.workers))
	var wg sync.WaitGroup
	for _, nw := range g.workers {
		wg.Add(1)
		go func(nw namedWorker) {
			defer wg.Done()
			if err := callRecovering(nw.worker.Run); err != nil {
				errs <- fmt.Errorf("%s: %w", nw.name, err)
			}
		}(nw)
	}

	done := make(chan struct{})
	go func() {
		wg.Wait()
		close(done)
	}()

	select {
	case err := <-errs:
		return err
	case <-done:
		select {
		case err := <-errs:
			return err
		default:
			return nil
		}
	}
}

// Terminate terminates every worker concurrently and waits for all of them
func (g *Group) Terminate() error {
	return terminateAll(g.workers)
}

func terminateAll(workers []namedWorker) error {
	var wg sync.WaitGroup
	var mu sync.Mutex
	var combined error
	for _, nw := range workers {
		wg.Add(1)
		go func(nw namedWorker) {
			defer wg.Done()
			if err := callRecovering(nw.worker.Terminate); err != nil {
				mu.Lock()
				combined = multierr.Append(combined, fmt.Errorf("%s: %w", nw.name, err))
				mu.Unlock()
			}
		}(nw)
	}
	wg.Wait()
	return combined
}

// Gatherer merges the Prometheus registries of every grouped worker that
// implements Gatherer, so SVC's own Gatherer detection (see AddWorker)
// continues to expose their metrics on the metrics endpoint.
func (g *Group) Gatherer() prometheus.Gatherer {
	var gs prometheus.Gatherers
	for _, nw := range g.workers {
		if gath, ok := nw.worker.(Gatherer); ok {
			gs = append(gs, gath.Gatherer())
		}
	}
	return gs
}

// Healthy reports unhealthy if any grouped worker implementing Healther
// reports unhealthy. Workers not implementing Healther are treated as
// healthy, matching SVC's own optional-interface handling of
// Healther for individually-registered workers.
func (g *Group) Healthy() error {
	for _, nw := range g.workers {
		if h, ok := nw.worker.(Healther); ok {
			if err := h.Healthy(); err != nil {
				return fmt.Errorf("%s: %w", nw.name, err)
			}
		}
	}
	return nil
}

// Alive reports not-alive if any grouped worker implementing Aliver reports
// not-alive. Workers not implementing Aliver are treated as alive,
// matching SVC's own optional-interface handling of Aliver for
// individually-registered workers.
func (g *Group) Alive() error {
	for _, nw := range g.workers {
		if a, ok := nw.worker.(Aliver); ok {
			if err := a.Alive(); err != nil {
				return fmt.Errorf("%s: %w", nw.name, err)
			}
		}
	}
	return nil
}
