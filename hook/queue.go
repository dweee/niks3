package hook

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"syscall"

	// Pure-Go SQLite driver (no CGO required).
	_ "modernc.org/sqlite"
)

// Queue wraps a SQLite database for persisting store paths that need uploading.
type Queue struct {
	db    *sql.DB
	mu    sync.Mutex
	owner *os.File
	path  string
	roots *gcRoots
}

// OpenQueue opens (or creates) the SQLite database at dbPath.
// Parent directories are created automatically. Only one owner may open a queue.
func OpenQueue(dbPath string) (*Queue, error) {
	return openQueue(dbPath)
}

func openQueue(dbPath string) (*Queue, error) {
	if err := os.MkdirAll(filepath.Dir(dbPath), 0o755); err != nil {
		return nil, fmt.Errorf("creating database directory: %w", err)
	}

	dbPath, err := filepath.Abs(dbPath)
	if err != nil {
		return nil, fmt.Errorf("resolving queue path: %w", err)
	}
	if resolved, err := filepath.EvalSymlinks(dbPath); err == nil {
		dbPath = resolved
	} else if !errors.Is(err, os.ErrNotExist) {
		return nil, fmt.Errorf("resolving queue path: %w", err)
	} else {
		parent, err := filepath.EvalSymlinks(filepath.Dir(dbPath))
		if err != nil {
			return nil, fmt.Errorf("resolving queue directory: %w", err)
		}
		dbPath = filepath.Join(parent, filepath.Base(dbPath))
	}
	owner, err := os.OpenFile(dbPath+".lock", os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, fmt.Errorf("opening queue owner lock: %w", err)
	}
	if err := syscall.Flock(int(owner.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		_ = owner.Close()

		return nil, fmt.Errorf("queue already owned: %w", err)
	}
	success := false
	defer func() {
		if !success {
			_ = owner.Close()
		}
	}()

	// Pragmas go in the DSN so they apply to every pooled connection; a one-off
	// ExecContext only configures the single connection serving that call,
	// leaving other connections without busy_timeout and failing with SQLITE_BUSY.
	dsn := "file:" + dbPath + "?_pragma=journal_mode(WAL)&_pragma=busy_timeout(5000)"

	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, fmt.Errorf("opening database: %w", err)
	}

	// Writers wait for the one connection in turn. With a pool SQLite polls
	// for the lock, and a writer that keeps losing fails with SQLITE_BUSY.
	db.SetMaxOpenConns(1)

	ctx := context.Background()

	// Create the queue table.
	if _, err := db.ExecContext(ctx, `
		CREATE TABLE IF NOT EXISTS upload_queue (
			store_path TEXT PRIMARY KEY,
			created_at DATETIME NOT NULL DEFAULT (datetime('now'))
		)
	`); err != nil {
		_ = db.Close()

		return nil, fmt.Errorf("creating table: %w", err)
	}

	q := &Queue{db: db, owner: owner, path: dbPath}
	success = true

	return q, nil
}

// Enqueue inserts store paths into the queue, silently ignoring duplicates.
func (q *Queue) Enqueue(paths []string) error {
	q.mu.Lock()
	defer q.mu.Unlock()
	if q.owner == nil {
		return errors.New("queue is closed")
	}

	paths = normalizeEntries(paths)

	if q.roots != nil {
		var err error
		if paths, err = q.rootEntries(paths); err != nil {
			return err
		}
	}

	return q.enqueue(paths)
}

// FetchBatch returns up to batchSize store paths from the head of the queue.
// rowid rather than created_at (second resolution) gives the strict order
// Retry relies on.
func (q *Queue) FetchBatch(batchSize int) ([]string, error) {
	rows, err := q.db.QueryContext(
		context.Background(),
		"SELECT store_path FROM upload_queue ORDER BY rowid LIMIT ?",
		batchSize,
	)
	if err != nil {
		return nil, fmt.Errorf("querying batch: %w", err)
	}

	defer func() { _ = rows.Close() }()

	var paths []string

	for rows.Next() {
		var p string
		if err := rows.Scan(&p); err != nil {
			return nil, fmt.Errorf("scanning row: %w", err)
		}

		paths = append(paths, p)
	}

	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterating rows: %w", err)
	}

	return paths, nil
}

// removeChunk stays well below SQLite's bound parameter limit (32766); the
// worker removes whole closures, which can be larger than that.
const removeChunk = 1000

// Remove deletes paths after confirmed publication or explicit invalid-path
// handling. Their roots remain until the database deletion has committed.
func (q *Queue) Remove(paths []string) error {
	q.mu.Lock()
	defer q.mu.Unlock()

	if q.roots != nil {
		// The worker passes whole uploaded closures, which include derivations
		// and sources. Enqueue rejects those, so they can never be queued or
		// rooted here; skip them rather than abandoning the whole removal, which
		// would leave every published output rooted and queued forever.
		outputs := paths[:0:0]
		for _, p := range paths {
			if validateEntry(p) == nil {
				outputs = append(outputs, p)
			}
		}
		paths = outputs
	}
	if err := q.remove(paths); err != nil {
		return err
	}
	if q.roots != nil {
		for _, p := range paths {
			if err := q.roots.remove(p); err != nil {
				// A leftover root is safe; restart recovery queues it again.
				return err
			}
		}
	}

	return nil
}

// Retry moves paths whose upload failed to the back of the queue so that one
// bad path cannot block the head. As a consequence everything already tried
// sorts behind everything untried.
func (q *Queue) Retry(paths []string) error {
	ctx := context.Background()

	tx, err := q.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin transaction: %w", err)
	}

	defer func() { _ = tx.Rollback() }()

	for _, p := range paths {
		if _, err := tx.ExecContext(ctx,
			"UPDATE upload_queue SET rowid = (SELECT MAX(rowid) FROM upload_queue) + 1 WHERE store_path = ?", p,
		); err != nil {
			return fmt.Errorf("requeueing path %q: %w", p, err)
		}
	}

	if err := tx.Commit(); err != nil {
		return fmt.Errorf("commit transaction: %w", err)
	}

	return nil
}

// Count returns the number of paths currently in the queue.
func (q *Queue) Count() (int, error) {
	var count int
	if err := q.db.QueryRowContext(context.Background(), "SELECT COUNT(*) FROM upload_queue").Scan(&count); err != nil {
		return 0, fmt.Errorf("counting queue: %w", err)
	}

	return count, nil
}

// Close closes the underlying database connection.
func (q *Queue) Close() error {
	q.mu.Lock()
	defer q.mu.Unlock()
	if q.owner != nil {
		defer func() { _ = q.owner.Close(); q.owner = nil }()
	}
	if err := q.db.Close(); err != nil {
		return fmt.Errorf("closing database: %w", err)
	}

	return nil
}

// rootEntries validates the entries, holds the outputs for their derivation
// entries and registers a root for each entry. It returns the entries that
// were rooted and are to be queued.
func (q *Queue) rootEntries(paths []string) ([]string, error) {
	for _, p := range paths {
		if err := validateEntry(p); err != nil {
			return nil, err
		}
	}
	// Hold the outputs for their derivation entries before anything is
	// registered in the queue: startup recovers the entry and the outputs
	// independently from their roots, so a hold created afterwards could be
	// missing for a recovered entry. Holds of entries that never reach the
	// queue are pruned at startup, and released below otherwise.
	q.holdOutputs(paths)
	queued := paths[:0:0]
	defer func() {
		for _, p := range paths {
			if _, isDrv := drvEntry(p); isDrv && !slices.Contains(queued, p) {
				// An entry that an earlier Enqueue queued or rooted is still
				// pending: its holds belong to that enqueue and stay until
				// the entry is pushed, even though this call failed to root it.
				if q.pending(p) {
					continue
				}
				if err := q.roots.release(p); err != nil {
					slog.Warn("Cannot release the holds of an entry that was not queued", "entry", p, "error", err)
				}
			}
		}
	}()
	for _, p := range paths {
		if err := q.roots.register(p); err != nil {
			if _, isDrv := drvEntry(p); isDrv {
				// The derivation only adds its realisations: it must not
				// cost the build's outputs their place in the queue.
				slog.Warn("Not queueing derivation outputs: cannot retain the derivation", "entry", p, "error", err)

				continue
			}
			// Keep any roots already created: startup recovery will enqueue
			// them even if this batch's database transaction never happens.
			return nil, err
		}
		queued = append(queued, p)
	}

	return queued, nil
}

// pending reports whether an entry is queued or has a root, in which case it
// will be pushed, or recovered at startup, and still needs its holds.
func (q *Queue) pending(entry string) bool {
	if _, err := os.Lstat(q.roots.path(entry)); err == nil {
		return true
	}
	var one int
	err := q.db.QueryRowContext(context.Background(),
		"SELECT 1 FROM upload_queue WHERE store_path = ?", entry).Scan(&one)

	// Unknown counts as pending: a hold that stays is pruned at startup, one
	// that is released cannot be brought back.
	return !errors.Is(err, sql.ErrNoRows)
}

// holdOutputs retains the outputs queued together with a derivation entry
// until the entry has been pushed (see gcRoots.hold). Enqueue calls it before
// it registers any root. The entry is optional, like its root: when an output cannot be held the entry stays queued and
// the build trace may be lost if the output is collected first, but nothing
// is held back from the outputs.
func (q *Queue) holdOutputs(paths []string) {
	for _, entry := range paths {
		if _, isDrv := drvEntry(entry); !isDrv {
			continue
		}
		for _, output := range paths {
			if _, isDrv := drvEntry(output); isDrv {
				continue
			}
			if err := q.roots.hold(output, entry); err != nil {
				slog.Warn("Not holding output for its derivation entry", "entry", entry, "output", output, "error", err)
			}
		}
	}
}

func (q *Queue) enqueue(paths []string) error {
	if len(paths) == 0 {
		return nil
	}

	ctx := context.Background()

	tx, err := q.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin transaction: %w", err)
	}

	defer func() { _ = tx.Rollback() }()

	stmt, err := tx.PrepareContext(ctx, "INSERT OR IGNORE INTO upload_queue (store_path) VALUES (?)")
	if err != nil {
		return fmt.Errorf("prepare statement: %w", err)
	}

	defer func() { _ = stmt.Close() }()

	for _, p := range paths {
		if _, err := stmt.ExecContext(ctx, p); err != nil {
			return fmt.Errorf("inserting path %q: %w", p, err)
		}
	}

	if err := tx.Commit(); err != nil {
		return fmt.Errorf("commit transaction: %w", err)
	}

	return nil
}

func (q *Queue) remove(paths []string) error {
	if len(paths) == 0 {
		return nil
	}

	ctx := context.Background()

	tx, err := q.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin transaction: %w", err)
	}

	defer func() { _ = tx.Rollback() }()

	for len(paths) > 0 {
		n := min(len(paths), removeChunk)
		chunk := paths[:n]
		paths = paths[n:]

		args := make([]any, n)
		for i, p := range chunk {
			args[i] = p
		}

		query := "DELETE FROM upload_queue WHERE store_path IN (?" + strings.Repeat(",?", n-1) + ")" //nolint:gosec // only "?" placeholders
		if _, err := tx.ExecContext(ctx, query, args...); err != nil {
			return fmt.Errorf("deleting paths: %w", err)
		}
	}

	if err := tx.Commit(); err != nil {
		return fmt.Errorf("commit transaction: %w", err)
	}

	return nil
}
