package hook_test

import (
	"context"
	"net"
	"path/filepath"
	"testing"
	"time"

	"github.com/Mic92/niks3/hook"
)

// TestDaemonIdleExitKeepsInFlightEnqueue covers a slow enqueue (registering GC
// roots spawns nix) that is still running when the idle timer fires. The
// daemon must wait for it and upload what it queued rather than exit with the
// path stranded in the queue.
//
//nolint:paralleltest,nolintlint // t.Chdir requires sequential tests; linter versions differ.
func TestDaemonIdleExitKeepsInFlightEnqueue(t *testing.T) {
	// macOS limits a socket path to 103 bytes, which the sandbox's temp dir exceeds.
	t.Chdir(t.TempDir())

	const socketPath = "test.sock"

	lc := net.ListenConfig{}

	ln, err := lc.Listen(context.Background(), "unix", socketPath)
	if err != nil {
		t.Fatalf("listen: %v", err)
	}

	queue, err := hook.OpenQueue(filepath.Join(t.TempDir(), "queue.db"))
	if err != nil {
		t.Fatalf("OpenQueue: %v", err)
	}

	defer func() { _ = queue.Close() }()

	workerNotify := make(chan struct{}, 1)
	idleNotify := make(chan struct{}, 1)
	enqueueStarted := make(chan struct{})

	// The enqueue outlasts the idle timeout several times over.
	const (
		idleTimeout  = 50 * time.Millisecond
		enqueueDelay = 400 * time.Millisecond
	)

	queueFunc := func(paths []string) error {
		close(enqueueStarted)
		time.Sleep(enqueueDelay)

		enqueueErr := queue.Enqueue(paths)

		select {
		case workerNotify <- struct{}{}:
		default:
		}

		select {
		case idleNotify <- struct{}{}:
		default:
		}

		return enqueueErr //nolint:wrapcheck // test helper
	}

	push, uploaded := recordingPush()

	daemon := &hook.Daemon{
		Server:      hook.NewServer(ln, queueFunc),
		Worker:      hook.NewWorker(queue, push, 5, workerNotify),
		IdleTimeout: idleTimeout,
		IdleNotify:  idleNotify,
	}

	done := make(chan error, 1)

	go func() { done <- daemon.Run(context.Background()) }()

	path := writeTestFile(t, t.TempDir(), "in-flight")

	sendDone := make(chan error, 1)

	go func() { sendDone <- hook.SendPaths(socketPath, []string{path}) }()

	<-enqueueStarted

	select {
	case err := <-done:
		if err != nil {
			t.Errorf("Run: %v", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("daemon did not exit after the idle timeout")
	}

	if err := <-sendDone; err != nil {
		// The client may give up on a slow enqueue; the path still lands.
		t.Logf("SendPaths: %v", err)
	}

	batches := uploaded()
	if len(batches) != 1 || len(batches[0]) != 1 || batches[0][0] != path {
		t.Errorf("uploaded batches = %v, want one batch with %q", batches, path)
	}

	if left := remaining(t, queue); len(left) != 0 {
		t.Errorf("queue not drained on exit, left: %v", left)
	}
}
