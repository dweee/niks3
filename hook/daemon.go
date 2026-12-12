package hook

import (
	"context"
	"log/slog"
	"time"
)

// Daemon runs the socket server, the upload worker and the idle exit of
// `niks3-hook serve` together.
type Daemon struct {
	Server *Server
	Worker *Worker

	// IdleTimeout stops the daemon after this long without activity while the
	// queue is empty; 0 disables it.
	IdleTimeout time.Duration
	// IdleNotify is signalled on activity (an enqueue) and resets the timer.
	IdleNotify <-chan struct{}
}

// Run serves until ctx is cancelled or the idle exit fires, then drains the
// queue before it returns.
func (d *Daemon) Run(ctx context.Context) error {
	ctx, stop := context.WithCancel(ctx)
	defer stop()

	// The worker must outlive the server: a connection still being handled
	// when the idle timer fires or a signal arrives can enqueue paths after
	// ctx is done (registering GC roots spawns nix and can take seconds).
	// Cancelling the worker with ctx would run its final drain before those
	// paths exist and strand them in the queue. Stop it once Serve has
	// returned, i.e. after every connection has finished.
	workerCtx, workerCancel := context.WithCancel(context.WithoutCancel(ctx))
	defer workerCancel()

	workerDone := make(chan struct{})

	go func() {
		defer close(workerDone)

		d.Worker.Run(workerCtx)
	}()

	if d.IdleTimeout > 0 {
		go d.idleExit(ctx, stop)
	}

	err := d.Server.Serve(ctx)

	workerCancel()
	<-workerDone

	return err
}

// idleExit calls stop once the idle timer fires with an empty queue.
//
//nolint:contextcheck // Queue.Count uses background context; local SQLite op
func (d *Daemon) idleExit(ctx context.Context, stop context.CancelFunc) {
	idleTimer := time.NewTimer(d.IdleTimeout)
	defer idleTimer.Stop()

	for {
		select {
		case <-ctx.Done():
			return
		case <-d.IdleNotify:
			if !idleTimer.Stop() {
				select {
				case <-idleTimer.C:
				default:
				}
			}

			idleTimer.Reset(d.IdleTimeout)
		case <-idleTimer.C:
			if d.Worker.QueueEmpty() {
				slog.Info("Idle timeout reached and queue is empty, shutting down")
				stop()

				return
			}

			slog.Debug("Idle timeout fired but queue is non-empty, waiting")
			idleTimer.Reset(d.IdleTimeout)
		}
	}
}
