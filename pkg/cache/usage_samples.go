package cache

import (
	"context"
	"database/sql"
	"fmt"
	"log/slog"
	"sync"
	"sync/atomic"
	"time"

	"github.com/martinciu/ccpulse/pkg/anthro"
)

// usage_samples.source values. API rows carry every bucket the usage API
// returned plus usage_limits children; statusline rows (#568) carry only the
// 5h/7d columns, every other column NULL and no children. History readers
// select on the column with IS NOT NULL, so both sources feed the line chart
// and the 7d projection.
const (
	SampleSourceAPI        = "api"
	SampleSourceStatusline = "statusline"
)

// RecordUsageSample records an API-sourced sample; see RecordUsageSampleFrom.
func (c *Cache) RecordUsageSample(ctx context.Context, u anthro.Usage, when time.Time) error {
	return c.RecordUsageSampleFrom(ctx, u, when, SampleSourceAPI)
}

// RecordUsageSampleFrom inserts a row at when.UTC().Unix() with one column
// per anthro.Usage bucket, plus one usage_limits child row per entry of
// u.Limits, all in a single transaction, tagged with source (one of the
// SampleSource* constants). INSERT OR IGNORE: same-second collisions keep
// the first row — child inserts are gated on the parent insert landing, so
// parent and children can never mix samples. Statusline rows yield to API
// rows: when a statusline insert collides with an 'api' row it is retried at
// ts+1, ts+2, … up to statuslineMaxShift seconds forward, and an error is
// returned if all of those are taken (so the caller does not mark the
// reading recorded). A collision with another 'statusline' row means a
// racing process recorded the same reading, which is success. Nil buckets
// write NULL into both their pct and resets_at columns.
func (c *Cache) RecordUsageSampleFrom(ctx context.Context, u anthro.Usage, when time.Time, source string) error {
	if source != SampleSourceAPI && source != SampleSourceStatusline {
		return fmt.Errorf("record usage sample: unknown source %q", source)
	}
	ts := when.UTC().Unix()
	args := []any{ts, source}
	args = append(args, bucketArgs(u.FiveHour)...)
	args = append(args, bucketArgs(u.SevenDay)...)
	args = append(args, bucketArgs(u.SevenDaySonnet)...)
	args = append(args, bucketArgs(u.SevenDayOpus)...)
	args = append(args, bucketArgs(u.SevenDayOmelette)...)
	args = append(args, bucketArgs(u.SevenDayOauthApps)...)
	args = append(args, bucketArgs(u.SevenDayCowork)...)
	args = append(args, bucketArgs(u.Tangelo)...)
	args = append(args, bucketArgs(u.IguanaNecktie)...)
	args = append(args, bucketArgs(u.OmelettePromotional)...)
	args = append(args, extraUsageArgs(u.ExtraUsage)...)

	tx, err := c.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("record usage sample: begin tx: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	res, err := tx.ExecContext(ctx, insertUsageSampleSQL, args...)
	if err != nil {
		return fmt.Errorf("record usage sample: insert sample: %w", err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return fmt.Errorf("record usage sample: rows affected: %w", err)
	}
	if n == 0 && source == SampleSourceStatusline {
		newTs, landed, err := shiftStatuslineSample(ctx, tx, ts, args)
		if err != nil {
			return err
		}
		if !landed {
			// A racing process already recorded this same reading.
			return nil
		}
		ts, n = newTs, 1
	}
	if n == 1 {
		if err := insertLimits(ctx, tx, ts, u.Limits); err != nil {
			return err
		}
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("record usage sample: commit: %w", err)
	}
	return nil
}

func insertLimits(ctx context.Context, tx *sql.Tx, ts int64, limits []anthro.Limit) error {
	for _, l := range limits {
		if _, err := tx.ExecContext(ctx, insertUsageLimitSQL, limitArgs(ts, l)...); err != nil {
			return fmt.Errorf("record usage sample: insert limit: %w", err)
		}
	}
	return nil
}

// statuslineMaxShift is how many seconds forward a statusline sample may be
// moved past colliding API rows before the insert is given up on.
const statuslineMaxShift = 5

// shiftStatuslineSample handles a statusline insert whose parent row at ts
// was ignored. args are the insert arguments (args[0] is ts). Walking
// forward from ts, a statusline row at any second it reaches means the
// reading is already recorded — by a racing process, or by an earlier call
// that shifted it (a reading is re-offered when its mark fails) — so it
// returns landed=false. An API row moves the insert one second on, up to
// ts+statuslineMaxShift, and the ts that landed is returned. Running out of
// seconds is an error.
func shiftStatuslineSample(ctx context.Context, tx *sql.Tx, ts int64, args []any) (int64, bool, error) {
	shifted := append([]any(nil), args...)
	for d := int64(0); ; d++ {
		var existing string
		if err := tx.QueryRowContext(ctx, `SELECT source FROM usage_samples WHERE ts = ?`, ts+d).Scan(&existing); err != nil {
			return 0, false, fmt.Errorf("record usage sample: read colliding row: %w", err)
		}
		if existing == SampleSourceStatusline {
			return 0, false, nil
		}
		if d == statuslineMaxShift {
			return 0, false, fmt.Errorf("record usage sample: no free second within %ds of ts %d (api rows collide)", statuslineMaxShift, ts)
		}
		shifted[0] = ts + d + 1
		res, err := tx.ExecContext(ctx, insertUsageSampleSQL, shifted...)
		if err != nil {
			return 0, false, fmt.Errorf("record usage sample: insert shifted sample: %w", err)
		}
		n, err := res.RowsAffected()
		if err != nil {
			return 0, false, fmt.Errorf("record usage sample: rows affected: %w", err)
		}
		if n == 1 {
			return ts + d + 1, true, nil
		}
	}
}

const insertUsageSampleSQL = `INSERT OR IGNORE INTO usage_samples(
	ts, source,
	five_hour_pct, five_hour_resets_at,
	seven_day_pct, seven_day_resets_at,
	seven_day_sonnet_pct, seven_day_sonnet_resets_at,
	seven_day_opus_pct, seven_day_opus_resets_at,
	seven_day_omelette_pct, seven_day_omelette_resets_at,
	seven_day_oauth_apps_pct, seven_day_oauth_apps_resets_at,
	seven_day_cowork_pct, seven_day_cowork_resets_at,
	tangelo_pct, tangelo_resets_at,
	iguana_necktie_pct, iguana_necktie_resets_at,
	omelette_promotional_pct, omelette_promotional_resets_at,
	extra_usage_enabled, extra_usage_limit, extra_usage_used, extra_usage_pct, extra_usage_currency
) VALUES (
	?, ?,
	?, ?,
	?, ?,
	?, ?,
	?, ?,
	?, ?,
	?, ?,
	?, ?,
	?, ?,
	?, ?,
	?, ?,
	?, ?, ?, ?, ?
)`

func bucketArgs(b *anthro.Bucket) []any {
	if b == nil {
		return []any{nil, nil}
	}
	if b.ResetsAt == nil {
		return []any{b.Utilization, nil}
	}
	return []any{b.Utilization, b.ResetsAt.UTC().Format(time.RFC3339Nano)}
}

func extraUsageArgs(e *anthro.ExtraUsage) []any {
	if e == nil {
		return []any{nil, nil, nil, nil, nil}
	}
	var enabled any = 0
	if e.IsEnabled {
		enabled = 1
	}
	var pct any
	if e.Utilization != nil {
		pct = *e.Utilization
	}
	return []any{enabled, e.MonthlyLimit, e.UsedCredits, pct, e.Currency}
}

const insertUsageLimitSQL = `INSERT OR IGNORE INTO usage_limits(
	ts, kind, lim_group, percent, severity, resets_at, scope_model, scope_model_id, scope_surface, is_active
) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`

// limitArgs flattens one limits entry into insertUsageLimitSQL's argument
// list. Scope columns collapse to ” when absent so the composite primary
// key dedupes (SQLite treats NULLs in a PK as distinct). scope_surface
// stores the raw JSON of an unrecognized-shape surface; the observed
// literal null collapses to ” like an absent scope.
func limitArgs(ts int64, l anthro.Limit) []any {
	var resetsAt any
	if l.ResetsAt != nil {
		resetsAt = l.ResetsAt.UTC().Format(time.RFC3339Nano)
	}
	var scopeModel, scopeModelID, scopeSurface string
	if l.Scope != nil {
		scopeModel, scopeModelID = scopeModelFields(l.Scope.Model)
		if s := string(l.Scope.Surface); s != "" && s != "null" {
			scopeSurface = s
		}
	}
	active := 0
	if l.IsActive {
		active = 1
	}
	return []any{ts, l.Kind, l.Group, l.Percent, l.Severity, resetsAt, scopeModel, scopeModelID, scopeSurface, active}
}

// scopeModelFields flattens an optional ScopeModel's DisplayName/ID to
// limitArgs' NOT NULL ” convention for scope columns: nil model or nil
// field both collapse to "".
func scopeModelFields(m *anthro.ScopeModel) (displayName, id string) {
	if m == nil {
		return "", ""
	}
	if m.DisplayName != nil {
		displayName = *m.DisplayName
	}
	if m.ID != nil {
		id = *m.ID
	}
	return displayName, id
}

// PruneUsageSamples deletes rows with ts < cutoff.UTC().Unix() from
// usage_samples and their usage_limits children, in one transaction.
// Returns the number of parent (usage_samples) rows deleted.
func (c *Cache) PruneUsageSamples(ctx context.Context, cutoff time.Time) (int64, error) {
	cut := cutoff.UTC().Unix()
	tx, err := c.db.BeginTx(ctx, nil)
	if err != nil {
		return 0, fmt.Errorf("prune usage samples: begin tx: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	if _, err := tx.ExecContext(ctx, `DELETE FROM usage_limits WHERE ts < ?`, cut); err != nil {
		return 0, fmt.Errorf("prune usage limits: %w", err)
	}
	res, err := tx.ExecContext(ctx, `DELETE FROM usage_samples WHERE ts < ?`, cut)
	if err != nil {
		return 0, fmt.Errorf("prune usage samples: %w", err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return 0, fmt.Errorf("prune usage samples: rows affected: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return 0, fmt.Errorf("prune usage samples: commit: %w", err)
	}
	return n, nil
}

// SevenDaySample is a single usage_samples row projected to the columns
// needed by status.projectSevenDay. ResetsAt is normalized to minute
// precision (RFC3339, UTC) so sub-second jitter in the API response doesn't
// fragment otherwise-equal bucket boundaries; consumers treat it as an
// opaque equality key for bucket-membership filtering.
type SevenDaySample struct {
	At       time.Time
	Pct      float64
	ResetsAt string
}

// SevenDaySamplesSince returns ordered (At, Pct, ResetsAt) tuples for
// usage_samples rows where ts >= since.UTC().Unix() and seven_day_pct
// IS NOT NULL, oldest-first. Used by status.Compute to derive the
// trailing-window slope for the 7d projection.
//
// On any SQL error the caller should fall back to the linear projection.
func (c *Cache) SevenDaySamplesSince(ctx context.Context, since time.Time) ([]SevenDaySample, error) {
	rows, err := c.db.QueryContext(ctx, `
SELECT ts, seven_day_pct, seven_day_resets_at
FROM usage_samples
WHERE ts >= ? AND seven_day_pct IS NOT NULL
ORDER BY ts ASC`, since.UTC().Unix())
	if err != nil {
		return nil, fmt.Errorf("query usage_samples: %w", err)
	}
	defer rows.Close()

	var out []SevenDaySample
	for rows.Next() {
		var (
			ts       int64
			pct      float64
			resetsAt sql.NullString
		)
		if err := rows.Scan(&ts, &pct, &resetsAt); err != nil {
			return nil, fmt.Errorf("scan usage_samples row: %w", err)
		}
		if !resetsAt.Valid {
			// Upstream Anthropic glitch: 7d bucket has a real pct but
			// resets_at came back null. Filter so projection slope math
			// doesn't ingest a bogus bucket boundary.
			warnOnceNullResets("seven_day_resets_at")
			continue
		}
		// Normalize ResetsAt to minute precision so jitter in the API response
		// doesn't create spurious distinct bucket IDs. Truncate(second) failed
		// when jitter straddled a whole-second boundary (08:59:59.9 vs
		// 09:00:00.1 truncate to distinct seconds); Round(minute) merges them,
		// and 7d resets are calendar-aligned so genuine resets never fall
		// <30s apart. See issue #395.
		normalizedResetsAt := resetsAt.String
		if t, err := time.Parse(time.RFC3339Nano, resetsAt.String); err == nil {
			normalizedResetsAt = t.UTC().Round(time.Minute).Format(time.RFC3339)
		}
		out = append(out, SevenDaySample{
			At:       time.Unix(ts, 0).UTC(),
			Pct:      pct,
			ResetsAt: normalizedResetsAt,
		})
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate usage_samples rows: %w", err)
	}
	return out, nil
}

// UtilizationPoint is a single usage_samples row projected to a timestamp
// and a utilization percentage. Used by the TUI remaining-quota line chart.
type UtilizationPoint struct {
	At  time.Time
	Pct float64
}

// utilizationPolicy is the read-time policy for one (pct, resets_at)
// pair: which resets_at column to inspect, and whether NULL resets_at
// rows should be filtered out (true for calendar-aligned 7d buckets
// where NULL is an Anthropic-side glitch; false for the 5h rolling
// window where NULL means "idle" and pct=0 is truthful).
type utilizationPolicy struct {
	resetsAtCol     string
	filterNullReset bool
}

// utilizationColumns is the allowlist + per-column policy that
// UtilizationSince consults. Prevents SQL injection — the pct column
// name is interpolated into the query string (not parameterisable in
// SQLite), and the resets_at column name comes from the policy.
var utilizationColumns = map[string]utilizationPolicy{
	"five_hour_pct": {"five_hour_resets_at", false},
	"seven_day_pct": {"seven_day_resets_at", true},
}

// UtilizationSince returns timestamped utilization percentages from
// usage_samples for the given column, oldest-first. Rows where the
// column IS NULL are skipped. column must be in the allowlist.
//
// Per-column null-resets_at policy: 5h rows with NULL resets_at are
// kept (idle window — pct=0 is truthful); 7d rows with NULL resets_at
// are filtered + emit the once-per-process WARN (calendar-bucket
// glitch). See issue #189.
func (c *Cache) UtilizationSince(ctx context.Context, column string, since time.Time) ([]UtilizationPoint, error) {
	policy, ok := utilizationColumns[column]
	if !ok {
		return nil, fmt.Errorf("invalid utilization column: %q", column)
	}
	rows, err := c.db.QueryContext(ctx,
		fmt.Sprintf(`SELECT ts, %s, %s FROM usage_samples WHERE ts >= ? AND %s IS NOT NULL ORDER BY ts ASC`,
			column, policy.resetsAtCol, column),
		since.UTC().Unix(),
	)
	if err != nil {
		return nil, fmt.Errorf("query usage_samples: %w", err)
	}
	defer rows.Close()

	var out []UtilizationPoint
	for rows.Next() {
		var ts int64
		var pct float64
		var resetsAt sql.NullString
		if err := rows.Scan(&ts, &pct, &resetsAt); err != nil {
			return nil, fmt.Errorf("scan usage_samples row: %w", err)
		}
		if policy.filterNullReset && !resetsAt.Valid {
			warnOnceNullResets(policy.resetsAtCol)
			continue
		}
		out = append(out, UtilizationPoint{
			At:  time.Unix(ts, 0).UTC(),
			Pct: pct,
		})
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate usage_samples rows: %w", err)
	}
	return out, nil
}

// nullResetsWarned tracks which column names have already produced a
// once-per-process WARN from warnOnceNullResets. Keyed by column name
// string → *atomic.Bool; LoadOrStore + Swap give a lock-free
// "log the first call per key" gate.
var nullResetsWarned sync.Map

// warnOnceNullResets emits a single WARN line per (column, process
// lifetime) when the read layer filters a usage_samples row whose
// *_resets_at value is NULL. Used by the 7d-glitch filter in
// SevenDaySamplesSince and the per-column policy in UtilizationSince
// (see issue #189). At most three keys are expected today
// (seven_day_resets_at, seven_day_sonnet_resets_at,
// seven_day_opus_resets_at); 5h null-resets rows are kept (idle window
// is legitimate) and don't trigger this.
func warnOnceNullResets(column string) {
	flag, _ := nullResetsWarned.LoadOrStore(column, &atomic.Bool{})
	b, ok := flag.(*atomic.Bool)
	if ok && !b.Swap(true) {
		slog.Warn("cache.UtilizationSince: filtered row with null resets_at",
			"column", column,
			"advisory", "treating as upstream glitch; see issue #189")
	}
}

// resetNullResetsWarnedForTest clears the once-per-column flag map.
// Test-only: production code never calls this. Exported via lowercase
// name within the package so tests in the same package can reset state
// between cases.
func resetNullResetsWarnedForTest() {
	nullResetsWarned.Range(func(k, _ any) bool {
		nullResetsWarned.Delete(k)
		return true
	})
}
