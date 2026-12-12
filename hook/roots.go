package hook

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"time"
)

// gcRoots keeps indirect permanent roots next to the persistent queue. Both
// systemd's StateDirectory and the Darwin module already preserve this location.
// The indirect registration is owned by Nix; the queue never writes gcroots/auto.
type gcRoots struct {
	directory string
	// holds keeps the outputs of a build alive until the <drv>^* entry queued
	// with them has been pushed, see hold.
	holds   string
	command func(context.Context, string, ...string) error
	stat    func(string) (os.FileInfo, error)
}

var outputPathPattern = regexp.MustCompile(`^/nix/store/[0-9abcdfghijklmnpqrsvwxyz]{32}-[a-zA-Z0-9+._?=-]+$`)

func validateOutputPath(path string) error {
	if !outputPathPattern.MatchString(path) || strings.HasSuffix(path, ".drv") {
		return fmt.Errorf("expected canonical store output path: %q", path)
	}

	return nil
}

// drvOutputs marks a queue entry for all realisations of a derivation:
// <drv>^*. The hook queues it next to a build's outputs so that the
// realisations are pushed even when the outputs are cached already.
const drvOutputs = "^*"

// drvEntry returns the .drv of a <drv>^* entry.
func drvEntry(entry string) (string, bool) {
	drv, ok := strings.CutSuffix(entry, drvOutputs)
	if !ok || !strings.HasSuffix(drv, ".drv") {
		return "", false
	}

	return drv, true
}

// rootTarget is the store path that keeps a queue entry uploadable: the
// output itself, or the .drv of <drv>^*, which the upload reads to find the
// realisations.
func rootTarget(entry string) string {
	if drv, ok := drvEntry(entry); ok {
		return drv
	}

	return entry
}

// validateEntry accepts a canonical output path or <drv>^* of a canonical .drv.
func validateEntry(entry string) error {
	if drv, ok := drvEntry(entry); ok {
		if !outputPathPattern.MatchString(drv) {
			return fmt.Errorf("expected canonical store derivation path: %q", entry)
		}

		return nil
	}

	return validateOutputPath(entry)
}

// normalizeEntries queues the outputs of a derivation, <drv>^out and the
// like, as <drv>^*, and drops duplicates.
func normalizeEntries(paths []string) []string {
	out := make([]string, 0, len(paths))
	seen := make(map[string]bool, len(paths))

	for _, p := range paths {
		if drv, _, found := strings.Cut(p, "^"); found && strings.HasSuffix(drv, ".drv") {
			p = drv + drvOutputs
		}

		if !seen[p] {
			seen[p] = true
			out = append(out, p)
		}
	}

	return out
}

// OpenQueueWithRoots opens the persistent upload queue and retains each pending
// output against Nix GC. Existing queue entries and roots left by an interrupted
// enqueue/removal are reconciled before the server can acknowledge new work.
func OpenQueueWithRoots(dbPath string) (*Queue, error) {
	return openQueueWithRoots(dbPath, nil, os.Lstat)
}

// Command execution and store existence checks are injectable so tests need no
// running Nix daemon and never register roots in the machine's real store.
func openQueueWithRoots(dbPath string, command func(context.Context, string, ...string) error, stat func(string) (os.FileInfo, error)) (*Queue, error) {
	absolute, err := filepath.Abs(dbPath)
	if err != nil {
		return nil, fmt.Errorf("resolving queue path: %w", err)
	}
	q, err := OpenQueue(absolute)
	if err != nil {
		return nil, err
	}
	if command == nil {
		command = func(ctx context.Context, name string, args ...string) error {
			cmd := exec.CommandContext(ctx, name, args...)
			// Keep exclusive queue ownership until Nix finishes registering a
			// root, even if the hook process exits while that child is running.
			cmd.ExtraFiles = []*os.File{q.owner}
			if err := cmd.Run(); err != nil {
				return fmt.Errorf("registering Nix GC root: %w", err)
			}

			return nil
		}
	}
	q.roots = &gcRoots{
		directory: filepath.Join(filepath.Dir(q.path), "gcroots"),
		holds:     filepath.Join(filepath.Dir(q.path), "gcroot-holds"),
		command:   command,
		stat:      stat,
	}
	if err := q.restoreRoots(); err != nil {
		_ = q.Close()

		return nil, err
	}

	return q, nil
}

func (r *gcRoots) path(output string) string {
	return filepath.Join(r.directory, filepath.Base(output))
}

func (r *gcRoots) register(output string) error {
	return r.registerAt(r.path(output), output)
}

// registerAt roots entry at the link root.
func (r *gcRoots) registerAt(root, output string) error {
	if err := validateEntry(output); err != nil {
		return err
	}
	target := rootTarget(output)
	if _, err := r.stat(target); err != nil {
		return fmt.Errorf("checking pending output: %w", err)
	}
	if existing, err := os.Readlink(root); err == nil && existing != target {
		return fmt.Errorf("unexpected pending root target: %q", existing)
	} else if err != nil && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("checking pending root: %w", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	if drv, ok := drvEntry(output); ok {
		// nix-store --realise would build a .drv; nix build (Nix >= 2.15, Lix)
		// roots the .drv itself. No jobs, builders or substituters: it must
		// never build or fetch.
		return r.command(ctx, "nix", "--extra-experimental-features", "nix-command", "build",
			"--out-link", root, "--max-jobs", "0", "--builders", "",
			"--option", "substitute", "false", "--", drv)
	}

	// Realisation is only used to register an already valid output atomically
	// with Nix's GC. Disable local builds, remote builders, and substitution so
	// recovery/enqueueing can never build or fetch a missing store path.
	return r.command(ctx, "nix-store", "--option", "max-jobs", "0", "--option", "builders", "",
		"--option", "substitute", "false", "--add-root", root, "--indirect", "--realise", output)
}

// nameHash is the fixed-length stand-in for a store base name in a hold's file
// name. A store name can be 211 bytes long, so two of them do not fit in the
// 255 bytes a file name may have.
func nameHash(path string) string {
	sum := sha256.Sum256([]byte(filepath.Base(path)))

	return hex.EncodeToString(sum[:])
}

// holdPrefix starts the name of every hold of a derivation entry.
func holdPrefix(entry string) string {
	return nameHash(entry) + holdSeparator
}

// holdName is the link that keeps output alive for the derivation entry:
// <sha256 of the entry's base name>-<sha256 of the output's base name>, 129
// bytes whatever the store names. The link's target names the output, which is
// how startup pruning checks it. Holds named any other way, such as the
// <output>@<entry> of an earlier development version, are not recognised and
// are pruned at startup.
func holdName(output, entry string) string {
	return holdPrefix(entry) + nameHash(output)
}

const holdSeparator = "-"

// hold retains output until the derivation entry leaves the queue.
//
// A <drv>^* entry is pushed from the outputs in the store: its realisations
// are read from them. The outputs are queued on their own as well and are
// released once uploaded, which can happen before the entry's push has
// succeeded, such as when the batch failed and was retried path by path. A
// garbage collection between the two would take the outputs and with them
// the realisations, and the entry would then be dropped as done.
func (r *gcRoots) hold(output, entry string) error {
	if err := r.registerAt(filepath.Join(r.holds, holdName(output, entry)), output); err != nil {
		return fmt.Errorf("holding output for derivation: %w", err)
	}

	return nil
}

// release drops the holds of a derivation entry.
func (r *gcRoots) release(entry string) error {
	files, err := os.ReadDir(r.holds)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("reading output holds: %w", err)
	}
	prefix := holdPrefix(entry)
	for _, file := range files {
		if !strings.HasPrefix(file.Name(), prefix) {
			continue
		}
		if err := os.Remove(filepath.Join(r.holds, file.Name())); err != nil && !errors.Is(err, os.ErrNotExist) {
			return fmt.Errorf("removing output hold: %w", err)
		}
	}

	return nil
}

func (r *gcRoots) remove(output string) error {
	if err := r.removeRoot(output); err != nil {
		return err
	}
	if _, isDrv := drvEntry(output); isDrv {
		return r.release(output)
	}

	return nil
}

func (r *gcRoots) removeRoot(output string) error {
	root := r.path(output)
	target, err := os.Readlink(root)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("checking completed root: %w", err)
	}
	if target != rootTarget(output) {
		return fmt.Errorf("unexpected completed root target: %q", target)
	}
	if err := os.Remove(root); err != nil {
		return fmt.Errorf("removing completed root: %w", err)
	}

	return nil
}

func (q *Queue) restoreRoots() error {
	r := q.roots
	if err := os.MkdirAll(r.directory, 0o700); err != nil {
		return fmt.Errorf("creating pending roots directory: %w", err)
	}
	info, err := os.Lstat(r.directory)
	if err != nil || !info.IsDir() {
		return fmt.Errorf("pending roots location must be a directory: %q", r.directory)
	}
	if err := os.Chmod(r.directory, 0o700); err != nil {
		return fmt.Errorf("protecting pending roots directory: %w", err)
	}
	if err := os.MkdirAll(r.holds, 0o700); err != nil {
		return fmt.Errorf("creating output holds directory: %w", err)
	}
	entries, err := os.ReadDir(r.directory)
	if err != nil {
		return fmt.Errorf("reading pending roots: %w", err)
	}
	count, err := q.Count()
	if err != nil {
		return err
	}
	paths, err := q.FetchBatch(count)
	if err != nil {
		return err
	}
	// Roots can predate their queue transaction or outlive a committed removal
	// after a crash. Requeue them rather than silently discard retained output.
	pending := make(map[string]struct{}, len(paths)+len(entries))
	for _, p := range paths {
		pending[p] = struct{}{}
	}
	for _, entry := range entries {
		p := "/nix/store/" + entry.Name()
		if err := validateEntry(p); err != nil {
			return err
		}
		target, err := os.Readlink(r.path(p))
		if err != nil || target != rootTarget(p) {
			return fmt.Errorf("unexpected persisted GC root: %q", r.path(p))
		}
		pending[p] = struct{}{}
	}
	for p := range pending {
		if err := validateEntry(p); err != nil {
			return err
		}
		if _, err := r.stat(rootTarget(p)); errors.Is(err, os.ErrNotExist) {
			// Explicitly handle outputs lost before the queue was upgraded, or
			// invalidated outside Nix. A permission/transient error is not loss.
			if err := q.remove([]string{p}); err != nil {
				return err
			}
			if err := r.remove(p); err != nil {
				return err
			}

			continue
		} else if err != nil {
			if _, isDrv := drvEntry(p); !isDrv {
				return fmt.Errorf("checking persisted output: %w", err)
			}
			// Not proof that the derivation is gone: leave it queued.
		}
		if err := r.register(p); err != nil {
			if _, isDrv := drvEntry(p); !isDrv {
				return err
			}
			// A derivation only adds its realisations. It was rooted when the
			// queue took it, and the worker drops it once it is really gone;
			// neither it nor Nix being unable to register it right now may
			// keep the outputs from being served and uploaded.
			slog.Warn("Cannot retain a queued derivation, keeping it unrooted", "entry", p, "error", err)
		}
		if err := q.enqueue([]string{p}); err != nil {
			return err
		}
	}

	return r.pruneHolds(pending)
}

// pruneHolds drops the holds of entries that are no longer queued, which an
// interrupted removal can leave behind.
func (r *gcRoots) pruneHolds(pending map[string]struct{}) error {
	files, err := os.ReadDir(r.holds)
	if err != nil {
		return fmt.Errorf("reading output holds: %w", err)
	}
	queued := make(map[string]struct{}, len(pending))
	for entry := range pending {
		if _, isDrv := drvEntry(entry); isDrv {
			queued[nameHash(entry)] = struct{}{}
		}
	}
	for _, file := range files {
		entry, output, found := strings.Cut(file.Name(), holdSeparator)
		if _, ok := queued[entry]; found && ok {
			if target, err := os.Readlink(filepath.Join(r.holds, file.Name())); err == nil &&
				validateOutputPath(target) == nil && nameHash(target) == output {
				continue
			}
		}
		if err := os.Remove(filepath.Join(r.holds, file.Name())); err != nil {
			return fmt.Errorf("removing stale output hold: %w", err)
		}
	}

	return nil
}
