package idempotency

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"time"

	laravel "go.laravel.com"
	"go.laravel.com/cache"
)

// renew keeps extending a held lock, so that a handler slower than the lock's
// lifetime doesn't let a repeat in. The returned function stops it, and
// returns once no renewal can follow.
func renew(ctx context.Context, lock *cache.AtomicLock, ttl time.Duration) (stop func()) {
	ctx, cancel := context.WithCancel(context.WithoutCancel(ctx))
	var running sync.WaitGroup
	running.Go(func() {
		renewed := time.Now()
		ticker := time.NewTicker(ttl / 3)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
			}

			asked := time.Now()
			held, err := lock.Refresh(ctx)
			switch {
			case ctx.Err() != nil:
				return
			case err != nil:
				laravel.Report(ctx, fmt.Errorf("idempotency: renewing a key's lock: %w", err))
			case !held:
				laravel.Report(ctx, ErrLockLost)
				return
			default:
				// Refresh also takes back a lock that ended and is free
				// again, although a repeat may have run in between.
				if asked.Sub(renewed) > ttl {
					laravel.Report(ctx, ErrLockLost)
				}
				renewed = asked
			}
		}
	})

	return func() {
		cancel()
		running.Wait()
	}
}

var errClientLeft = errors.New("idempotency: the client left, and the handler didn't finish within Config.LockTTL")

// detached is the context of a running handler. It outlives the client's
// connection: a client that gives up will repeat the request, and a handler
// cut off half way would leave it no response to get. While the client is
// there, a route's timeout and the server's shutdown still end it.
type detached struct {
	parent context.Context
	cancel context.CancelCauseFunc
	grace  time.Duration
	unhook func() bool

	mu     sync.Mutex
	timer  *time.Timer
	stream bool
	ended  bool
}

// detach returns the context for a handler, which has grace left once the
// client disconnects.
func detach(parent context.Context, grace time.Duration) (context.Context, *detached) {
	ctx, cancel := context.WithCancelCause(context.WithoutCancel(parent))
	d := &detached{parent: parent, cancel: cancel, grace: grace}
	d.unhook = context.AfterFunc(parent, d.parentDone)

	return ctx, d
}

func (d *detached) parentDone() {
	d.mu.Lock()
	defer d.mu.Unlock()

	// The server cancels a request without a cause of its own only when the
	// client disconnects.
	cause := context.Cause(d.parent)
	switch {
	case cause != context.Canceled || d.stream:
		d.cancel(cause)
	case !d.ended:
		d.timer = time.AfterFunc(d.grace, func() { d.cancel(errClientLeft) })
	}
}

// end tells d that the handler returned. A stream is produced after that, and
// from then on follows the client's connection.
func (d *detached) end(stream bool) {
	d.mu.Lock()
	defer d.mu.Unlock()

	d.ended, d.stream = true, stream
	if d.timer != nil {
		d.timer.Stop()
	}
	if !stream {
		d.unhook()
		d.cancel(nil)
	} else if d.parent.Err() != nil {
		d.cancel(context.Cause(d.parent))
	}
}
