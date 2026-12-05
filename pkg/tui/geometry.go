package tui

import (
	"math"
	"time"
)

// ZoomLevel maps a human label to a bucket duration and visual layout
// parameters. The chart's horizontal extent is no longer per-zoom — it
// spans from the earliest cached message to "now" at every zoom (see
// issue #53), bounded by maxChartColumns so one far-past row cannot size
// the canvas without limit (#527).
//
// BarWidth is the column count each bar occupies. BarGap is the empty
// column count between adjacent bars (no trailing gap after the last
// bar). The X-axis label slot is BarWidth cols, positioned over the
// bar itself (gaps stay blank). Tuning either is a single edit in
// ZoomLevels.
type ZoomLevel struct {
	Label    string
	Duration time.Duration
	BarWidth int
	BarGap   int
	// ScrollStep is the per-keypress scroll distance in BUCKETS for ←/→.
	// 1 at 24h (one day per press); 3 at the finer zooms.
	ScrollStep int
}

// CanvasWidth returns the total column count to render n bars at this
// zoom: n*BarWidth + (n-1)*BarGap. Returns 0 for n<=0. Shared by
// buildChart's caller (model.refreshChart) and the spring-frame path.
//
// BarWidth is clamped to ≥1 and BarGap to ≥0 so degenerate ZoomLevels
// values (typos, future tuning slips) can't produce a negative or
// stride-zero layout downstream — see stride() for the matching
// per-bar invariant used by renderXLabels, model.visibleBuckets,
// and model.setX.
func (z ZoomLevel) CanvasWidth(n int) int {
	if n <= 0 {
		return 0
	}
	return n*max(z.BarWidth, 1) + (n-1)*max(z.BarGap, 0)
}

// stride returns the per-bar column distance: BarWidth + BarGap with
// both terms defensively clamped (BarWidth≥1, BarGap≥0) so callers
// can divide by stride without a panic. Bar i starts at column
// i*stride; the bar itself occupies cols [i*stride, i*stride+BarWidth).
//
// Single source of truth for the per-bar invariant: any in-package
// site that converts bucket-index → column count routes through this.
// Renaming/removing this helper without updating all callers risks
// re-introducing the integer-divide panic class.
func (z ZoomLevel) stride() int {
	return max(z.BarWidth, 1) + max(z.BarGap, 0)
}

// columnToTime maps a viewport column to the wall-clock time at that
// column within the canvas's [from, to) range. Used pre-rebuild to
// snapshot the anchor; the (truncating) inverse is timeToColumn.
//
// Uses integer-second arithmetic with ceiling division so the round trip
// columnToTime(col) -> timeToColumn(t) returns col exactly for every col
// (#573). snapshotAnchor/restoreAnchor depend on that: an off-by-one at a
// bucket-start column restores the previous bucket. Round-to-nearest
// held only for columns whose fractional offset rounded up, roughly half
// of them at 24h zoom, where canvasW = 12N-2 makes span*col/canvasW
// non-integral.
//
// Defensive: canvasW<=0 or to<=from collapse to the canvas origin so
// callers can use the result without nil checks. col is clamped to
// [0, canvasW] so out-of-range scroll state never escapes the helper.
func columnToTime(col, canvasW int, from, to time.Time) time.Time {
	if canvasW <= 0 || !to.After(from) {
		return from
	}
	if col <= 0 {
		return from
	}
	if col >= canvasW {
		return to
	}
	spanSec := int64(to.Sub(from) / time.Second)
	if spanSec <= 0 {
		return from
	}
	// Ceiling: (a + b - 1) / b. With offSec = ceil(span*col/cw),
	// span*col <= offSec*cw < span*col + cw, so timeToColumn's
	// floor(offSec*cw/span) == col whenever cw <= span (canvas columns vs
	// span seconds), which every real canvas satisfies by orders of
	// magnitude.
	cw := int64(canvasW)
	offSec := (spanSec*int64(col) + cw - 1) / cw
	return from.Add(time.Duration(offSec) * time.Second)
}

// timeToColumn maps a wall-clock time back to a viewport column in
// the canvas's [from, to) range. Used post-rebuild to restore the
// anchor; the inverse of columnToTime.
//
// Truncates (floor) rather than rounding so a mid-bucket wall-clock
// returns the column at the start of the bucket containing it. This
// matches the existing bar-mode semantics where BucketAlign(t, dur)
// snaps an anchor DOWN to the bucket it lives in (e.g., 09:45 at 1h
// zoom resolves to the 09:00 bucket, not the 10:00 one).
//
// Defensive: same clamping contract as columnToTime — out-of-range t
// snaps to the canvas edges; degenerate canvas returns 0.
func timeToColumn(t time.Time, canvasW int, from, to time.Time) int {
	if canvasW <= 0 || !to.After(from) {
		return 0
	}
	if !t.After(from) {
		return 0
	}
	if !t.Before(to) {
		return canvasW
	}
	spanSec := int64(to.Sub(from) / time.Second)
	if spanSec <= 0 {
		return 0
	}
	elapsedSec := int64(t.Sub(from) / time.Second)
	col := int(elapsedSec * int64(canvasW) / spanSec)
	if col < 0 {
		return 0
	}
	if col > canvasW {
		return canvasW
	}
	return col
}

// bucketCountInRange counts the bucket slots covering [from, to) at the
// given zoom duration:
//   - For sub-day durations, the count is int(to.Sub(from) / dur), matching
//     cache.IOTokenBuckets / cache.CostBuckets.
//   - For 24h, the count is the number of local-tz (from.Location())
//     calendar days in the range: k >= 0 with from.AddDate(0, 0, k).Before(to),
//     DST-correct and O(1) via dayBucketCount. For local-midnight bounds on
//     days that have a midnight it equals len of the cache's 24h slice, gap
//     days strictly inside included (America/Santiago, Havana,
//     Atlantic/Azores; #547). Callers only size the canvas and the
//     underfilled threshold with it, never index a cache slice.
//
// Returns 0 for empty or reversed ranges.
func bucketCountInRange(from, to time.Time, dur time.Duration) int {
	if !to.After(from) {
		return 0
	}
	if dur == 24*time.Hour {
		return dayBucketCount(from, to)
	}
	return int(to.Sub(from) / dur)
}

// dayBucketCount returns the number of k >= 0 with
// from.AddDate(0, 0, k).Before(to) in O(1) (#542; the day-by-day walk it
// replaces ran on every line-mode scroll keypress since #528).
//
// The civil (Y/M/D) day difference, both ends read in from.Location(), is
// within a step or two of the answer: the error comes only from the two
// ends' time of day and at most one DST shift. Two short correction loops,
// bounded by that error and never by the span, settle the exact boundary.
//
// Each from.AddDate(0, 0, k) is computed fresh from `from`. The old walk
// compounded t = t.AddDate(0, 0, 1), so after crossing a DST gap it kept the
// shifted wall clock and could over-count by one; that drift is deliberately
// not reproduced (TestDayBucketCount_PropertySweep tallies where it differs).
func dayBucketCount(from, to time.Time) int {
	loc := from.Location()
	toInLoc := to.In(loc)

	fy, fm, fd := from.Date()
	ty, tm, td := toInLoc.Date()
	// Pure calendar-date distance (Y/M/D only, via UTC dates so DST offsets
	// never enter the subtraction) — an O(1) estimate of the answer.
	fromCivil := time.Date(fy, fm, fd, 0, 0, 0, 0, time.UTC)
	toCivil := time.Date(ty, tm, td, 0, 0, 0, 0, time.UTC)
	n := max(int(toCivil.Sub(fromCivil)/(24*time.Hour)), 0)

	// from.AddDate(0,0,k).Before(to) is monotone non-increasing in k (true,
	// true, ..., true, false, false, ...), so walking the estimate to the
	// true/false boundary always converges — and converges in O(1) steps
	// because the estimate's error is bounded by the from/to time-of-day
	// gap plus at most one DST shift, not by n itself.
	for n > 0 && !from.AddDate(0, 0, n-1).Before(to) {
		n--
	}
	for from.AddDate(0, 0, n).Before(to) {
		n++
	}
	return n
}

// paddedFrom returns `to` walked left by n buckets at the given zoom — the
// bucket-aligned start such that [paddedFrom, to) spans n buckets. refreshChart
// uses it to guarantee the chart window is at least as wide as the viewport so
// sparse data renders flush-right with a full-width x-axis (#300). The 24h zoom
// walks back whole local-tz days (DST-correct via AddDate); sub-day zooms
// subtract n*Duration. Returns `to` unchanged for n<=0.
func paddedFrom(to time.Time, zoom ZoomLevel, n int) time.Time {
	if n <= 0 {
		return to
	}
	if zoom.Duration == 24*time.Hour {
		return to.AddDate(0, 0, -n)
	}
	return to.Add(-time.Duration(n) * zoom.Duration)
}

// maxChartColumns caps the width, in rendered canvas COLUMNS, that refreshChart
// will lay out for one chart — regardless of how far back the cache's earliest
// timestamp claims to be.
//
// The chart's horizontal extent is set by DATA, not by the viewport: it spans
// earliest-message → now at every zoom (#53). That makes the LOGICAL canvas
// width a function of the single oldest row, and cache.IOTokenBuckets /
// CostBuckets zero-FILL one bucket per interval across the whole range behind
// it. One row stamped with Go's zero time put the 1h zoom at ~17.7M buckets
// and the 15m zoom at ~71M, so the TUI could not paint a first frame before
// exhausting memory (#527) — unclamped it passed 10.6GB and was still climbing.
//
// pkg/parse now rejects the zero-timestamp row at the door, so this is the
// backstop for every OTHER route a far-past timestamp can take into the cache:
// clock skew, a restored or hand-written transcript, a future parser gap.
//
// The ceiling counts COLUMNS, not buckets, because those differ by an order of
// magnitude across zooms: 15m and 1h draw 1 column per bucket, but 24h draws
// BarWidth 10 plus BarGap 2 — 12 columns per bucket — so a bucket-denominated
// cap would let the 24h axis run twelve times wider than the others. Columns
// are what the per-refresh work below is proportional to, so columns are what
// the ceiling counts.
//
// Since #528 no view builds a canvas wider than the viewport, so the cost this
// ceiling was originally sized around — the usage line chart at ~70KB resident
// per column — is gone. In the usage view the dense bucket arrays are not a
// factor either: loadRemainingSeries returns raw UtilizationPoints and never
// calls IOTokenBuckets / CostBuckets. What is left is essentially ONE term, the
// full-canvas x-label row (renderXLabels + synthLabelStarts): refreshChart
// builds it once per refresh, and every windowed render then ansi.Cuts it, so
// the ceiling is felt per scroll keypress and per animation frame as well.
// Isolated, that row costs 2.4ms / 1.7MB at 50,000 columns and 5.1ms / 3.5MB at
// 105,120 — and with it reused rather than rebuilt, refresh cost stops growing
// with width almost entirely (+0.4% B/op from 20,000 to 50,000). Windowing it
// is therefore the one change that would let this ceiling rise.
//
// Measured on a 3-year seeded cache (67,299 messages over 1,095 days), usage
// view @ 15m, Apple M1 Max. RSS is at boot → after scrolling, zooming and
// cycling all three views, three runs each; refresh is
// BenchmarkRefreshChartRemaining at that width, benchstat median of 10:
//
//	 20,000 columns   47-48MB -> 63-67MB   refresh  4.9ms   5.5MiB/op
//	 50,000 columns   48MB    -> 64MB      refresh  7.2ms   6.5MiB/op
//	105,120 columns   48MB    -> 64-66MB   refresh 12.8ms   8.2MiB/op
//
// Chosen as the largest candidate within a 400MB steady-RSS / 10ms-per-refresh
// budget, that budget being read on the machine above — a slower one scales
// these times up, so treat 50,000 as the ceiling for a fast laptop rather than
// a universal constant. Memory no longer separates the candidates at all;
// refresh time does,
// because a refresh runs on every watcher event and every now-tick. 105,120
// (three years of 15m columns) breaks that budget by ~28%. Roughly 3ms of its
// 12.8ms comes from the benchmark's one-message-per-column table rather than
// from the canvas width — over a two-row table the width alone costs 9.8ms,
// which would squeak under the line — but D5's rule is stated on
// BenchmarkRefreshChartRemaining, and a three-year cache really is that full.
// Subtract the label row (above) instead and 105,120 lands near 7.7ms, so this
// ceiling is gated on that optimisation rather than on anything fundamental.
//
// What it covers per zoom: ~520 days at 15m, ~5.7 years at 1h, ~11.4 years at
// 24h.
//
// Be honest about who this touches: 15m is the DEFAULT zoom on launch
// (model.go, zoomIdx 0), so a user with more than ~520 days of history still
// sees the left edge of their default view clipped, with perfectly clean data
// and no bad row anywhere. (Until #528 that happened at ~208 days.) Nothing
// becomes unreachable: the older data stays on the 1h and 24h axes, which is
// where a span that long is legible anyway.
const maxChartColumns = 50_000

// clampChartFrom walks `from` forward, when needed, so the canvas for
// [from, to) at this zoom stays within maxChartColumns. Returns `from`
// untouched when the range already fits, is empty or reversed, or the zoom is
// degenerate.
//
// Callers clamp BEFORE bucket-aligning: alignment may step back across one
// boundary, which is immaterial against the maxChartColumns ceiling.
//
// Budgets columns via zoom.stride() — the same BarWidth+BarGap invariant
// CanvasWidth lays out with, defensively clamped there — so a zoom's bar
// geometry and its history reach can never disagree.
//
// Overflow-safe at both ends. time.Time.Sub saturates at the Duration limits
// instead of wrapping, so a year-1 `from` yields a huge-but-finite count rather
// than a negative one; and the budget is only converted into a Duration after
// the headroom check, so maxBuckets*Duration can never wrap and hand back an
// instant in the past.
func clampChartFrom(from, to time.Time, zoom ZoomLevel) time.Time {
	dur := zoom.Duration
	if dur <= 0 || !to.After(from) {
		return from
	}
	maxBuckets := int64(maxChartColumns / zoom.stride())
	if maxBuckets <= 0 {
		return from // a single bar already exceeds the ceiling; nothing to clamp to
	}
	if maxBuckets > math.MaxInt64/int64(dur) {
		return from // budget unreachable at this zoom; nothing to clamp against
	}
	if int64(to.Sub(from)/dur) <= maxBuckets {
		return from
	}
	return to.Add(-time.Duration(maxBuckets) * dur)
}

// ZoomLevels are the available zoom steps, cycled with the z key.
// Order matters: pkg/tui/model.go indexes by position (zoomIdx).
var ZoomLevels = []ZoomLevel{
	{"15m", 15 * time.Minute, 1, 0, horizontalScrollStep},
	{"1h", time.Hour, 1, 0, horizontalScrollStep},
	{"24h", 24 * time.Hour, 10, 2, 1},
}

// computeSpringSlice returns the slice start (bucket-index) and viewport
// xOffset (column-index) for the windowed bar render, keeping the chart's
// right edge flush at EVERY scroll position (#306).
//
// nv whole bars cover nv*stride-gap columns, so when the viewport width is
// not an exact multiple of the stride there are
// slack = (vpWidth+gap) mod stride leftover columns. To keep the right edge
// flush, the slack is pushed onto a partial LEADING bucket: include bucket
// [start-1] and offset into it by stride-slack. The nv fully-visible buckets
// [start, start+nv-1] are unchanged — only the framing shifts left by slack.
//
// Two boundaries fall out without special-casing:
//   - start==0 (oldest edge): no bucket to the left, so the window is
//     left-aligned (xOff==0) and the slack lands on the right — the one
//     place a right gap is expected, where there is no older data to fill it.
//   - slack==0 (vpWidth an exact stride multiple, e.g. every 15m/1h zoom
//     where stride==1): no partial bucket is needed.
//
// Callers must pass a start already clamped to [0, len(values)-nv] (setX
// guarantees this); the helper does not re-clamp against the canvas.
//
// stride is clamped to >=1 and gap to >=0 so a degenerate ZoomLevels literal
// cannot divide by zero or produce a negative offset.
func computeSpringSlice(start, vpWidth, stride, gap int) (sliceStart, springXOff int) {
	if stride < 1 {
		stride = 1
	}
	if gap < 0 {
		gap = 0
	}
	slack := (vpWidth + gap) % stride
	if start >= 1 && slack > 0 {
		return start - 1, stride - slack
	}
	return start, 0
}

// zoomIdxForLabel maps a persisted zoom label ("15m"/"1h"/"24h") to its
// ZoomLevels index. ok is false for unknown/empty labels; callers fall
// back to index 0 (15m).
func zoomIdxForLabel(label string) (int, bool) {
	for i, z := range ZoomLevels {
		if z.Label == label {
			return i, true
		}
	}
	return 0, false
}

// dotAlignedEnd returns the end of the x-range to hand ntcharts so that one
// chart column is exactly two braille dots wide. See buildLineChart for why
// that matters (#528).
//
// Written as d - d/(2w) rather than the equivalent d*(2w-1)/(2w): the latter
// multiplies nanoseconds by 2w-1 before dividing, and the window grows with
// the terminal. At the 24h zoom a column is a day/12, so a 1,135-column
// terminal spans ~94 days and the product passes 2^63. Nothing panics when it
// wraps, which is what makes it dangerous — the result either lands before
// `from`, where ntcharts' SetViewXRange silently no-ops (it guards with
// `if vMin < vMax`) and the dot alignment is lost with no error, or lands
// inside the window, where a few hours of data are stretched across the full
// width under a label row that still says weeks. Dividing first cannot
// overflow, since the dividend only shrinks.
func dotAlignedEnd(from, to time.Time, chartW int) time.Time {
	if chartW <= 0 || !to.After(from) {
		return to
	}
	return to.Add(-(to.Sub(from) / time.Duration(2*chartW)))
}
