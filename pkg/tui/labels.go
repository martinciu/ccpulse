package tui

import (
	"strings"
	"time"

	"github.com/charmbracelet/lipgloss"
	"github.com/charmbracelet/x/ansi"
)

// yLabelSlotW is the fixed visible-column width reserved for the
// bar-chart Y-axis label slot (cost / tokens). overlayYLabel splices
// both max and midpoint labels right-aligned in this slot so they
// share a stable left-edge column across refreshes regardless of how
// formatUnitValue's output width shifts (e.g. peak crossing $1k →
// "$700" 4 cols vs "$1k" 3 cols). Matches the line chart's manual
// "100%" / " 50%" pattern (4 cols there; one wider here for the "$"
// prefix and sub-1 "$0.45"-style labels).
const yLabelSlotW = 5

// padYLabel right-aligns s in a yLabelSlotW-wide column with leading
// spaces. Returns s unchanged when its visible width is already >=
// slot width.
func padYLabel(s string) string {
	if w := lipgloss.Width(s); w < yLabelSlotW {
		return strings.Repeat(" ", yLabelSlotW-w) + s
	}
	return s
}

// yLabelMidFloor returns the smallest mid value that formatUnitValue
// will render as a non-zero label for the given unit. Used by
// overlayYLabel to skip the midpoint when FP-rounding inside
// formatUnitValue would otherwise collapse the value to "$0.00" / "0".
//
// niceCeilingFloat returns positive output for positive peak, but
// halving it crosses per-unit format-precision floors:
//
//	chartUnitCost   — 2-decimal FormatFloat; mid in [0, 0.005)
//	                  rounds to "$0.00".
//	chartUnitTokens — int64 cast inside formatTokenCount; mid in
//	                  [0, 1) drops to 0 and renders as "0".
//
// Returns 0 for unknown units (defensive — no skip).
func yLabelMidFloor(unit chartUnit) float64 {
	switch unit {
	case chartUnitCost:
		return 0.005
	case chartUnitTokens:
		return 1
	}
	return 0
}

// overlayYLabel splices two right-aligned labels into the bar-chart
// canvas: the max label (= niceCeilingFloat(peak)) at row 0 and the
// midpoint label (= ceiling/2) at row barsH/2. Both occupy a fixed
// yLabelSlotW-wide column at the viewport's left edge, replacing the
// underlying bar content via ansi.TruncateLeft. Operates ANSI-aware
// on the post-scroll viewport output so the labels stay pinned to the
// viewport's left edge regardless of horizontal scroll position
// (issue #132) — applied in Model.View() after m.viewport.View(), not
// inside buildChart.
//
// fade ∈ [0, 1] selects the labels' discrete fade stop via
// labelFadeStyle. fade <= 0 short-circuits and returns body unchanged
// (the empty-moment frame of the two-phase unit-toggle animation,
// issue #136). At steady state Model.View passes fade=1.0.
//
// Skip semantics:
//
//	inBarNumbers (wide zoom, 24h, #335): return body unchanged — overlayBarLabels
//	  draws per-bucket numbers, so the max/mid axis labels are redundant chrome.
//	peak <= 0 || no X-label row (chartLayout: chartH < minChartHForXLabels)
//	  || body == "" || fade <= 0:
//	  return body unchanged (top-of-function early return).
//	niceCeilingFloat(peak) <= 0: defensive — return body unchanged.
//	mid < yLabelMidFloor(unit): skip the mid splice (formatUnitValue
//	  would render the value as "$0.00" / "0"); render max only.
//	midRow >= len(lines): defensive — skip mid only.
//
// max and mid share labelFadeStyle(fade) — one style instance, two
// renders, same allocation pattern as the prior single-label path.
func overlayYLabel(body string, peak float64, unit chartUnit, chartH int, fade float64, inBarNumbers bool) string {
	// At wide zooms (24h) overlayBarLabels draws each bucket's value inside the
	// bar (#308), so the spliced max/mid axis labels are redundant — and the
	// yLabelSlotW slot would overlay the leftmost bar. Suppress entirely (#335).
	if inBarNumbers {
		return body
	}
	barsH, showXLabels := chartLayout(chartH)
	if peak <= 0 || !showXLabels || body == "" || fade <= 0 {
		return body
	}
	top := niceCeilingFloat(peak)
	if top <= 0 {
		return body
	}

	midRow := barsH / 2

	lines := strings.Split(body, "\n")
	if len(lines) < 1 {
		return body
	}

	style := labelFadeStyle(fade)
	maxLabel := style.Render(padYLabel(formatUnitValue(top, unit)))
	lines[0] = ansi.TruncateLeft(lines[0], yLabelSlotW, maxLabel)

	mid := top / 2
	if mid >= yLabelMidFloor(unit) && midRow < len(lines) {
		midLabel := style.Render(padYLabel(formatUnitValue(mid, unit)))
		lines[midRow] = ansi.TruncateLeft(lines[midRow], yLabelSlotW, midLabel)
	}

	return strings.Join(lines, "\n")
}

// buildXLabelsRow returns a 1-row string of width chartW containing
// clock-aligned tick labels placed over each bucket's bar. The row is raw,
// unstyled glyphs — callers apply their own styling (renderXLabels wraps it in
// dimStyle for steady state; the zoom cross-fade applies labelFadeStyle). Bar i
// starts at column i*(BarWidth+BarGap); the label is centered inside the bar
// itself (gaps stay blank). For BarWidth=1 / BarGap=0 the centering
// math falls back to col (labelW ≥ 3 > 1, so (1-labelW)/2 < 0). Labels
// that would overflow chartW on the right are dropped. Empty starts → "".
func buildXLabelsRow(starts []time.Time, chartW int, zoom ZoomLevel, now time.Time, order dateOrder) string {
	if chartW < 1 || len(starts) == 0 {
		return ""
	}
	bw := max(zoom.BarWidth, 1)
	stride := zoom.stride()
	row := make([]rune, chartW)
	for i := range row {
		row[i] = ' '
	}

	for i, t := range starts {
		col := i * stride
		if col >= chartW {
			break
		}
		label := formatXLabel(t, zoom, now, order)
		if label == "" {
			continue
		}
		labelW := lipgloss.Width(label)
		start := col + (bw-labelW)/2
		if start < 0 {
			start = col
		}
		if start+labelW > chartW {
			continue
		}
		for j, r := range []rune(label) {
			row[start+j] = r
		}
	}

	return string(row)
}

// renderXLabels styles buildXLabelsRow's output as muted chrome (dimStyle ==
// colorMuted). Steady-state callers (buildChart bar mode, buildLineChart) use
// this; the zoom cross-fade calls buildXLabelsRow directly and applies
// labelFadeStyle instead. dimStyle.Render("") == "" preserves the empty-row
// short-circuit. As of #335 the bar-chart Y labels (overlayYLabel) and the
// quota Y ticks (overlayYTicks) are colorMuted too, so all three label rows
// read as one muted chrome layer; the bar-chart Y labels are additionally
// suppressed at wide zooms (24h) where in-bar numbers replace them.
func renderXLabels(starts []time.Time, chartW int, zoom ZoomLevel, now time.Time, order dateOrder) string {
	return dimStyle.Render(buildXLabelsRow(starts, chartW, zoom, now, order))
}

const (
	// barLabelMinWidth gates in-bar numbers to wide-enough zooms (#308). 24h
	// has BarWidth=10; 15m/1h have BarWidth=1 and never qualify. Using the
	// width (not a "24h" string match) auto-extends to any future wide zoom.
	barLabelMinWidth = 3
	// barLabelMinRows is the minimum bar height (in rows) to host a number;
	// shorter bars stay clean colored stubs (#308).
	barLabelMinRows = 2
)

// hasInBarNumbers reports whether this zoom is wide enough for overlayBarLabels
// to draw per-bucket numbers inside the bars (#308). It is the single source of
// truth for "in-bar numbers are active at this zoom", consumed both by
// overlayBarLabels (to draw them) and overlayYLabel (to suppress the now-
// redundant Y labels, #335), so the two decisions can never drift apart.
func (z ZoomLevel) hasInBarNumbers() bool { return z.BarWidth >= barLabelMinWidth }

// barLabelStyle returns the knockout style for in-bar numbers over the active
// unit's bar color (#308): dark/light adaptive foreground on the bar's own
// background, so the digits read as cut into the bar.
func barLabelStyle(unit chartUnit) lipgloss.Style {
	var bg lipgloss.TerminalColor = colorChartTokens
	if unit == chartUnitCost {
		bg = colorChartCost
	}
	return lipgloss.NewStyle().Foreground(colorBarLabel).Background(bg)
}

// spliceLabel overwrites the cells [start, start+width) of line with the
// already-styled label, preserving the cells on either side. ANSI-aware via
// x/ansi: Truncate keeps the left cells, TruncateLeft keeps the trailing ones.
func spliceLabel(line string, start, width int, label string) string {
	left := ansi.Truncate(line, start, "")
	right := ansi.TruncateLeft(line, start+width, "")
	return left + label + right
}

// barLabelPlacement decides where bar i's label lands. It probes the bar's
// center column from the top of the stripped body to find the first fill row
// (the bar's visual top), then applies the skip guards: zero-height bar, a
// bar shorter than barLabelMinRows, a label wider than the bar, or a label
// that would overflow chartW on the right. Returns ok=false to skip the bar.
// col is the bar's left column, bw its width, labelW the styled label width.
func barLabelPlacement(stripped [][]rune, col, bw, barsH, chartW, labelW int) (start, top int, ok bool) {
	cc := col + bw/2 // bar center column, used to probe height
	top = -1
	for r := range barsH {
		if cc < len(stripped[r]) && stripped[r][cc] != ' ' {
			top = r
			break
		}
	}
	if top < 0 {
		return 0, 0, false // zero-height bar — nothing to label
	}
	if barsH-top < barLabelMinRows {
		return 0, 0, false // too short (#308)
	}
	if labelW > bw {
		return 0, 0, false // would exceed the bar
	}
	start = col + (bw-labelW)/2
	if start < 0 {
		start = col
	}
	if start+labelW > chartW {
		return 0, 0, false // would overflow the right edge
	}
	return start, top, true
}

// overlayBarLabels splices each bucket's compact number onto the top fill row
// of its bar, for the steady-state 24h bar chart (#308). texts is 1:1 with the
// bars in the rendered slice; texts[i]=="" skips bar i. The labels must already
// be styled (see barLabelStyle).
//
// Placement is read directly off the rendered body: for each bar it scans the
// bar's center column from the top to find the first fill row, so the label
// always lands on the bar's visual top and can never drift from ntcharts' own
// height rounding. This also means the same function works on a future
// animating body (bar tops mid-grow) — the seam for the deferred animation card.
//
// Returns body unchanged when the zoom is too narrow (BarWidth <
// barLabelMinWidth — i.e. 15m/1h), body is empty, or texts is empty. Per-bar
// skips: empty text, a bar shorter than barLabelMinRows, a label wider than
// BarWidth, or a label that would overflow chartW on the right.
//
// barsH is the count of bar rows (the X-label row, if any, sits below and is
// never written). Called from renderWindow only — renderSpringFrame does not
// call it, so numbers are absent during animation.
func overlayBarLabels(body string, texts []string, barsH, chartW int, zoom ZoomLevel) string {
	if !zoom.hasInBarNumbers() || body == "" || len(texts) == 0 {
		return body
	}
	bw := max(zoom.BarWidth, 1)
	stride := zoom.stride()

	lines := strings.Split(body, "\n")
	if barsH > len(lines) {
		barsH = len(lines)
	}
	if barsH < 1 {
		return body
	}
	// Strip the bar rows once for column scanning (ANSI-aware). Chart cells
	// are width-1 (block runes / spaces), so rune index == visual column.
	stripped := make([][]rune, barsH)
	for r := range barsH {
		stripped[r] = []rune(ansi.Strip(lines[r]))
	}

	for i, text := range texts {
		if text == "" {
			continue
		}
		col := i * stride
		if col >= chartW {
			break
		}
		labelW := lipgloss.Width(text)
		start, top, ok := barLabelPlacement(stripped, col, bw, barsH, chartW, labelW)
		if !ok {
			continue
		}
		lines[top] = spliceLabel(lines[top], start, labelW, text)
	}
	return strings.Join(lines, "\n")
}

// dateLabel renders the day-boundary stamp shown at midnight slots
// across all three zooms: weekday short ("Mon") for buckets within the
// past 7 days, locale-aware short date ("05/09" or "09/05") for older
// buckets. Both forms fit the 5-col label slot.
//
// Cheap path per issue #145: weekday/month names stay ASCII English;
// only date order is locale-aware. Native-language names depend on the
// wide-rune-aware renderXLabels writer tracked in #130.
//
// The bucket time is rendered in now.Location() — time.Local in
// production, since every caller passes time.Now() — so weekday/date
// stamps match the user's wall clock on all three zooms (issue #253).
// dateLabel is reached only via formatXLabel, which already passes a
// localized time; re-applying .In here is a no-op for that path and
// keeps dateLabel correct when called directly.
func dateLabel(t, now time.Time, order dateOrder) string {
	t = t.In(now.Location())
	if t.After(now.AddDate(0, 0, -7)) {
		return t.Format("Mon")
	}
	if order == dateOrderMonthFirst {
		return t.Format("01/02")
	}
	return t.Format("02/01")
}

// formatXLabel returns the X-axis tick label for bucket time t at the
// given zoom; "" if t is not on a label boundary. Cadence is clock-
// aligned (anchored to hour / 3-hour / day marks) so positions are
// stable across refreshes. At midnight, the 15m/1h zooms route through
// dateLabel for a unified day-boundary stamp. At 24h, every bucket is a
// midnight so dateLabel runs unconditionally.
//
// t is converted to now.Location() (= time.Local in production) before
// the cadence tests and formatting, so all three zooms agree on the
// user's timezone (issue #253). 15m/1h buckets stay UTC-aligned in
// pkg/cache (Approach A, display-only): for whole-hour-offset zones the
// UTC boundaries coincide with local hour marks, so bars sit correctly
// and labels read local. Sub-hour-offset zones (e.g. India +5:30) keep
// UTC-aligned bars, so 1h-zoom hour ticks may not land on a local hour
// mark — a documented limitation; local-aligned bucketing (Approach B)
// would be needed to fix it.
func formatXLabel(t time.Time, zoom ZoomLevel, now time.Time, order dateOrder) string {
	tl := t.In(now.Location())
	switch zoom.Label {
	case "15m":
		if tl.Hour()%3 == 0 && tl.Minute() == 0 {
			if tl.Hour() == 0 {
				return dateLabel(tl, now, order)
			}
			return tl.Format("15:04")
		}
	case "1h":
		if tl.Hour() == 0 && tl.Minute() == 0 {
			return dateLabel(tl, now, order)
		}
	case "24h":
		return dateLabel(tl, now, order)
	}
	return ""
}

// synthLabelStarts returns the bucket-start times for x-axis labels spanning
// [from, to) at the zoom's cadence. The line chart spans [from, to)
// continuously, but label cadence comes from the zoom Duration so it matches
// bar-chart mode. Shared by buildLineChart's internal label row and the zoom
// cross-fade (crossfadeLabelRow). max(…, 1) keeps the capacity hint positive
// for a degenerate (to <= from) window — the loop still yields an empty slice.
func synthLabelStarts(from, to time.Time, zoom ZoomLevel) []time.Time {
	dur := zoom.Duration
	n := max(int(to.Sub(from)/dur)+1, 1)
	starts := make([]time.Time, 0, n)
	for t := from; t.Before(to); t = t.Add(dur) {
		starts = append(starts, t)
	}
	return starts
}

// crossfade splits a zoom-squeeze spring position r into the two sequential
// label fades shared by the x-label row (crossfadeLabelRow) and the bar-mode
// y-label (barZoomYLabel): fadeOut runs 1→0 over r ∈ [0, 0.5] and fadeIn 0→1
// over r ∈ [0.5, 1]; both are 0 at r == 0.5 (the blank midpoint frame). Both
// are clamped to [0, 1], so a spring overshoot (r < 0 or r > 1) reads as the
// nearest endpoint — labelFadeStyle renders every fade >= 1 the same (#424).
func crossfade(r float64) (fadeOut, fadeIn float64) {
	fadeOut = min(max((0.5-r)/0.5, 0), 1)
	fadeIn = min(max((r-0.5)/0.5, 0), 1)
	return fadeOut, fadeIn
}

// crossfadeLabelRow returns the x-axis label row for one frame of the zoom
// animation (the line-mode squeeze and the bar-mode skyline morph),
// cross-fading the outgoing cadence out over r ∈ [0, 0.5) and the incoming
// cadence in over r ∈ (0.5, 1]. Sequential phases — only one row is ever
// non-hidden, so the two rows' differing columns never collide.
//
// BOTH rows are FROZEN for the whole transition — the labels fade in place
// rather than sliding with the bars (#382 follow-up: the earlier version placed
// the incoming row over the lerping view window, so the labels blinked and moved
// with the squeezing chart):
//
//   - outgoing: frozen OLD window [snap.oFrom, snap.oTo] at snap.oZoom — fades
//     out at its current position.
//   - incoming: frozen NEW window [snap.nFrom, snap.nTo] at newZoom — fades in
//     at its final position.
//
// Only the chart BODY rides the squeeze (renderZoomFrame passes the lerped
// window to buildLineChart); the label row is decoupled from that motion.
//
// fade→1 maps to labelFadeStyle's colorMuted == dimStyle, so the entry (r→0)
// and exit (r→1) match the steady-state labels with no brightness pop; the
// in-between frames dissolve toward the terminal background (see labelFadeStyle).
// At r == 0.5 both fades are 0 → a blank strip (the accepted near-blank frame).
func crossfadeLabelRow(snap zoomAnimSnapshot, newZoom ZoomLevel, chartW int, r float64, order dateOrder) string {
	fadeOut, fadeIn := crossfade(r)
	switch {
	case fadeOut > 0: // r < 0.5 — outgoing ghost, frozen at the OLD window/cadence
		outRow := buildXLabelsRow(synthLabelStarts(snap.oFrom, snap.oTo, snap.oZoom), chartW, snap.oZoom, snap.now, order)
		return labelFadeStyle(fadeOut).Render(outRow)
	case fadeIn > 0: // r > 0.5 — incoming, fixed at the NEW (final) window/cadence
		inRow := buildXLabelsRow(synthLabelStarts(snap.nFrom, snap.nTo, newZoom), chartW, newZoom, snap.now, order)
		return labelFadeStyle(fadeIn).Render(inRow)
	default: // r == 0.5 — blank strip
		return strings.Repeat(" ", chartW)
	}
}

// overlayYTicks splices fixed "100%" and " 50%" Y-axis labels and a
// colored legend ("5h", "7d") into the left edge of an already-rendered
// line chart string. The 0% baseline label was dropped in #250 — the
// chart's bottom edge conveys the zero level visually, so the explicit
// label was redundant chrome. Operates ANSI-aware on the post-scroll
// viewport output so labels stay pinned to the viewport's left edge
// regardless of horizontal scroll position.
//
// fade ∈ [0, 1] controls label visibility via labelFadeStyle. fade <= 0
// returns body unchanged.
func overlayYTicks(body string, chartH int, fade float64) string {
	if chartH < 5 || body == "" || fade <= 0 {
		return body
	}
	barsH, _ := chartLayout(chartH)

	lines := strings.Split(body, "\n")
	style := labelFadeStyle(fade)

	type tick struct {
		row   int
		label string
	}
	ticks := []tick{
		{0, "100%"},
		{barsH / 2, " 50%"},
	}
	for _, tk := range ticks {
		if tk.row >= len(lines) {
			continue
		}
		rendered := style.Render(tk.label)
		labelW := lipgloss.Width(rendered)
		lines[tk.row] = ansi.TruncateLeft(lines[tk.row], labelW, rendered)
	}

	// Legend: colored "5h" and "7d" labels on rows 1 and 2 (below 100% tick).
	legendItems := []struct {
		row   int
		label string
		color lipgloss.TerminalColor
	}{
		{1, " 5h", colorChartRemaining5h},
		{2, " 7d", colorChartRemaining7d},
	}
	for _, li := range legendItems {
		if li.row >= len(lines) {
			continue
		}
		rendered := labelFadeStyle(fade).Foreground(li.color).Render(li.label)
		labelW := lipgloss.Width(rendered)
		lines[li.row] = ansi.TruncateLeft(lines[li.row], labelW, rendered)
	}

	return strings.Join(lines, "\n")
}
