package cache

import (
	"context"
	"database/sql"
	"errors"
	"fmt"

	"github.com/martinciu/ccpulse/pkg/parse"
	"github.com/martinciu/ccpulse/pkg/pricing"
)

// sqlExecutor is the subset of *sql.DB / *sql.Tx used by the row-insert and
// file-cursor helpers, so each can run either standalone (auto-commit on
// *sql.DB) or inside a shared transaction (*sql.Tx).
type sqlExecutor interface {
	PrepareContext(ctx context.Context, query string) (*sql.Stmt, error)
	ExecContext(ctx context.Context, query string, args ...any) (sql.Result, error)
}

// insertMessagesTx upserts msgs using q (a *sql.DB or an in-flight *sql.Tx).
// It performs no transaction control of its own; the caller owns begin/commit.
func insertMessagesTx(ctx context.Context, q sqlExecutor, msgs []parse.Message, hist pricing.History) error {
	stmt, err := q.PrepareContext(ctx, `
INSERT INTO messages
(session_id, message_id, project_slug, ts, role, model,
 input_tokens, output_tokens, cache_read_tokens,
 cache_write_5m_tokens, cache_write_1h_tokens,
 cost_usd_estimate, pricing_version, pricing_unknown,
 is_subagent, parent_session_id, cwd, git_branch, repo_root,
 effort, iterations_json)
VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)
ON CONFLICT(session_id, message_id) DO UPDATE SET
  ts                    = min(excluded.ts, ts),
  input_tokens          = max(excluded.input_tokens, input_tokens),
  output_tokens         = max(excluded.output_tokens, output_tokens),
  cache_read_tokens     = max(excluded.cache_read_tokens, cache_read_tokens),
  cache_write_5m_tokens = max(excluded.cache_write_5m_tokens, cache_write_5m_tokens),
  cache_write_1h_tokens = max(excluded.cache_write_1h_tokens, cache_write_1h_tokens),
  cost_usd_estimate     = max(excluded.cost_usd_estimate, cost_usd_estimate),
  effort                = CASE WHEN excluded.effort <> '' THEN excluded.effort ELSE effort END,
  iterations_json       = coalesce(excluded.iterations_json, iterations_json)`)
	if err != nil {
		return fmt.Errorf("insert messages: prepare: %w", err)
	}
	defer stmt.Close()

	for _, m := range msgs {
		cost, version, unknown := hist.CostFor(m)
		unk := 0
		if unknown {
			unk = 1
		}
		sub := 0
		if m.IsSubagent {
			sub = 1
		}
		tsStr := m.Timestamp.UTC().Format(tsFormat)
		msgID := m.MessageID
		if msgID == "" {
			msgID = "synthetic:" + tsStr
		}
		// "" means absent-or-redundant; store NULL so downstream #455 work
		// can filter informative rows with IS NOT NULL.
		var iterJSON any
		if m.IterationsJSON != "" {
			iterJSON = m.IterationsJSON
		}
		if _, err := stmt.ExecContext(ctx,
			m.SessionID, msgID, m.ProjectSlug, tsStr,
			m.Role, m.Model,
			m.InputTokens, m.OutputTokens, m.CacheReadTokens,
			m.CacheWrite5mTokens, m.CacheWrite1hTokens,
			cost, version, unk, sub, m.ParentSessionID, m.Cwd, m.GitBranch, m.RepoRoot,
			m.Effort, iterJSON,
		); err != nil {
			return fmt.Errorf("insert messages: exec: %w", err)
		}
	}
	return nil
}

// recordFileTx upserts the byte-offset cursor for path using q (a *sql.DB or an
// in-flight *sql.Tx). No transaction control of its own.
func recordFileTx(ctx context.Context, q sqlExecutor, path string, mtimeNs, offset, lastLine int64) error {
	if _, err := q.ExecContext(ctx, `
INSERT INTO files(path, mtime_ns, last_offset_bytes, last_line)
VALUES (?, ?, ?, ?)
ON CONFLICT(path) DO UPDATE SET
  mtime_ns = excluded.mtime_ns,
  last_offset_bytes = excluded.last_offset_bytes,
  last_line = excluded.last_line
`, path, mtimeNs, offset, lastLine); err != nil {
		return fmt.Errorf("record file: %w", err)
	}
	return nil
}

// InsertMessages upserts parsed messages into the messages table, collapsing
// the multiple content-block lines of one logical assistant turn into a single
// row keyed by (session_id, message_id). Lines without a message.id fall back
// to a synthetic "synthetic:<ts>" key, preserving the legacy (session_id, ts)
// identity. The "synthetic:" prefix is RESERVED: real message.id values must
// not begin with it. On conflict it keeps the MAX of every cumulative usage
// column (the per-line usage repeats the message total, so MAX == the final
// total and is robust to streaming partial lines) and the MIN of ts (turn start).
func (c *Cache) InsertMessages(ctx context.Context, msgs []parse.Message, hist pricing.History) error {
	tx, err := c.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("insert messages: begin tx: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	if err := insertMessagesTx(ctx, tx, msgs, hist); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("insert messages: commit: %w", err)
	}
	return nil
}

// RecordFile upserts the byte-offset cursor and mtime for path into the files table.
func (c *Cache) RecordFile(ctx context.Context, path string, mtimeNs, offset, lastLine int64) error {
	return recordFileTx(ctx, c.db, path, mtimeNs, offset, lastLine)
}

// InsertMessagesAndRecordFile upserts msgs and advances the file cursor for
// path inside a single transaction: either both land or neither does. This
// closes the window where a crash between two separate commits would persist
// rows without advancing the cursor (forcing a redundant re-parse next run),
// and the synthetic-key edge where two content-block lines sharing a timestamp
// collapse on re-parse. msgs may be empty, in which case only the cursor is
// advanced — still transactionally.
func (c *Cache) InsertMessagesAndRecordFile(
	ctx context.Context,
	msgs []parse.Message, hist pricing.History,
	path string, mtimeNs, offset, lastLine int64,
) error {
	tx, err := c.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("ingest file: begin tx: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	if len(msgs) > 0 {
		if err := insertMessagesTx(ctx, tx, msgs, hist); err != nil {
			return err
		}
	}
	if err := recordFileTx(ctx, tx, path, mtimeNs, offset, lastLine); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("ingest file: commit: %w", err)
	}
	return nil
}

// GetFile looks up the stored byte-offset cursor for path; found is false when the file has not been indexed yet.
func (c *Cache) GetFile(ctx context.Context, path string) (mtime, offset, line int64, found bool, err error) {
	row := c.db.QueryRowContext(ctx, `SELECT mtime_ns, last_offset_bytes, last_line FROM files WHERE path = ?`, path)
	err = row.Scan(&mtime, &offset, &line)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, 0, 0, false, nil
	}
	if err != nil {
		return 0, 0, 0, false, err
	}
	return mtime, offset, line, true, nil
}

// AllFileOffsets returns path → last_offset_bytes for every recorded
// file in one query. Lets enumerators decide which files need
// processing without O(N) GetFile round-trips. Returns an empty
// (non-nil) map when the table is empty. A missing key is the
// caller's signal that the file is unrecorded — semantically
// equivalent to GetFile's found=false path.
func (c *Cache) AllFileOffsets(ctx context.Context) (map[string]int64, error) {
	rows, err := c.db.QueryContext(ctx, `SELECT path, last_offset_bytes FROM files`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	out := make(map[string]int64)
	for rows.Next() {
		var path string
		var offset int64
		if err := rows.Scan(&path, &offset); err != nil {
			return nil, err
		}
		out[path] = offset
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return out, nil
}
