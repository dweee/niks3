package hook //nolint:testpackage // Exercises injected GC registration and queue crash recovery internals.

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"testing"
)

// retained reports whether anything under the queue's state directory, a
// pending root or a hold, keeps output out of Nix's garbage collection.
func (f *rootFixture) retained(output string) bool {
	found := false
	_ = filepath.WalkDir(filepath.Dir(f.db), func(path string, d fs.DirEntry, err error) error {
		if err == nil && d.Type()&fs.ModeSymlink != 0 {
			if target, err := os.Readlink(path); err == nil && target == output {
				found = true
			}
		}

		return nil
	})

	return found
}

// collect is a Nix garbage collection: whatever nothing retains is gone.
func (f *rootFixture) collect(outputs ...string) {
	for _, o := range outputs {
		if !f.retained(o) {
			f.mu.Lock()
			f.statErrs[o] = fs.ErrNotExist
			f.mu.Unlock()
		}
	}
}

// A <drv>^* entry whose upload failed is retried later, and its realisations
// are read from the outputs in the store. Releasing an output because its own
// push went through must not let a garbage collection take it from the entry.
func TestFailedTraceKeepsItsOutputsUntilItIsPushed(t *testing.T) {
	t.Parallel()
	f := newRootFixture(t)
	q := f.open(t)
	drv, output := fixtureDrv("built"), fixtureOutput("built")
	entry := drv + "^*"
	if err := q.Enqueue(QueueEntries(output, drv)); err != nil {
		t.Fatal(err)
	}

	traceUploadWorks, tracePushed, traceLost := false, false, false
	push := func(_ context.Context, paths []string) ([]string, error) {
		if !slices.Contains(paths, entry) {
			return paths, nil
		}
		if !traceUploadWorks {
			return nil, errors.New("uploading the build trace failed")
		}
		// The client skips a realisation whose output is not in the store.
		if _, err := f.stat(output); err != nil {
			traceLost = true

			return nil, nil //nolint:nilerr // the client's skip is a success
		}
		tracePushed = true

		return []string{output}, nil
	}
	w := NewWorker(q, push, 10, nil)

	// The batch fails as a whole; the output alone goes through, the trace
	// does not.
	w.step(context.Background())
	requireQueueCount(t, q, 1)

	f.collect(output)

	traceUploadWorks = true
	w.step(context.Background())

	if traceLost {
		t.Fatal("the build trace was dropped: its output was collected after it had been uploaded on its own")
	}
	if !tracePushed {
		t.Fatal("the build trace was never pushed")
	}
	requireQueueCount(t, q, 0)
	requireRoot(t, f, output, false)
	if f.retained(output) || f.retained(drv) {
		t.Fatal("roots left behind once the trace was pushed")
	}
}

// A trace entry that cannot be pushed must not keep its outputs in the queue.
func TestFailedTraceDoesNotBlockItsOutputs(t *testing.T) {
	t.Parallel()
	f := newRootFixture(t)
	q := f.open(t)
	drv, output := fixtureDrv("built"), fixtureOutput("built")
	if err := q.Enqueue(QueueEntries(output, drv)); err != nil {
		t.Fatal(err)
	}

	w := NewWorker(q, func(_ context.Context, paths []string) ([]string, error) {
		if slices.Contains(paths, drv+"^*") {
			return nil, errors.New("upload failed")
		}

		return paths, nil
	}, 10, nil)
	w.step(context.Background())

	got, _ := q.FetchBatch(10)
	if !reflect.DeepEqual(got, []string{drv + "^*"}) {
		t.Fatalf("queue = %v, want only the derivation entry", got)
	}
	requireRoot(t, f, output, false)
}

// Restarting with the trace still queued keeps its outputs held, and pushing
// it later releases them.
func TestHeldOutputsSurviveRestartAndReleaseWithTheirTrace(t *testing.T) {
	t.Parallel()
	f := newRootFixture(t)
	q := f.open(t)
	drv, output := fixtureDrv("built"), fixtureOutput("built")
	entry := drv + "^*"
	if err := q.Enqueue(QueueEntries(output, drv)); err != nil {
		t.Fatal(err)
	}
	if err := q.Remove([]string{output}); err != nil {
		t.Fatal(err)
	}
	if !f.retained(output) {
		t.Fatal("output released while its trace is queued")
	}
	_ = q.Close()

	reopened := f.open(t)
	requireQueueCount(t, reopened, 1)
	if !f.retained(output) {
		t.Fatal("restart released a held output")
	}
	if err := reopened.Remove([]string{entry}); err != nil {
		t.Fatal(err)
	}
	if f.retained(output) || f.retained(drv) {
		t.Fatal("roots left behind after the trace left the queue")
	}
}

// A hold nothing queued explains is a leftover of an interrupted run.
func TestStartupDropsHoldsOfEntriesThatLeftTheQueue(t *testing.T) {
	t.Parallel()
	f := newRootFixture(t)
	q := f.open(t)
	drv, output := fixtureDrv("built"), fixtureOutput("built")
	if err := q.Enqueue(QueueEntries(output, drv)); err != nil {
		t.Fatal(err)
	}
	if err := q.Remove([]string{output}); err != nil {
		t.Fatal(err)
	}
	// The trace left the queue and lost its root, as after a crash that
	// finished its removal but not that of its holds.
	if err := q.remove([]string{drv + "^*"}); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(f.root(drv + "^*")); err != nil {
		t.Fatal(err)
	}
	_ = q.Close()
	f.open(t)
	if f.retained(output) {
		t.Fatal("hold kept for an entry that is no longer queued")
	}
}
