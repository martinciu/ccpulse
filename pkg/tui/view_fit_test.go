package tui

import (
	"fmt"
	"math"
	"path/filepath"
	"strings"
	"testing"
	"time"

	tea "github.com/charmbracelet/bubbletea"
	"github.com/charmbracelet/lipgloss"

	"github.com/martinciu/ccpulse/pkg/cache"
	"github.com/martinciu/ccpulse/pkg/parse"
	"github.com/martinciu/ccpulse/pkg/pricing"
	"github.com/martinciu/ccpulse/pkg/status"
)

// longModelLabel is a Bedrock/Vertex model id (44 chars) that overflows
// labelW at every width in fitWidths — models.Canonical only strips a
// trailing -YYYYMMDD, so ids in this shape are not folded any shorter
// (#475.2). Used in place of a 1-char label anywhere a breakdown row needs
// to genuinely exercise the box's label-truncation path.
const longModelLabel = "us.anthropic.claude-sonnet-4-5-20250929-v1:0"

// fitNow is a fixed clock for every matrix cell, so reset timers, chart
// windows, and seeded-cache timestamps line up deterministically.
var fitNow = time.Date(2026, 5, 24, 12, 0, 0, 0, time.UTC)

// fitWidths spans the narrow→wide regime called out in issue #321. Heights
// stay ≥ 20: below ~12 the chartHeight() floor of 5 makes the >=12-line
// composition unable to fit, which is outside the app's supported range.
var fitWidths = []int{60, 80, 100, 120, 160, 200}

// projFor returns a *status.Projection that lands deterministically on the
// target severityFor branch for the given bucket window. "none" is handled
// by the caller (nil Projections), so it is not produced here.
func projFor(sev string, window time.Duration) *status.Projection {
	switch sev {
	case "warmingUp":
		return &status.Projection{
			ElapsedMinutes: 5, SlopePctPerHour: 10,
			ProjectedPctAtReset: 50, Confidence: "low",
		}
	case "safe":
		return &status.Projection{
			ElapsedMinutes: 90, SlopePctPerHour: 4,
			ProjectedPctAtReset: 60, WillOverreach: false, Confidence: "ok",
		}
	case "watch":
		eta := int(window.Minutes() * 0.5) // > 10% of window → watch
		return &status.Projection{
			ElapsedMinutes: 90, SlopePctPerHour: 12,
			ProjectedPctAtReset: 130, WillOverreach: true,
			MinutesTo100Pct: &eta, Confidence: "ok",
		}
	case "danger":
		// <= 10% of window → danger
		eta := max(int(window.Minutes()*0.02), 1)
		return &status.Projection{
			ElapsedMinutes: 90, SlopePctPerHour: 40,
			ProjectedPctAtReset: 220, WillOverreach: true,
			MinutesTo100Pct: &eta, Confidence: "ok",
		}
	default:
		return nil
	}
}

// windowFor builds a status.Window whose burn-rate sides land on the named
// severity. sev=="none" leaves Projection nil so both sides render the
// no-data branch. has7d toggles the 7-day side between real values and the
// "(no data)" placeholder.
func windowFor(sev string, has7d bool) status.Window {
	w := status.Window{
		Percent:        43,
		MinutesToReset: new(137),
		CeilingLabel:   "max_20x",
	}
	if has7d {
		w.Has7d = true
		w.Percent7d = 17
		w.MinutesToReset7d = new(7200)
	}
	if sev != "none" {
		w.Projection = &status.Projections{FiveHour: projFor(sev, 5*time.Hour)}
		if has7d {
			w.Projection.SevenDay = projFor(sev, 7*24*time.Hour)
		}
	}
	return w
}

// buildFitModel constructs a deterministic, non-animating Model at the given
// size and state, driving a WindowSizeMsg through Update so the viewport gets
// real production geometry (not synthetic content). ReduceMotion + no ticks
// keep springActive false, so View() renders a steady frame.
func buildFitModel(c *cache.Cache, w, h int, win status.Window, unitIdx int, showHelp bool) Model {
	m := New(Deps{Cache: c, ReduceMotion: true})
	m.now = func() time.Time { return fitNow }
	m.window = win
	m.unitIdx = unitIdx
	m.showHelp = showHelp
	nm, _ := m.Update(tea.WindowSizeMsg{Width: w, Height: h})
	return nm.(Model)
}

// emptyFitCache opens a fresh, message-free cache so refreshChart is safe to
// call (avoids any nil-cache path) and the chart body renders the empty-state
// placeholder.
func emptyFitCache(t *testing.T) *cache.Cache {
	t.Helper()
	c, err := cache.Open(t.Context(), filepath.Join(t.TempDir(), "empty.db"))
	if err != nil {
		t.Fatalf("cache.Open: %v", err)
	}
	t.Cleanup(func() { c.Close() })
	return c
}

// seedFitCache opens a cache populated with ~200 assistant turns spanning the
// hours before fitNow, so refreshChart produces real bar/line content.
func seedFitCache(t *testing.T, now time.Time) *cache.Cache {
	t.Helper()
	c, err := cache.Open(t.Context(), filepath.Join(t.TempDir(), "state.db"))
	if err != nil {
		t.Fatalf("cache.Open: %v", err)
	}
	t.Cleanup(func() { c.Close() })
	hist, err := pricing.Load()
	if err != nil {
		t.Fatalf("pricing.Load: %v", err)
	}
	msgs := make([]parse.Message, 200)
	for i := range msgs {
		msgs[i] = parse.Message{
			SessionID:    "s1",
			ProjectSlug:  "slug-a",
			Model:        "claude-opus-4-7",
			Timestamp:    now.Add(time.Duration(-i*15) * time.Minute),
			InputTokens:  int64(1000 + i*100),
			OutputTokens: int64(500 + i*50),
		}
	}
	if err := c.InsertMessages(t.Context(), msgs, hist); err != nil {
		t.Fatalf("InsertMessages: %v", err)
	}
	return c
}

// TestViewFitsTerminal_HeaderStates stresses the fixed-geometry header box
// (where #318/#320 broke) across width × severity × 7d × showHelp. The header
// is rendered in both help and non-help modes, so showHelp is on this axis.
func TestViewFitsTerminal_HeaderStates(t *testing.T) {
	t.Parallel()
	// Subtests run serially (no t.Parallel inside t.Run): they share a
	// read-only cache, so they'd be safe to parallelize, but serial
	// execution keeps the matrix's failure output ordered and avoids
	// interleaved View() dumps. Same applies to _ChartBody/_HelpOverlay.
	cEmpty := emptyFitCache(t)
	severities := []string{"none", "warmingUp", "safe", "watch", "danger"}
	for _, w := range fitWidths {
		for _, h := range []int{20, 40} {
			for _, sev := range severities {
				for _, has7d := range []bool{true, false} {
					for _, showHelp := range []bool{false, true} {
						name := fitName(w, h, sev, has7d, showHelp)
						t.Run(name, func(t *testing.T) {
							m := buildFitModel(cEmpty, w, h, windowFor(sev, has7d), int(chartUnitCost), showHelp)
							assertFits(t, m)
						})
					}
				}
			}
		}
	}
}

// fitName builds a stable, greppable subtest name.
func fitName(w, h int, sev string, has7d, showHelp bool) string {
	d7 := "no7d"
	if has7d {
		d7 = "7d"
	}
	n := fmt.Sprintf("w%d_h%d_%s_%s", w, h, sev, d7)
	if showHelp {
		n += "_help"
	}
	return n
}

// assertFits checks the coarse whole-View height invariant and dumps the
// rendered view on failure so the over-growing region is eyeballable.
func assertFits(t *testing.T, m Model) {
	t.Helper()
	v := m.View()
	if got := lipgloss.Height(v); got > m.h {
		t.Errorf("View() rendered %d lines, exceeds terminal height %d (w=%d)\n%s", got, m.h, m.w, v)
	}
}

// TestViewFitsTerminal_ChartBody exercises the viewport-clipped chart body
// across width × height × cache × unit. The body is clipped to chartHeight()
// by construction, so this is a sanity backstop confirming no render path
// (bar for cost/tokens, line for remaining; empty vs populated) adds height.
func TestViewFitsTerminal_ChartBody(t *testing.T) {
	t.Parallel()
	cEmpty := emptyFitCache(t)
	cFull := seedFitCache(t, fitNow)
	win := windowFor("safe", true)
	units := []struct {
		name string
		idx  int
	}{
		{"cost", int(chartUnitCost)},
		{"tokens", int(chartUnitTokens)},
		{"remaining", int(chartUnitRemaining)},
	}
	for _, w := range fitWidths {
		for _, h := range []int{20, 40, 60} {
			for _, cacheState := range []struct {
				name string
				c    *cache.Cache
			}{{"empty", cEmpty}, {"populated", cFull}} {
				for _, u := range units {
					name := fmt.Sprintf("w%d_h%d_%s_%s", w, h, cacheState.name, u.name)
					t.Run(name, func(t *testing.T) {
						m := buildFitModel(cacheState.c, w, h, win, u.idx, false)
						assertFits(t, m)
					})
				}
			}
		}
	}
}

// TestViewFitsTerminal_HelpOverlay confirms the full-help overlay body (which
// is NOT viewport-clipped) fits the terminal across width × height at the
// smallest supported heights.
func TestViewFitsTerminal_HelpOverlay(t *testing.T) {
	t.Parallel()
	cEmpty := emptyFitCache(t)
	win := windowFor("safe", true)
	for _, w := range fitWidths {
		for _, h := range []int{20, 40, 60} {
			name := fmt.Sprintf("w%d_h%d", w, h)
			t.Run(name, func(t *testing.T) {
				m := buildFitModel(cEmpty, w, h, win, int(chartUnitCost), true)
				assertFits(t, m)
			})
		}
	}
}

func TestViewFitsWithScopedLimits(t *testing.T) {
	t.Parallel()
	// A scoped-limit row grows the header box by one line; chartHeight and
	// breakdownTargetHeight must both absorb it or the frame overflows m.h.
	for _, n := range []int{1, 2} {
		for _, h := range []int{24, 30, 40} {
			name := fmt.Sprintf("n%d_h%d", n, h)
			t.Run(name, func(t *testing.T) {
				m := newScopedTestModel(t, 100, h, n)
				m.viewport.Width = m.chartWidth()
				m.viewport.Height = m.chartHeight()
				assertFits(t, m)
			})
		}
	}
}

// TestViewFitsWithScopedLimits_ProjectsBox extends the scoped-limit sweep to
// exercise breakdownTargetHeight's headerContentRows-derived overhead
// (viewport.go:224) with the projects box visible and populated. The sweep
// above runs with breakdown default-none and no breakdownRows, so it never
// touches that path — reintroducing the flat `m.h - 7` there alone (the
// pre-#463 formula, still pinned with zero scoped limits by
// TestView_DuringSlide_HeightConservedRealBorder) would pass the whole
// suite. Follows production's re-sync order: set breakdown/breakdownRows
// first, then viewport.Height = chartHeight() last, same as handleWindowSize.
func TestViewFitsWithScopedLimits_ProjectsBox(t *testing.T) {
	t.Parallel()
	for _, n := range []int{1, 2} {
		for _, h := range []int{24, 30} {
			name := fmt.Sprintf("n%d_h%d", n, h)
			t.Run(name, func(t *testing.T) {
				m := newScopedTestModel(t, 100, h, n)
				m.breakdown = breakdownProjects
				for range 3 {
					m.breakdownRows = append(m.breakdownRows, breakdownRow{Label: longModelLabel})
				}
				m.viewport.Width = m.chartWidth()
				m.viewport.Height = m.chartHeight()
				assertFits(t, m)
			})
		}
	}
}

// TestProjectsTargetHeight_WithScopedRows pins breakdownTargetHeight's avail
// computation (viewport.go:224) once scoped-limit rows have grown
// headerContentRows() above its 0-scoped baseline of 2. The coarse "does it
// fit" check in TestViewFitsWithScopedLimits_ProjectsBox can't distinguish the
// correct avail (m.h - 5 - headerContentRows()) from the flat pre-#463
// `m.h - 7` at every n/h/aggs combination — breakdownMaxRows and chartHeight's
// own 5-row floor absorb small discrepancies — so this pins the exact
// returned height instead, with enough aggs that the avail/2 cap binds and
// the two formulas' 1-row difference becomes visible in the return value.
func TestProjectsTargetHeight_WithScopedRows(t *testing.T) {
	t.Parallel()
	m := newScopedTestModel(t, 100, 24, 2) // headerContentRows() == 4
	m.breakdown = breakdownProjects
	for range 8 { // enough that `needed` exceeds avail/2, so the cap binds
		m.breakdownRows = append(m.breakdownRows, breakdownRow{Label: longModelLabel})
	}
	avail := m.h - 5 - m.headerContentRows()
	cols := breakdownCellCols(m.w)
	needed := 3 + (len(m.breakdownRows)+cols-1)/cols
	want := min(needed, min(avail/2, breakdownMaxRows))
	if got := m.breakdownTargetHeight(); got != want {
		t.Errorf("breakdownTargetHeight() = %d, want %d (avail=%d cols=%d needed=%d)",
			got, want, avail, cols, needed)
	}
}

func TestHeaderContentRows(t *testing.T) {
	for _, tt := range []struct{ n, want int }{{0, 2}, {1, 3}, {2, 4}} {
		m := newScopedTestModel(t, 100, 40, tt.n)
		if got := m.headerContentRows(); got != tt.want {
			t.Errorf("n=%d: headerContentRows = %d, want %d", tt.n, got, tt.want)
		}
	}
}

// TestRenderBreakdownBox_LongLabelHeightConserved pins #475.2: a label wider
// than the cell's labelW must truncate (Inline(true) + MaxWidth), never
// wrap, or the box renders taller than the declared height and breaks
// View()'s per-frame height-conservation invariant that assertFits checks
// above. Verified failing before the fix at w=120/160/200 with 6 rows of
// longModelLabel; must render exactly the declared height at every width in
// fitWidths and every height the box actually occupies (4: minimum
// title+body shell, up to breakdownMaxRows).
func TestRenderBreakdownBox_LongLabelHeightConserved(t *testing.T) {
	rows := make([]breakdownRow, 6)
	for i := range rows {
		rows[i] = breakdownRow{Label: longModelLabel, CostUSD: float64(100 - i), Tokens: 1000, CostPct: 10}
	}
	for _, w := range fitWidths {
		for _, h := range []int{4, 5, 6, 8, 12} {
			t.Run(fmt.Sprintf("w%d_h%d", w, h), func(t *testing.T) {
				got := renderBreakdownBox(breakdownModelsTitle, rows, w, h)
				if height := lipgloss.Height(got); height != h {
					t.Errorf("renderBreakdownBox(w=%d, h=%d) rendered height %d, want exactly %d\n%s",
						w, h, height, h, got)
				}
			})
		}
	}
}

// c1CSI, del, and bidiRLO are built from their code points rather than
// embedded as literal characters in source — keeps the test file free of
// raw control/bidi bytes while still exercising the exact runes #475.35
// called out: U+009B (single-byte C1 CSI), U+007F (DEL), and U+202E
// (RIGHT-TO-LEFT OVERRIDE).
const (
	c1CSI   = rune(0x9b)
	del     = rune(0x7f)
	bidiRLO = rune(0x202e)
)

// TestBreakdownCell_StripsControlChars pins #475.10: messages.model is
// written verbatim from on-disk JSONL with no validation and flows into
// breakdownCell's Render(r.Label) call. lipgloss Width/MaxWidth treat ANSI
// escapes as zero-width, so without sanitizing at the render boundary,
// control bytes survive into the painted cell — an unterminated SGR would
// recolor every row below the box, a bare \a would ring the terminal bell,
// and a bare \r would overwrite the box's left border. Confirmed present
// before the fix; must be absent from the rendered cell after it.
//
// The case set covers more than the original C0 trio (#475.35): a narrower
// implementation such as `if r < 0x20 { return -1 }` would pass a C0-only
// test while letting U+009B (single-byte C1 CSI), U+007F (DEL), and
// U+202E (bidi override) through — each of those can retarget rendering
// or reorder displayed text just as effectively as an ESC sequence.
func TestBreakdownCell_StripsControlChars(t *testing.T) {
	cases := []struct {
		name  string
		label string
		bad   rune
	}{
		{"ansi_color", "claude-\x1b[31mopus\x1b[0m-4-5", '\x1b'},
		{"osc_bell", "\x1b]0;pwned\aclaude-opus-4-5", '\a'},
		{"carriage_return", "claude-opus\r4-5", '\r'},
		{"line_feed", "claude-opus\n4-5", '\n'},
		{"c1_csi", "claude-" + string(c1CSI) + "31mopus", c1CSI},
		{"del", "claude-opus" + string(del) + "4-5", del},
		{"bidi_override", "claude-opus" + string(bidiRLO) + "4-5", bidiRLO},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			r := breakdownRow{Label: tc.label, CostUSD: 1, Tokens: 100, CostPct: 10}
			rendered := breakdownCell(r, 60)
			if strings.ContainsRune(rendered, tc.bad) {
				t.Errorf("breakdownCell(%q) retained control rune %U in rendered output: %q",
					tc.label, tc.bad, rendered)
			}
		})
	}
}

// TestBreakdownCell_OverflowValuesHeightConserved pins #475.29/#475.30/#475.31:
// the cost/tokens/pct slots must cap an over-wide rendered value instead of
// wrapping the cell, and CostPct must be clamped (including NaN, which
// Go's min/max builtins do NOT bound: min(100, NaN) is NaN) before it reaches
// the pct slot. Every case below was measured to overflow breakdownCell(row,
// 48) into 2–5 lines before the MaxWidth(N).Inline(true) treatment landed on
// all three slots (#475.31) and the NaN-safe clamp landed in breakdownCell
// (#475.30). The +/-1e16 CostPct cases are fed straight to the renderer
// rather than produced via a real ProjectAggregate: the renderer is the
// layer required to hold the invariant regardless of which aggregate kind
// produced the row (#475.29), and both cache-layer clamps (models.go,
// projects.go) are covered by their own package's tests.
func TestBreakdownCell_OverflowValuesHeightConserved(t *testing.T) {
	cases := []struct {
		name string
		row  breakdownRow
	}{
		{"cost_100000", breakdownRow{Label: "x", CostUSD: 100000, Tokens: 1000, CostPct: 50}},
		{"tokens_maxint64", breakdownRow{Label: "x", CostUSD: 1, Tokens: math.MaxInt64, CostPct: 50}},
		{"pct_1e16", breakdownRow{Label: "x", CostUSD: 1, Tokens: 1000, CostPct: 1e16}},
		{"pct_neg_1e16", breakdownRow{Label: "x", CostUSD: 1, Tokens: 1000, CostPct: -1e16}},
		{"pct_nan", breakdownRow{Label: "x", CostUSD: 1, Tokens: 1000, CostPct: math.NaN()}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := breakdownCell(tc.row, minCellW)
			if h := lipgloss.Height(got); h != 1 {
				t.Errorf("breakdownCell(%+v, %d) rendered height %d, want exactly 1\n%q",
					tc.row, minCellW, h, got)
			}

			// Exercise the full box too, at every width in fitWidths, so the
			// box-level invariant (renderBreakdownBox's doc comment: "always
			// exactly `height` rows") holds end-to-end and not just for the
			// isolated cell.
			const boxH = 8
			for _, w := range fitWidths {
				box := renderBreakdownBox(breakdownModelsTitle, []breakdownRow{tc.row}, w, boxH)
				if h := lipgloss.Height(box); h != boxH {
					t.Errorf("renderBreakdownBox(w=%d, h=%d) with %s rendered height %d, want exactly %d\n%s",
						w, boxH, tc.name, h, boxH, box)
				}
			}
		})
	}
}

// TestBreakdownCell_ExactOutput pins breakdownCell's exact output, escapes
// included, so a change to how the cost/tokens/pct slots are padded and
// capped must stay byte-identical (#478). The goldens were captured from
// the lipgloss slot renders before they were replaced with fmt verbs; update
// them only for an intended output change, and a refactor of the slot
// formatting must pass them unmodified. Runs under withForcedColor so a
// colour profile is active: any styling a slot picked up would show up as
// escapes.
// Not parallel: withForcedColor mutates the global renderer.
func TestBreakdownCell_ExactOutput(t *testing.T) {
	withForcedColor(t)
	cases := []struct {
		name string
		row  breakdownRow
		w    int
		want string
	}{
		{"cost_100000", breakdownRow{Label: "x", CostUSD: 100000, Tokens: 1000, CostPct: 50}, minCellW, "x                            $100,00    1k   50%"},
		{"tokens_maxint64", breakdownRow{Label: "x", CostUSD: 1, Tokens: math.MaxInt64, CostPct: 50}, minCellW, "x                                 $1  9223   50%"},
		{"pct_1e16", breakdownRow{Label: "x", CostUSD: 1, Tokens: 1000, CostPct: 1e16}, minCellW, "x                                 $1    1k  100%"},
		{"pct_neg_1e16", breakdownRow{Label: "x", CostUSD: 1, Tokens: 1000, CostPct: -1e16}, minCellW, "x                                 $1    1k    0%"},
		{"pct_nan", breakdownRow{Label: "x", CostUSD: 1, Tokens: 1000, CostPct: math.NaN()}, minCellW, "x                                 $1    1k    0%"},
		{"cost_inf", breakdownRow{Label: "x", CostUSD: math.Inf(1), Tokens: 1000, CostPct: 50}, minCellW, "x                             $+InfG    1k   50%"},
		{"cost_nan", breakdownRow{Label: "x", CostUSD: math.NaN(), Tokens: 1000, CostPct: 50}, minCellW, "x                               $NaN    1k   50%"},
		{"sub_dollar", breakdownRow{Label: "ccpulse", CostUSD: 0.45, Tokens: 12340, CostPct: 37.4}, minCellW, "ccpulse                        $0.45   12k   37%"},
		{"grouped_cost", breakdownRow{Label: "main-project", CostUSD: 1234.4, Tokens: 1_500_000, CostPct: 62.6}, minCellW, "main-project                  $1,234    2M   63%"},
		{"wide_label", breakdownRow{Label: "プロジェクト-ccpulse", CostUSD: 12.5, Tokens: 999, CostPct: 5}, minCellW, "プロジェクト-ccpulse             $13   999    5%"},
		{"narrow_w20", breakdownRow{Label: "ccpulse", CostUSD: 0.45, Tokens: 12340, CostPct: 37.4}, 20, "ccp  $0.45   12k   3"},
		{"long_label", breakdownRow{Label: "a-very-long-project-label-that-overflows", CostUSD: 1, Tokens: 1000, CostPct: 50}, minCellW, "a-very-long-project-label-th      $1    1k   50%"},
		{"pct_half", breakdownRow{Label: "x", CostUSD: 1, Tokens: 1000, CostPct: 0.5}, minCellW, "x                                 $1    1k    1%"},
		{"cost_slot_exact", breakdownRow{Label: "x", CostUSD: 12345, Tokens: 1000, CostPct: 50}, minCellW, "x                            $12,345    1k   50%"},
		{"tokens_slot_exact", breakdownRow{Label: "x", CostUSD: 1, Tokens: 472_000, CostPct: 50}, minCellW, "x                                 $1  472k   50%"},
		{"zero", breakdownRow{Label: "x", CostUSD: 0, Tokens: 0, CostPct: 0}, minCellW, "x                                 $0     0    0%"},
		{"cost_neg_inf", breakdownRow{Label: "x", CostUSD: math.Inf(-1), Tokens: -5, CostPct: 50}, minCellW, "x                                 $0     0   50%"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := breakdownCell(tc.row, tc.w); got != tc.want {
				t.Errorf("breakdownCell(%+v, %d)\n got %q\nwant %q", tc.row, tc.w, got, tc.want)
			}
		})
	}
}
