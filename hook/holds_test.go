package hook //nolint:testpackage // Exercises injected GC registration and queue crash recovery internals.

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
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

// Holds are created before the roots, so an entry that cannot be rooted must
// not leave holds behind in the running process.
func TestUnrootableTraceLeavesNoHolds(t *testing.T) {
	t.Parallel()
	f := newRootFixture(t)
	q := f.open(t)
	drv, output := fixtureDrv("built"), fixtureOutput("built")
	f.failPath = drv
	if err := q.Enqueue(QueueEntries(output, drv)); err != nil {
		t.Fatal(err)
	}

	got, _ := q.FetchBatch(10)
	if !reflect.DeepEqual(got, []string{output}) {
		t.Fatalf("queue = %v, want only the output", got)
	}
	holds, err := os.ReadDir(q.roots.holds)
	if err != nil || len(holds) != 0 {
		t.Fatalf("holds = %v, err = %v, want none", holds, err)
	}
}

// Submitting a batch again while the trace's root cannot be registered must
// not release the holds of the first submission: that trace is still queued,
// and its retry reads the realisations from the outputs.
func TestFailedDuplicateEnqueueKeepsHoldsOfQueuedTrace(t *testing.T) {
	t.Parallel()
	f := newRootFixture(t)
	q := f.open(t)
	drv, output := fixtureDrv("duplicate"), fixtureOutput("duplicate")
	entry := drv + "^*"
	batch := QueueEntries(output, drv)
	if err := q.Enqueue(batch); err != nil {
		t.Fatal(err)
	}
	f.failPath = drv
	if err := q.Enqueue(batch); err != nil {
		t.Fatal(err)
	}
	worker := NewWorker(q, func(_ context.Context, paths []string) ([]string, error) {
		if slices.Contains(paths, entry) {
			return nil, errors.New("temporary trace push failure")
		}

		return paths, nil
	}, 10, nil)
	worker.step(context.Background())
	requireQueueCount(t, q, 1)
	f.collect(output)
	if _, err := f.stat(output); err != nil {
		t.Fatalf("hold of the queued trace vanished before its retry: %v", err)
	}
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

// Store names may be 211 bytes long; a hold is named after an output and an
// entry, and must fit a file name whatever they are.
func TestHoldsOfMaximumLengthStoreNames(t *testing.T) {
	t.Parallel()
	f := newRootFixture(t)
	q := f.open(t)
	const maxName = 211 // the longest name a store path can have
	output := fixtureOutput(strings.Repeat("o", maxName))
	drv := fixtureOutput(strings.Repeat("d", maxName-len(".drv"))) + ".drv"
	entry := drv + "^*"
	if err := q.Enqueue(QueueEntries(output, drv)); err != nil {
		t.Fatal(err)
	}
	if err := q.Remove([]string{output}); err != nil {
		t.Fatal(err)
	}
	if !f.retained(output) {
		t.Fatal("output not held for its trace: its hold could not be created")
	}
	holds, err := os.ReadDir(filepath.Join(filepath.Dir(f.db), "gcroot-holds"))
	if err != nil || len(holds) != 1 {
		t.Fatalf("holds = %v, %v; want exactly one", holds, err)
	}
	if got := len(holds[0].Name()); got > 255 {
		t.Fatalf("hold name is %d bytes", got)
	}
	_ = q.Close()

	// The hold survives startup pruning while the trace is queued, and goes
	// with it.
	reopened := f.open(t)
	if !f.retained(output) {
		t.Fatal("restart dropped the hold of a queued trace")
	}
	if err := reopened.Remove([]string{entry}); err != nil {
		t.Fatal(err)
	}
	if f.retained(output) || f.retained(drv) {
		t.Fatal("roots left behind after the trace left the queue")
	}
}

// The same output held for two traces, and two outputs held for one trace,
// each keep their own hold.
func TestHoldsDoNotCollide(t *testing.T) {
	t.Parallel()
	f := newRootFixture(t)
	q := f.open(t)
	drvA, drvB := fixtureDrv("a"), fixtureDrv("b")
	out1, out2 := fixtureOutput("one"), fixtureOutput("two")
	if err := q.Enqueue(QueueEntries(out1, drvA)); err != nil {
		t.Fatal(err)
	}
	if err := q.Enqueue(QueueEntries(out1, drvB)); err != nil {
		t.Fatal(err)
	}
	if err := q.Enqueue(QueueEntries(out2, drvA)); err != nil {
		t.Fatal(err)
	}
	if err := q.Remove([]string{out1, out2}); err != nil {
		t.Fatal(err)
	}
	if err := q.Remove([]string{drvA + "^*"}); err != nil {
		t.Fatal(err)
	}
	if !f.retained(out1) {
		t.Fatal("output released with the first trace while the second is queued")
	}
	if f.retained(out2) {
		t.Fatal("output still held after its only trace was pushed")
	}
}

// A hold that is not named by hash, such as the <output>@<entry> links of a
// development version, is pruned at startup.
func TestStartupPrunesUnrecognisedHolds(t *testing.T) {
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
	holds := filepath.Join(filepath.Dir(f.db), "gcroot-holds")
	legacy := filepath.Join(holds, filepath.Base(output)+"@"+filepath.Base(drv))
	if err := os.Symlink(output, legacy); err != nil {
		t.Fatal(err)
	}
	_ = q.Close()
	f.open(t)
	if _, err := os.Lstat(legacy); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("legacy hold kept: %v", err)
	}
	if !f.retained(output) {
		t.Fatal("the current hold was pruned with it")
	}
}

// processDied stands in for the hook process being killed.
type processDied struct{}

// A process that dies part-way through Enqueue must never leave a state the
// next start recovers into a queued derivation entry whose outputs are not
// held for it: a failed trace push followed by a successful output-only push
// would release the outputs' last root and let GC take them before the trace
// retries.
func TestInterruptedEnqueueRetainsOutputForRecoveredTrace(t *testing.T) {
	t.Parallel()
	drv, output := fixtureDrv("crash"), fixtureOutput("crash")
	entry := drv + "^*"

	for die := 1; ; die++ {
		f := newRootFixture(t)
		q := f.open(t)
		var calls int
		f.before = func(string) {
			calls++
			if calls == die {
				panic(processDied{})
			}
		}
		func() {
			defer func() {
				if r := recover(); r != nil {
					if _, died := r.(processDied); !died {
						panic(r)
					}
				}
			}()
			_ = q.Enqueue(QueueEntries(output, drv))
		}()
		if calls < die {
			return // Enqueue finished without reaching this point: all of them were covered.
		}
		f.before = nil
		if err := q.Close(); err != nil {
			t.Fatal(err)
		}
		q = f.open(t)

		paths, err := q.FetchBatch(10)
		if err != nil {
			t.Fatal(err)
		}
		if !slices.Contains(paths, entry) || !slices.Contains(paths, output) {
			continue // The entry was never queued: nothing to push, nothing to retain.
		}
		w := NewWorker(q, func(_ context.Context, paths []string) ([]string, error) {
			if len(paths) > 1 || paths[0] == entry {
				return nil, errors.New("temporary trace push failure")
			}

			return paths, nil
		}, 10, nil)
		w.step(context.Background())

		f.collect(output)
		if _, err := f.stat(output); err != nil {
			t.Fatalf("death at root command %d: the recovered trace entry lost its output: %v", die, err)
		}
	}
}
