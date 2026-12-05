package tui

import (
	"log/slog"
	"math"
	"time"

	"github.com/NimbleMarkets/ntcharts/barchart"
	"github.com/NimbleMarkets/ntcharts/canvas/runes"
	"github.com/NimbleMarkets/ntcharts/linechart/timeserieslinechart"
	"github.com/charmbracelet/lipgloss"

	"github.com/martinciu/ccpulse/pkg/cache"
)

// slicePointsInRange returns the sub-slice of pts that falls within
// [from, to], padded by one point on each side if available. The
// padding preserves cross-boundary line continuity — without it,
// timeserieslinechart would have no preceding/following anchor to draw
// the segment that crosses the visible edge.
//
// Empty input returns nil. If no points fall inside [from, to],
// returns the single closest point as a baseline anchor (the first
// point if pts are all after to, the last point if all before from).
//
// pts is assumed to be sorted by At ascending — true for cache.IOTokenBuckets
// and status.Compute output. Linear scan; binary search is unnecessary
// at the n=O(thousands) sizes seen by the line branch.
func slicePointsInRange(pts []cache.UtilizationPoint, from, to time.Time) []cache.UtilizationPoint {
	if len(pts) == 0 {
		return nil
	}
	startIdx := 0
	for startIdx < len(pts) && pts[startIdx].At.Before(from) {
		startIdx++
	}
	endIdx := len(pts)
	for endIdx > 0 && pts[endIdx-1].At.After(to) {
		endIdx--
	}

	// Empty visible range: return the closest single point as a baseline anchor.
	if startIdx >= endIdx {
		if startIdx >= len(pts) {
			return pts[len(pts)-1:]
		}
		return pts[startIdx : startIdx+1]
	}

	// Pad by one on each side to preserve cross-boundary line continuity.
	if startIdx > 0 {
		startIdx--
	}
	if endIdx < len(pts) {
		endIdx++
	}
	return pts[startIdx:endIdx]
}

// chartUnit selects what `peak` and bar values represent. Used by
// formatUnitValue to pick the right Y-label format. Spring-animation
// rendering also reads this through Model.unitIdx.
//
// Cost is declared first so the zero-value default of Model.unitIdx (0)
// renders the cost histogram on a fresh install; the `u` cycle advances
// cost → tokens → remaining → cost via (unitIdx+1) % chartUnitCount.
// The active view is persisted to ui-state.toml and restored on launch
// (#490); unknown/missing values fall back to cost.
type chartUnit int

const (
	chartUnitCost chartUnit = iota
	chartUnitTokens
	chartUnitRemaining
	chartUnitCount // sentinel — cycle modulus
)

// String returns the unit's short name, used for table-test subtest names.
func (u chartUnit) String() string {
	switch u {
	case chartUnitCost:
		return "cost"
	case chartUnitTokens:
		return "tokens"
	case chartUnitRemaining:
		return "remaining"
	default:
		return "unknown"
	}
}

// viewName returns the persisted-state name for u — the value written
// to ui-state.toml (#490). Distinct from String(): the third view is
// stored as "usage" (the user-facing term), while String() returns
// "remaining" for subtest names.
func viewName(u chartUnit) string {
	switch u {
	case chartUnitTokens:
		return "tokens"
	case chartUnitRemaining:
		return "usage"
	default:
		return "cost"
	}
}

// viewIdx maps a persisted view name back to a chartUnit index. ok is
// false for unknown/empty names; callers fall back to chartUnitCost.
func viewIdx(name string) (int, bool) {
	switch name {
	case "cost":
		return int(chartUnitCost), true
	case "tokens":
		return int(chartUnitTokens), true
	case "usage":
		return int(chartUnitRemaining), true
	}
	return 0, false
}

// minChartHForXLabels is the smallest chart height that reserves its
// bottom row for the X-axis tick label row; shorter charts give every row
// to the bars (#424).
const minChartHForXLabels = 6

// chartLayout splits a chart of chartH rows into the bar rows and the
// optional X-axis label row: showXLabels is chartH >= minChartHForXLabels,
// and barsH is chartH-1 when it is, else chartH. Every chart path (bar,
// line, zoom-squeeze frames, y-label overlays) reads its layout from here
// so the threshold lives in one place (#424).
func chartLayout(chartH int) (barsH int, showXLabels bool) {
	if chartH >= minChartHForXLabels {
		return chartH - 1, true
	}
	return chartH, false
}

// buildChart renders the viewport content from a parallel
// (values, starts) pair at the given zoom: bars in the top chartH-1
// rows (or all chartH if chartH < minChartHForXLabels, see chartLayout),
// plus an X-axis tick label row at the bottom. Bars are scaled to peak so
// the tallest bar fills the canvas; barchart.WithNoAxis() reclaims the row
// ntcharts otherwise reserves for its (empty) internal axis.
//
// values, starts, and the resulting bar count are 1:1 — values[i]
// is plotted at column i, with starts[i] feeding the X-axis label.
// peak is the normalisation reference; pass max(values) for steady
// state, or 1.0 during ratio-space animation (when values are
// already normalised to [0, 1]). The chart's Y range tops out at
// niceCeilingFloat(peak) so overlayYLabel's max/mid labels land on
// exact rows (row 0 and row barsH/2 respectively) — see #250.
//
// unit selects the bar color (Blue for chartUnitTokens — tokens
// (input+output, see issue #232), Amber for chartUnitCost). It is also read by the
// Y-label overlay path in Model.View() — passed through here for that
// reason too.
func buildChart(values []float64, starts []time.Time, peak float64,
	chartW, chartH int, now time.Time, zoom ZoomLevel, unit chartUnit, order dateOrder,
) string {
	start := time.Now()
	if chartH < 1 {
		chartH = 1
	}

	barsH, showXLabels := chartLayout(chartH)

	// unit-keyed bar color — see colorChartTokens / colorChartCost in style.go.
	// Bucket height is encoded by the bar's height; color encodes which axis
	// is plotted (tokens vs cost), independent of the visible peak. issue #162.
	var barColor lipgloss.TerminalColor = colorChartTokens
	if unit == chartUnitCost {
		barColor = colorChartCost
	}

	bars := make([]barchart.BarData, len(values))
	for i, v := range values {
		bars[i] = barchart.BarData{
			Values: []barchart.BarValue{
				{
					Value: v,
					Style: lipgloss.NewStyle().Foreground(barColor).Background(barColor),
				},
			},
		}
	}

	maxValue := niceCeilingFloat(peak)
	if maxValue == 0 {
		maxValue = 1 // ntcharts requires non-zero max; bars will all be empty anyway
	}
	// WithNoAutoMaxValue is load-bearing for the #230 dynamic-y axis: ntcharts
	// defaults to AutoMaxValue=true, which raises the scale to the tallest bar
	// in the data the moment one exceeds maxValue. We pass the FULL bucket
	// array with peak = the visible-slice peak, so an off-screen bucket taller
	// than the visible peak would otherwise hijack the scale and squash every
	// on-screen bar to the global maximum (defeating dynamic-y entirely).
	// Disabling it pins the ceiling at niceCeilingFloat(peak); ntcharts clips
	// taller (off-screen) bars to full height via math.Min in drawBars.
	bc := barchart.New(chartW, barsH,
		barchart.WithBarGap(zoom.BarGap),
		barchart.WithNoAxis(),
		barchart.WithMaxValue(maxValue),
		barchart.WithNoAutoMaxValue(),
		barchart.WithNoAutoBarWidth(),
		barchart.WithBarWidth(zoom.BarWidth),
	)
	bc.PushAll(bars)
	bc.Draw()
	body := bc.View()

	if showXLabels {
		body = lipgloss.JoinVertical(lipgloss.Left, body, renderXLabels(starts, chartW, zoom, now, order))
	}

	slog.Debug("tui.buildChart",
		"dur_ms", time.Since(start).Milliseconds(),
		"buckets", len(values),
		"chartW", chartW,
		"chartH", chartH,
		"peak", peak)
	return body
}

// isLineMode returns true when the given chartUnit renders as a line chart
// (remaining mode) rather than a bar chart (tokens/cost).
func isLineMode(u chartUnit) bool {
	return u == chartUnitRemaining
}

// buildLineChart renders two remaining-quota series (5h green, 7d
// purple) as a dotted braille trail on a timeserieslinechart canvas.
// Time values are mapped natively by ntcharts via SetViewTimeRange.
// Y values are remaining fractions: 1 - Pct/100, in [0, 1].
//
// Empty input renders a flat baseline at 1.0 (100% headroom — no-quota
// fallback) per dataset.
//
// X-axis labels are rendered by ccpulse's renderXLabels and joined
// below the chart body; ntcharts' built-in axes are suppressed via
// SetXStep(0)/SetYStep(0). The left-edge Y labels (100%/50%/0% +
// 5h/7d legend) are spliced in by overlayYTicks in the caller.
//
// Implementation note: ntcharts' line-chart Style API splits "rune set"
// (SetLineStyle / SetDataSetLineStyle, taking runes.LineStyle) from
// "lipgloss color" (SetStyle / SetDataSetStyle, taking lipgloss.Style).
// They are SEPARATE setters — passing both via a hypothetical
// SetStyles(line, color) would fail to compile against ntcharts v0.5.1.
func buildLineChart(pts5h, pts7d []cache.UtilizationPoint,
	from, to time.Time, chartW, chartH int,
	now time.Time, zoom ZoomLevel, order dateOrder, source, labelRow string,
) string {
	logStart := time.Now()
	if chartH < 1 {
		chartH = 1
	}

	barsH, showXLabels := chartLayout(chartH)

	tslc := timeserieslinechart.New(chartW, barsH,
		timeserieslinechart.WithYRange(0, 1.0),
		timeserieslinechart.WithTimeRange(from, to),
	)
	// One column must be exactly 2 braille dots, and ntcharts does not give us
	// that for free. Its BrailleGrid spreads the range over gWidth-1 = 2w-1 dot
	// INTERVALS although the grid holds 2w dots, so a column works out to
	// 2 - 1/w dots. The error is invisible in a static frame but not while
	// scrolling: a vertex whose sub-dot position crosses a rounding boundary
	// moves one dot where its neighbours move two, and the line re-rasters
	// under the cursor instead of translating (#528; before this, a 15m drag
	// redrew on roughly every second keypress). Handing ntcharts a range one
	// dot shorter makes its scale exactly 2w/(to-from) — i.e. 2 dots per column.
	//
	// The cost is at the right terminus: a point at exactly the caller's `to`
	// now maps to dot 2w, which PatternDotsGrid.Set drops. The last cell
	// still paints, because DrawBrailleDataSets draws SEGMENTS and the
	// segment into that point inks every dot up to 2w-1
	// (TestBuildLineChart_PaintsToTheRightEdge pins both the real series and
	// the zero-samples baseline, which is two synthetic points at from and
	// to).
	//
	// plotTo — not `to` — is what ntcharts actually scales against below.
	// `to` itself is left untouched: the zero-sample baseline pushes and the
	// labelRow=="" fallback further down both want the caller's real window
	// end, not the dot-shaved one, so shadowing the parameter here would
	// leak the shrink into code that never asked for it (#541).
	plotTo := dotAlignedEnd(from, to, chartW)

	// The x-range is [from, plotTo] and must stay that. timeserieslinechart.New
	// turns auto-ranging on unconditionally (linechart.WithAutoXYRange) and
	// WithTimeRange does not turn it off, so each Push of a point outside the
	// range silently WIDENS the view (linechart.AutoAdjustRange). Windowed
	// callers push such points on purpose — slicePointsInRange pads one per
	// side for edge continuity — so a frame rendered slightly more than its
	// window, by an amount that depended on where the window sat relative to
	// the samples: the x-scale pulsed while scrolling and the plot slid off
	// the label row, which assumes one bucket per column (#528). With the
	// range pinned the padded segments simply clip at the grid edge
	// (PatternDotsGrid.Set bounds-checks).
	tslc.AutoMinX, tslc.AutoMaxX = false, false
	tslc.SetXStep(0)
	tslc.SetYStep(0)
	// must come after Set{X,Y}Step — SetViewTimeRange triggers rescaleData
	// on the default dataset, anchoring it to the post-step geometry so it
	// shares scale with later PushDataSet datasets (issue #194).
	tslc.SetViewTimeRange(from, plotTo)

	// 5h dataset (default).
	tslc.SetLineStyle(runes.ThinLineStyle)
	tslc.SetStyle(lipgloss.NewStyle().Foreground(colorChartRemaining5h))
	if len(pts5h) == 0 {
		// Endpoint at the caller's `to`, not plotTo: a flat two-point
		// baseline draws as one SEGMENT, and the segment's far endpoint is
		// clipped at the grid edge regardless of how far past it sits — so
		// `to` vs plotTo paints identically (verified byte-for-byte against
		// this function at 120/15m, 80/1h and 200/24h). Keep the caller's
		// real window end since there's no painting reason not to.
		tslc.Push(timeserieslinechart.TimePoint{Time: from, Value: 1.0})
		tslc.Push(timeserieslinechart.TimePoint{Time: to, Value: 1.0})
	} else {
		for _, p := range pts5h {
			tslc.Push(timeserieslinechart.TimePoint{
				Time:  p.At,
				Value: math.Max(0, 1.0-p.Pct/100.0),
			})
		}
	}

	// 7d dataset.
	const ds7d = "7d"
	tslc.SetDataSetLineStyle(ds7d, runes.ThinLineStyle)
	tslc.SetDataSetStyle(ds7d, lipgloss.NewStyle().Foreground(colorChartRemaining7d))
	if len(pts7d) == 0 {
		tslc.PushDataSet(ds7d, timeserieslinechart.TimePoint{Time: from, Value: 1.0})
		tslc.PushDataSet(ds7d, timeserieslinechart.TimePoint{Time: to, Value: 1.0})
	} else {
		for _, p := range pts7d {
			tslc.PushDataSet(ds7d, timeserieslinechart.TimePoint{
				Time:  p.At,
				Value: math.Max(0, 1.0-p.Pct/100.0),
			})
		}
	}

	// Explicit draw order: 7d first, 5h ("default") last. ntcharts'
	// DrawBraille* OR-merges rune dot bits via CombineBraillePatterns
	// but overwrites the cell STYLE per draw call (graph.go's
	// DrawBrailleRune calls canvas.NewCellWithStyle with the new
	// dataset's style each time), so the last name in the slice wins
	// coloring in any shared braille cell. 5h is the actionable
	// rate-limit indicator and must remain visible in shared y-bands;
	// 7d is the slower context line and accepts being overdrawn.
	//
	// Do NOT switch back to DrawBrailleAll: its internal sort.Strings
	// silently reshuffles this invariant the moment a third dataset
	// is added whose name sorts after "default" (e.g. "future"). The
	// overlap_5h_wins regression subtest in chart_test.go guards this.
	//
	// "default" matches timeserieslinechart.DefaultDataSetName — used
	// inline because buildLineChart already targets the default
	// dataset implicitly via tslc.Push / tslc.SetStyle above.
	tslc.DrawBrailleDataSets([]string{ds7d, "default"})
	body := tslc.View()

	if showXLabels {
		row := labelRow
		if row == "" {
			// `to`, not plotTo: the label ticks belong to the caller's real
			// window, same reasoning as the baseline pushes above (#541).
			row = renderXLabels(synthLabelStarts(from, to, zoom), chartW, zoom, now, order)
		}
		body = lipgloss.JoinVertical(lipgloss.Left, body, row)
	}

	slog.Debug("tui.buildLineChart",
		"source", source,
		"dur_ms", time.Since(logStart).Milliseconds(),
		"pts5h", len(pts5h),
		"pts7d", len(pts7d),
		"chartW", chartW,
		"chartH", chartH)
	return body
}
