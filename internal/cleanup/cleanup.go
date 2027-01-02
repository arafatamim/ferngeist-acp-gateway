// Package cleanup runs the routine cleanup its owners register. An owner says
// what it can drop; the daemon decides when.
package cleanup

import (
	"context"
	"time"
)

// Interval is how often a started Runner runs its periodic handlers.
const Interval = 30 * time.Second

// Runner collects cleanup handlers and runs them. Register everything while
// composing, before RunStartup and Start: it is not safe for concurrent use. A
// nil Runner ignores registrations, for owners built without routine cleanup.
type Runner struct {
	startup  []func(context.Context)
	periodic []func()
}

// OnStartup registers fn to clear what a previous process left behind.
// Handlers run in registration order and must not depend on each other.
func (r *Runner) OnStartup(fn func(context.Context)) {
	if r != nil {
		r.startup = append(r.startup, fn)
	}
}

// Periodically registers fn to drop expired state every Interval.
func (r *Runner) Periodically(fn func()) {
	if r != nil {
		r.periodic = append(r.periodic, fn)
	}
}

// RunStartup runs the startup handlers. Call it before any agent launches: a
// running agent may still load files from its install.
func (r *Runner) RunStartup(ctx context.Context) {
	if r == nil {
		return
	}
	for _, fn := range r.startup {
		fn(ctx)
	}
}

// Start runs the periodic handlers every Interval until ctx is cancelled or the
// returned stop is called. stop waits for a run in progress.
func (r *Runner) Start(ctx context.Context) (stop func()) {
	if r == nil {
		return func() {}
	}
	ctx, cancel := context.WithCancel(ctx)
	done := make(chan struct{})
	go func() {
		defer close(done)
		ticker := time.NewTicker(Interval)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				for _, fn := range r.periodic {
					fn()
				}
			}
		}
	}()
	return func() {
		cancel()
		<-done
	}
}
