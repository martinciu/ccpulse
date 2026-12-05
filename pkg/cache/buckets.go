package cache

import (
	"context"
	"database/sql"
	"fmt"
	"log/slog"
	"time"
)

// BucketAlign snaps t down to the nearest multiple of dur in unix
// seconds and returns the result in UTC. It is the canonical helper for
// computing bucket-boundary times shared between cache and TUI; the
// cache also re-applies it defensively in subDayBuckets, the sub-day
// path of IOTokenBuckets and CostBuckets.
func BucketAlign(t time.Time, dur time.Duration) time.Time {
	s := int64(dur.Seconds())
	return time.Unix((t.Unix()/s)*s, 0).UTC()
}

// DayStartLocal returns local midnight of t's calendar day in time.Local.
// The returned value's Location() is time.Local — callers should treat it
// as a local-tz value, not UTC. Used by the 24h zoom path for from/to
// computation; sub-day zooms use the UTC-aligned BucketAlign above.
// On a day whose local midnight falls in a DST gap it returns the
// normalized time.Date result: the previous day's 23:00 west of UTC
// (America/Santiago), the gap's end east of UTC (Africa/Cairo);
// dailyBuckets uses localDayStart instead.
func DayStartLocal(t time.Time) time.Time {
	y, mo, d := t.In(time.Local).Date()
	return time.Date(y, mo, d, 0, 0, 0, 0, time.Local)
}

// localDayStart returns the first instant of civil date (y, m, d) in
// time.Local. That is local midnight on a normal day. When midnight falls
// in a DST gap, the day starts where the gap ends. East of UTC
// (Africa/Cairo) time.Date already normalizes the missing midnight forward
// to that instant on the same date. West of UTC (America/Santiago, Havana,
// Asuncion) it normalizes back onto the previous day's 23:00, so the
// result is the end of the zone period that normalized value sits in.
// (y, m, d) may be out of range and is normalized as time.Date does.
// When local midnight occurs twice (a 01:00 -> 00:00 fall-back east of
// UTC, e.g. Asia/Amman up to 2021), time.Date and therefore this function
// return the later 00:00, not the first instant; only historical days are
// affected (the last outside Antarctica in 2021).
func localDayStart(y int, m time.Month, d int) time.Time {
	t := time.Date(y, m, d, 0, 0, 0, 0, time.Local)
	wy, wm, wd := time.Date(y, m, d, 0, 0, 0, 0, time.UTC).Date()
	if gy, gm, gd := t.Date(); gy == wy && gm == wm && gd == wd {
		return t
	}
	_, end := t.ZoneBounds()
	return end
}

// TokenBucket is one time-bucketed total of token usage.
//
// For sub-day durations (15m/1h), BucketStart is in UTC. For the 24h
// zoom, BucketStart is in time.Local (the first instant of the local
// calendar day; see localDayStart). Callers rendering the value should not
// assume Location() == time.UTC.
type TokenBucket struct {
	BucketStart time.Time
	Tokens      int64
}

// IOTokenBuckets returns one TokenBucket per `dur` interval covering
// [from, to). Both bounds are snapped down to bucket boundaries before
// query (BucketAlign is idempotent, so callers may also pre-snap).
// Empty intervals are returned with Tokens == 0; output is ordered
// oldest-first, len = (to.Sub(from) / dur).
//
// The Tokens field is SUM(input_tokens + output_tokens) per bucket —
// matches Claude Code `/usage` Tokens-per-Day chart semantics. Cache
// reads and writes are deliberately excluded; use CostBuckets for the
// rate-weighted blend across all five columns. See issue #232 (revises
// the output-only choice made in #209).
func (c *Cache) IOTokenBuckets(ctx context.Context, dur time.Duration, from, to time.Time) ([]TokenBucket, error) {
	if dur == 24*time.Hour {
		return c.ioTokenBucketsDaily(ctx, from, to)
	}
	return subDayBuckets(ctx, c, "io",
		"SUM(input_tokens + output_tokens)", dur, from, to,
		func(s time.Time, v int64) TokenBucket {
			return TokenBucket{BucketStart: s, Tokens: v}
		})
}

// subDayBuckets aggregates messages into one bucket per `dur` interval
// covering [from, to). Both bounds are snapped down to bucket boundaries
// with BucketAlign first; an empty or inverted range after snapping returns
// nil, nil. aggExpr is a trusted compile-time SQL fragment — the bare
// SUM(...) expression — and is NEVER user input (the two call sites pass
// string literals), so the fmt.Sprintf into the query is safe. The helper
// wraps it in COALESCE(..., 0); that guard is defensive only, since every
// summed column is NOT NULL in schema.sql. build constructs a typed bucket
// from a bucket's start and the aggregated value.
//
// Empty intervals are zero-filled, so the output is oldest-first with
// len = to.Sub(from) / dur. BucketStart values are in UTC (from
// BucketAlign); the 24h zoom goes through dailyBuckets instead.
func subDayBuckets[V int64 | float64, T any](
	ctx context.Context,
	c *Cache, unit, aggExpr string,
	dur time.Duration, from, to time.Time,
	build func(start time.Time, v V) T,
) ([]T, error) {
	start := time.Now()
	from = BucketAlign(from, dur)
	to = BucketAlign(to, dur)
	if !to.After(from) {
		return nil, nil
	}
	bucketSecs := int64(dur.Seconds())
	fromStr := from.UTC().Format(tsFormat)
	toStr := to.UTC().Format(tsFormat)
	//nolint:gosec // G201: aggExpr is a controlled enum from internal call sites, not user input
	query := fmt.Sprintf(`
SELECT
  CAST(CAST(strftime('%%s', ts) AS INTEGER) / ? AS INTEGER) * ? AS bucket_epoch,
  COALESCE(%s, 0)
FROM messages
WHERE ts >= ? AND ts < ?
GROUP BY bucket_epoch
ORDER BY bucket_epoch ASC
`, aggExpr)
	rows, err := c.db.QueryContext(ctx, query, bucketSecs, bucketSecs, fromStr, toStr)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	totals := make(map[int64]V)
	for rows.Next() {
		var epoch int64
		var v V
		if err := rows.Scan(&epoch, &v); err != nil {
			return nil, err
		}
		totals[epoch] = v
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}

	n := int(to.Sub(from) / dur)
	out := make([]T, n)
	for i := range n {
		bs := from.Add(time.Duration(i) * dur)
		out[i] = build(bs, totals[bs.Unix()])
	}
	slog.Debug("cache.subDayBuckets",
		"unit", unit,
		"zoom", zoomLabel(dur),
		"dur_ms", time.Since(start).Milliseconds(),
		"buckets", n,
		"rows_aggregated", len(totals))
	return out, nil
}

// dailyBuckets aggregates messages into one bucket per local-tz calendar
// day in [from, to). aggExpr is a trusted compile-time SQL fragment — the
// bare SUM(...) expression — and is NEVER user input (the two call sites
// pass string literals), so the fmt.Sprintf into the query is safe. The
// helper wraps it in COALESCE(..., 0); that guard is defensive only, since
// every summed column is NOT NULL in schema.sql. build constructs a typed
// bucket from a day's first instant and the aggregated value.
//
// The range is the civil days [civil(from), civil(to)), each read from the
// raw argument in time.Local: the day containing `to` is excluded.
//
// The local_day(ts) call uses the Go-registered scalar function (see init()
// in cache.go) so day grouping honours time.Local on every platform. Iteration
// steps civil dates held as UTC-dated values, which have no DST, so each
// calendar day yields exactly one slot (23h spring-forward and 25h fall-back
// days included). Each slot's key comes from its civil date, and its
// BucketStart, like the SQL bounds, is the day's first instant via
// localDayStart: local midnight, or the end of the gap when midnight does not
// exist (America/Santiago, Havana, Atlantic/Azores; #547). A compounding
// d.AddDate(0, 0, 1) walk in time.Local is wrong there: it lands on the
// nonexistent midnight, is normalized to the previous day's 23:00, keeps that
// shifted wall clock and emits the day before the gap twice.
// Add(24*time.Hour) would drift by one hour across each transition.
//
// BucketStart values are in time.Local — callers must not assume UTC.
func dailyBuckets[V int64 | float64, T any](
	ctx context.Context,
	c *Cache, unit, aggExpr string,
	from, to time.Time,
	build func(start time.Time, v V) T,
) ([]T, error) {
	start := time.Now()
	fy, fm, fd := from.In(time.Local).Date()
	ty, tm, td := to.In(time.Local).Date()
	fromDay := time.Date(fy, fm, fd, 0, 0, 0, 0, time.UTC)
	toDay := time.Date(ty, tm, td, 0, 0, 0, 0, time.UTC)
	if !toDay.After(fromDay) {
		return nil, nil
	}
	fromStr := localDayStart(fy, fm, fd).UTC().Format(tsFormat)
	toStr := localDayStart(ty, tm, td).UTC().Format(tsFormat)
	//nolint:gosec // G201: aggExpr is a controlled enum from internal call sites, not user input
	query := fmt.Sprintf(`
SELECT
  local_day(ts) AS day,
  COALESCE(%s, 0)
FROM messages
WHERE ts >= ? AND ts < ?
GROUP BY day
ORDER BY day ASC
`, aggExpr)
	rows, err := c.db.QueryContext(ctx, query, fromStr, toStr)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	totals := make(map[string]V)
	for rows.Next() {
		var day string
		var v V
		if err := rows.Scan(&day, &v); err != nil {
			return nil, err
		}
		totals[day] = v
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}

	// UTC days are exactly 24h, so the capacity is the exact slot count.
	out := make([]T, 0, int(toDay.Sub(fromDay)/(24*time.Hour)))
	for day := fromDay; day.Before(toDay); day = day.AddDate(0, 0, 1) {
		key := day.Format("2006-01-02")
		y, m, d := day.Date()
		out = append(out, build(localDayStart(y, m, d), totals[key]))
	}
	slog.Debug("cache.dailyBuckets",
		"unit", unit,
		"zoom", "24h",
		"dur_ms", time.Since(start).Milliseconds(),
		"buckets", len(out),
		"rows_aggregated", len(totals))
	return out, nil
}

// ioTokenBucketsDaily returns one TokenBucket per local-tz calendar day in
// [from, to), aggregating SUM(input_tokens + output_tokens). dailyBuckets
// owns the defensive COALESCE. See dailyBuckets for the local-tz / DST /
// iteration rationale.
func (c *Cache) ioTokenBucketsDaily(ctx context.Context, from, to time.Time) ([]TokenBucket, error) {
	return dailyBuckets(ctx, c, "io",
		"SUM(input_tokens + output_tokens)", from, to,
		func(d time.Time, v int64) TokenBucket {
			return TokenBucket{BucketStart: d, Tokens: v}
		})
}

// CostBucket is one time-bucketed total of USD cost.
//
// For sub-day durations (15m/1h), BucketStart is in UTC. For the 24h
// zoom, BucketStart is in time.Local (the first instant of the local
// calendar day; see localDayStart). Callers rendering the value should not
// assume Location() == time.UTC.
type CostBucket struct {
	BucketStart time.Time
	Cost        float64
}

// CostBuckets returns one CostBucket per `dur` interval covering
// [from, to). It shares subDayBuckets / dailyBuckets with IOTokenBuckets
// and aggregates SUM(cost_usd_estimate). Messages with pricing_unknown=1
// contribute 0 to their bucket because cost_usd_estimate was stored as 0
// at ingest; no extra WHERE clause is needed.
func (c *Cache) CostBuckets(ctx context.Context, dur time.Duration, from, to time.Time) ([]CostBucket, error) {
	if dur == 24*time.Hour {
		return c.costBucketsDaily(ctx, from, to)
	}
	return subDayBuckets(ctx, c, "cost",
		"SUM(cost_usd_estimate)", dur, from, to,
		func(s time.Time, v float64) CostBucket {
			return CostBucket{BucketStart: s, Cost: v}
		})
}

// costBucketsDaily returns one CostBucket per local-tz calendar day in
// [from, to), aggregating SUM(cost_usd_estimate). See dailyBuckets for the
// local-tz / DST / iteration rationale.
func (c *Cache) costBucketsDaily(ctx context.Context, from, to time.Time) ([]CostBucket, error) {
	return dailyBuckets(ctx, c, "cost",
		"SUM(cost_usd_estimate)", from, to,
		func(d time.Time, v float64) CostBucket {
			return CostBucket{BucketStart: d, Cost: v}
		})
}

// zoomLabel returns the compact human label that matches pkg/tui's
// ZoomLevels labels ("15m", "1h", "24h") for the three known zoom
// durations. Falls back to time.Duration.String() (e.g. "5m0s") for
// any other value. Keeps the slog "zoom" field consistent across
// pkg/cache and pkg/tui so a single grep correlates all four perf
// timing sites.
func zoomLabel(d time.Duration) string {
	switch d {
	case 15 * time.Minute:
		return "15m"
	case time.Hour:
		return "1h"
	case 24 * time.Hour:
		return "24h"
	}
	return d.String()
}

// EarliestMessageTime returns the timestamp of the oldest row in
// messages. ok == false when the table is empty (a routine first-launch
// state, not an error). On non-empty caches the returned time is in UTC.
func (c *Cache) EarliestMessageTime(ctx context.Context) (time.Time, bool, error) {
	var s sql.NullString
	if err := c.db.QueryRowContext(ctx, `SELECT MIN(ts) FROM messages`).Scan(&s); err != nil {
		return time.Time{}, false, err
	}
	if !s.Valid {
		return time.Time{}, false, nil
	}
	t, err := time.Parse(tsFormat, s.String)
	if err != nil {
		return time.Time{}, false, fmt.Errorf("parse earliest ts %q: %w", s.String, err)
	}
	return t.UTC(), true, nil
}

// MessageSpan is the timestamp range and row count of the messages table.
// Earliest and Latest are UTC and equal on a single-row cache.
type MessageSpan struct {
	Earliest time.Time
	Latest   time.Time
	Count    int64
}

// MessageSpanOf reports the span of the messages table in one pass. ok == false
// when the table holds no rows (a routine first-launch state, not an error);
// Count is still meaningful then (zero) and the times are zero.
//
// Exists for `ccpulse doctor`, which otherwise has no way to see a data-quality
// problem: a single row carrying an implausible timestamp is invisible to
// integrity_check — the database file is structurally perfect — yet it sets the
// chart's entire x-axis, which is how one year-1 row made the TUI allocate past
// 10GB and never paint a frame (#527). MIN/MAX over the ts index is cheap, so
// doctor can afford to state the span outright rather than infer it.
func (c *Cache) MessageSpanOf(ctx context.Context) (MessageSpan, bool, error) {
	var lo, hi sql.NullString
	var span MessageSpan
	// MIN/MAX return NULL on an empty table, hence NullString rather than string.
	if err := c.db.QueryRowContext(ctx,
		`SELECT MIN(ts), MAX(ts), COUNT(*) FROM messages`).Scan(&lo, &hi, &span.Count); err != nil {
		return MessageSpan{}, false, fmt.Errorf("message span: %w", err)
	}
	if !lo.Valid || !hi.Valid {
		return MessageSpan{}, false, nil
	}
	earliest, err := time.Parse(tsFormat, lo.String)
	if err != nil {
		return MessageSpan{}, false, fmt.Errorf("parse earliest ts %q: %w", lo.String, err)
	}
	latest, err := time.Parse(tsFormat, hi.String)
	if err != nil {
		return MessageSpan{}, false, fmt.Errorf("parse latest ts %q: %w", hi.String, err)
	}
	span.Earliest, span.Latest = earliest.UTC(), latest.UTC()
	return span, true, nil
}
