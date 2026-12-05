// Package cache persists parsed messages and time-bucketed token aggregates in a local SQLite database (modernc.org/sqlite).
package cache

import (
	"context"
	"database/sql"
	"database/sql/driver"
	_ "embed"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"syscall"
	"time"

	"modernc.org/sqlite"
)

// tsFormat is the canonical layout for persisting and parsing
// messages.ts. Every reader/writer path that touches the ts column MUST
// use this const — format drift would silently misroute rows through
// local_day's parse, dropping counts into a phantom "" day bucket.
const tsFormat = "2006-01-02T15:04:05.000Z07:00"

// init registers a deterministic local_day(ts) SQL scalar function. It
// projects a tsFormat-encoded UTC timestamp string into the calendar
// day of time.Local and returns "YYYY-MM-DD" — used by the 24h zoom
// path to bucket messages by local-tz day.
//
// Why not SQLite's built-in `strftime('%Y-%m-%d', ts, 'localtime')`?
// modernc.org/sqlite's transpiled libc reads tzdata differently per
// platform. On Darwin, libc_darwin.go:Xlocaltime calls
// getLocalLocation() which honors Go's time.Local. On Linux, the musl
// transpilation routes through X__secs_to_zone, which reads tzdata
// via libc's frozen os.Environ() snapshot — completely bypassing Go's
// time.Local. Tests that mutate time.Local therefore work on Mac and
// silently fall back to UTC on Linux. This Go-side function reads
// time.Local at call time, behaving identically on both platforms.
//
// Deterministic flag contract: time.Local is treated as a
// process-lifetime constant outside tests. Tests that mutate it (see
// withTimeLocal in cache_test.go) open a fresh Cache per test, so
// SQLite's per-statement function-call dedupe never spans a mutation.
// Any future in-process tz mutation outside tests would surface as
// stale bucket grouping.
//
// Errors are returned (not silently mapped to "") so a future format
// drift between local_day and the writer at InsertMessages fails the
// SELECT loudly rather than silently undercounting the chart.
func init() {
	sqlite.MustRegisterDeterministicScalarFunction(
		"local_day",
		1,
		func(_ *sqlite.FunctionContext, args []driver.Value) (driver.Value, error) {
			ts, ok := args[0].(string)
			if !ok {
				return nil, fmt.Errorf("local_day: ts arg is %T, want string", args[0])
			}
			t, err := time.Parse(tsFormat, ts)
			if err != nil {
				return nil, fmt.Errorf("local_day: parse ts %q: %w", ts, err)
			}
			return t.In(time.Local).Format("2006-01-02"), nil
		},
	)
}

//go:embed schema.sql
var schemaSQL string

// SchemaVersion is the expected on-disk schema version; a mismatch triggers an auto-rebuild.
// v12 changes no schema text — the bump forces the rebuild that backfills
// per-model attempt rows from historic JSONL (issue #456).
// v13 likewise changes no schema text. It evicts rows that the parser will no
// longer produce: a transcript line with no usable timestamp used to be stored
// at Go's zero time, and because the chart spans earliest-message → now, one
// such row pinned the x-axis two millennia wide and made the TUI unbootable
// (#527). pkg/parse refuses those lines now, but a cache written by an older
// build still holds them, and `messages` is never pruned — so without this bump
// an affected user upgrades into a TUI that boots (the chart ceiling sees to
// that) yet stays permanently clamped to the horizon, burning ~1.4GB instead of
// ~200MB, with no way to clear it short of hand-editing SQLite.
const SchemaVersion = "13"

// normalizeResetsAtSQL flips legacy `0001-01-01T00:00:00Z` sentinels
// (written before issue #189 landed) to SQL NULL across every
// *_resets_at column. Runs on every Open; idempotent — re-running on a
// clean DB matches zero rows. Cheap: usage_samples holds <2000 rows
// over ccpulse's useful history.
const normalizeResetsAtSQL = `
UPDATE usage_samples SET five_hour_resets_at            = NULL WHERE five_hour_resets_at            = '0001-01-01T00:00:00Z';
UPDATE usage_samples SET seven_day_resets_at            = NULL WHERE seven_day_resets_at            = '0001-01-01T00:00:00Z';
UPDATE usage_samples SET seven_day_sonnet_resets_at     = NULL WHERE seven_day_sonnet_resets_at     = '0001-01-01T00:00:00Z';
UPDATE usage_samples SET seven_day_opus_resets_at       = NULL WHERE seven_day_opus_resets_at       = '0001-01-01T00:00:00Z';
UPDATE usage_samples SET seven_day_omelette_resets_at   = NULL WHERE seven_day_omelette_resets_at   = '0001-01-01T00:00:00Z';
UPDATE usage_samples SET seven_day_oauth_apps_resets_at = NULL WHERE seven_day_oauth_apps_resets_at = '0001-01-01T00:00:00Z';
UPDATE usage_samples SET seven_day_cowork_resets_at     = NULL WHERE seven_day_cowork_resets_at     = '0001-01-01T00:00:00Z';
UPDATE usage_samples SET tangelo_resets_at              = NULL WHERE tangelo_resets_at              = '0001-01-01T00:00:00Z';
UPDATE usage_samples SET iguana_necktie_resets_at       = NULL WHERE iguana_necktie_resets_at       = '0001-01-01T00:00:00Z';
UPDATE usage_samples SET omelette_promotional_resets_at = NULL WHERE omelette_promotional_resets_at = '0001-01-01T00:00:00Z';
`

// cachePragmas is appended to the DSN so modernc.org/sqlite applies them
// on every new pool connection, not just the first one. Issuing pragmas
// post-Open via db.Exec only configures whichever connection database/sql
// hands out; subsequent connections start with driver defaults, leaving
// readers and writers under the un-tuned busy_timeout=0 / synchronous=FULL.
// busy_timeout sorts first inside the driver so later pragmas can wait.
const cachePragmas = "_pragma=busy_timeout(5000)" +
	"&_pragma=journal_mode(wal)" +
	"&_pragma=synchronous(normal)" +
	"&_pragma=temp_store(memory)"

// Cache is the SQLite-backed store for message rows, file cursors, and usage samples.
type Cache struct {
	db *sql.DB
	// lockFile is the fd holding the cache flock. Must not be dup'd or passed
	// to a subprocess (would defeat OS-on-close release).
	lockFile *os.File
}

// errSchemaMismatch is the internal signal openDB returns when the
// on-disk schema_version differs from SchemaVersion. Callers that
// want auto-rebuild dispatch to LockedRebuild; callers that don't
// (LockedRebuild itself) treat it as a hard error since they just
// recreated the DB.
var errSchemaMismatch = errors.New("on-disk schema version mismatch")

// openDB opens the SQLite DB at path, applies the embedded schema,
// reads the schema_version row, and runs post-open normalization.
// Returns errSchemaMismatch if the on-disk version differs from
// SchemaVersion — caller decides how to handle it.
//
// openDB takes NO lock; the caller owns the flock policy.
func openDB(ctx context.Context, path string) (*sql.DB, error) {
	db, err := sql.Open("sqlite", path+"?"+cachePragmas)
	if err != nil {
		return nil, err
	}

	// Read the on-disk version BEFORE applying schemaSQL. A version mismatch
	// must dispatch to rebuild rather than apply the new schema over the old
	// tables: CREATE TABLE IF NOT EXISTS is a no-op on an existing table, so a
	// newly-added column never lands, and any new index referencing that column
	// (e.g. idx_messages_ts_repo_root in v8) would fail here with "no such
	// column" before the mismatch could be detected. A successful read of a
	// DIFFERENT version is the only "existing old DB" signal; a read error
	// (no meta table on a fresh/just-rebuilt file, or an empty meta row) falls
	// through to apply the idempotent schema.
	var version string
	if verr := db.QueryRowContext(ctx,
		`SELECT value FROM meta WHERE key = 'schema_version'`).Scan(&version); verr == nil &&
		version != SchemaVersion {
		db.Close()
		return nil, errSchemaMismatch
	}

	if _, err := db.ExecContext(ctx, schemaSQL); err != nil {
		db.Close()
		return nil, fmt.Errorf("apply schema: %w", err)
	}
	if _, err := db.ExecContext(ctx, `INSERT OR IGNORE INTO meta(key,value) VALUES('schema_version',?)`, SchemaVersion); err != nil {
		db.Close()
		return nil, err
	}
	if _, err := db.ExecContext(ctx, normalizeResetsAtSQL); err != nil {
		db.Close()
		return nil, fmt.Errorf("normalize legacy resets_at sentinels: %w", err)
	}
	return db, nil
}

// Open opens the cache at path and acquires LOCK_SH on path+".lock".
// Returns ErrLockHeld if another process holds LOCK_EX (i.e. a
// rebuild is in progress). On schema-version mismatch, Open releases
// its SH lock and dispatches to LockedRebuild; the cross-fd race
// during binary upgrades surfaces as ErrLockHeld for the loser.
//
// Cache.Close releases the lock fd.
func Open(ctx context.Context, path string) (*Cache, error) {
	lockFile, err := acquireCacheLock(path+".lock", syscall.LOCK_SH)
	if err != nil {
		return nil, err
	}
	db, err := openDB(ctx, path)
	if errors.Is(err, errSchemaMismatch) {
		// Release SH so LockedRebuild can take EX on a fresh fd
		// without contention from this process. LockedRebuild
		// performs the unlink itself.
		lockFile.Close()
		return LockedRebuild(ctx, path)
	}
	if err != nil {
		lockFile.Close()
		return nil, err
	}
	return &Cache{db: db, lockFile: lockFile}, nil
}

// NewFromDB wraps an already-open *sql.DB in a *Cache without re-running
// the schema apply / version check that Open does. Used by callers that
// receive the raw *sql.DB (e.g. status.Compute) and need Cache methods
// without re-opening the file.
func NewFromDB(db *sql.DB) *Cache {
	return &Cache{db: db}
}

// DB returns the underlying *sql.DB for callers that need direct query access.
func (c *Cache) DB() *sql.DB { return c.db }

// Close closes the underlying DB and releases the cache lock fd.
// Both operations run unconditionally; the DB close error is
// returned in preference to the lock release error (DB close is
// the more interesting failure mode in practice).
//
// Close is not safe for concurrent use; the caller must serialize.
func (c *Cache) Close() error {
	var dbErr error
	if c.db != nil {
		dbErr = c.db.Close()
	}
	var lockErr error
	if c.lockFile != nil {
		// flock release is implicit on close — no separate LOCK_UN needed.
		lockErr = c.lockFile.Close()
		c.lockFile = nil
	}
	if dbErr != nil {
		if lockErr != nil {
			slog.Warn("cache.lockReleaseFailed", "err", lockErr)
		}
		return dbErr
	}
	return lockErr
}

// removeWithSiblings deletes path plus its SQLite sidecar files
// (-wal, -shm, -journal). path must be the SQLite DB file path (not a
// directory and without a trailing separator); the sidecar names are
// formed by simple suffix concatenation. Missing files are not an
// error; any other removal failure is wrapped and returned without
// attempting later siblings.
//
// Unexported: LockedRebuild is the ONLY legal caller. Direct unlinks
// from outside pkg/cache risk the silent-corruption vector from
// issue #219.
func removeWithSiblings(path string) error {
	for _, suffix := range []string{"-wal", "-shm", "-journal", ""} {
		if err := os.Remove(path + suffix); err != nil && !errors.Is(err, os.ErrNotExist) {
			return fmt.Errorf("remove %s%s: %w", path, suffix, err)
		}
	}
	return nil
}

// IntegrityOK runs `PRAGMA integrity_check` and reports whether SQLite
// considers the database file healthy. Returns (false, nil) if SQLite
// reports a non-"ok" result. Returns a non-nil error on ctx cancellation
// or driver failure — callers should distinguish corrupt-DB (err == nil,
// ok == false) from cancellation (errors.Is(err, context.Canceled)).
func (c *Cache) IntegrityOK(ctx context.Context) (bool, error) {
	row := c.db.QueryRowContext(ctx, `PRAGMA integrity_check`)
	var s string
	if err := row.Scan(&s); err != nil {
		return false, err
	}
	return s == "ok", nil
}
