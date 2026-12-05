package tui

import (
	"math"
	"strconv"
	"strings"
)

// niceCeilingFloat returns the smallest "nice" value >= peak from the
// sequence {1, 2, 3, 5, 7, 10} × 10^k. The 10 stop is the same value
// as 1 × 10^(k+1) — listing it explicitly keeps the switch flat.
// Companion to niceFloorFloat: callers use niceCeiling for the chart's
// Y-axis top (so labels live on exact rows) and niceFloor when they
// want the largest nice value not exceeding the data.
//
// Returns 0 when peak <= 0 so callers can guard the overlay write.
func niceCeilingFloat(peak float64) float64 {
	if peak <= 0 {
		return 0
	}
	mag := math.Pow10(int(math.Floor(math.Log10(peak))))
	norm := peak / mag
	var nice float64
	switch {
	case norm <= 1.0:
		nice = 1.0
	case norm <= 2.0:
		nice = 2.0
	case norm <= 3.0:
		nice = 3.0
	case norm <= 5.0:
		nice = 5.0
	case norm <= 7.0:
		nice = 7.0
	default:
		nice = 10.0
	}
	return nice * mag
}

// niceFloorFloat returns the largest "nice" value <= peak from the
// sequence {1, 2, 3, 5, 7} × 10ᵏ, where k may be negative to support
// sub-1 peaks (cost-mode shows e.g. $0.45 buckets). The integer-only
// mantissa set keeps formatTokenCount labels integer-shaped (no
// "7.5k" / "2.5M"). Returns 0 when peak <= 0 so callers can guard
// the overlay write.
func niceFloorFloat(peak float64) float64 {
	if peak <= 0 {
		return 0
	}
	mag := math.Pow10(int(math.Floor(math.Log10(peak))))
	norm := peak / mag
	var nice float64
	switch {
	case norm >= 7.0:
		nice = 7.0
	case norm >= 5.0:
		nice = 5.0
	case norm >= 3.0:
		nice = 3.0
	case norm >= 2.0:
		nice = 2.0
	default:
		nice = 1.0
	}
	return nice * mag
}

// formatTokenCount renders an int64 token count compactly with a k/M/G
// suffix, suitable for the Y label and other in-chart annotations.
// Always returns an integer label (no fractional digits). Pair with
// niceCeilingFloat so the integer-rounded label exactly matches its row.
//
//	n <= 0       -> "0"
//	n < 1000     -> raw integer
//	n < 1e6      -> rounded thousands with "k" (e.g. "75k", "100k")
//	n < 1e9      -> rounded millions with "M" (e.g. "50M", "1M")
//	n >= 1e9     -> rounded billions with "G" (e.g. "1G", "9G")
func formatTokenCount(n int64) string {
	if n <= 0 {
		return "0"
	}
	if n < 1000 {
		return strconv.FormatInt(n, 10)
	}
	if n < 1_000_000 {
		return strconv.FormatFloat(float64(n)/1000, 'f', 0, 64) + "k"
	}
	if n < 1_000_000_000 {
		return strconv.FormatFloat(float64(n)/1_000_000, 'f', 0, 64) + "M"
	}
	return strconv.FormatFloat(float64(n)/1_000_000_000, 'f', 0, 64) + "G"
}

// formatUnitValue renders v in the active unit's compact Y-label form.
// Tokens use the existing k/M suffix shape (mirroring formatTokenCount).
// Cost prefixes "$" and keeps two decimals only for sub-dollar values
// (e.g. "$0.45"); otherwise integer dollars with a k/M suffix above
// 1000. The 5-col Y-label slot is respected — "$0.45" is exactly 5 cols.
func formatUnitValue(v float64, unit chartUnit) string {
	switch unit {
	case chartUnitCost:
		if v <= 0 {
			return "$0"
		}
		if v < 1 {
			return "$" + strconv.FormatFloat(v, 'f', 2, 64)
		}
		if v < 1000 {
			return "$" + strconv.FormatFloat(v, 'f', 0, 64)
		}
		if v < 1_000_000 {
			return "$" + strconv.FormatFloat(v/1000, 'f', 0, 64) + "k"
		}
		if v < 1_000_000_000 {
			return "$" + strconv.FormatFloat(v/1_000_000, 'f', 0, 64) + "M"
		}
		return "$" + strconv.FormatFloat(v/1_000_000_000, 'f', 0, 64) + "G"
	default: // chartUnitTokens
		// Reuse formatTokenCount's exact behaviour by casting to int64.
		return formatTokenCount(int64(v))
	}
}

// compactSuffix indexes magnitude suffixes for in-bar numbers (#308).
var compactSuffix = [...]string{"", "k", "M", "G"}

// scaleCompact reduces v (>= 0) to a mantissa and a compactSuffix index by
// repeatedly dividing by 1000. The mantissa is in [0, 1000) before the
// caller's rounding.
func scaleCompact(v float64) (float64, int) {
	exp := 0
	for v >= 1000 && exp < len(compactSuffix)-1 {
		v /= 1000
		exp++
	}
	return v, exp
}

// roundCompact rounds mantissa to dec decimals at the given exp, carrying to
// the next magnitude when rounding reaches 1000 (e.g. 999.6 with dec=0 -> "1"
// at exp+1). Returns the formatted mantissa (trailing ".0" trimmed) and the
// final exp.
func roundCompact(mantissa float64, exp, dec int) (string, int) {
	for {
		p := math.Pow10(dec)
		r := math.Round(mantissa*p) / p
		if r >= 1000 && exp < len(compactSuffix)-1 {
			mantissa, exp = r/1000, exp+1
			continue
		}
		s := strconv.FormatFloat(r, 'f', dec, 64)
		if dec > 0 {
			s = strings.TrimSuffix(strings.TrimRight(s, "0"), ".")
		}
		return s, exp
	}
}

// groupThousands renders n in base 10 with comma thousands separators
// (e.g. 12340 -> "12,340"). Used by formatBarValue for the full-number
// 24h bar labels below the M threshold (#324). Hand-rolled to avoid
// promoting golang.org/x/text from an indirect to a direct dependency.
func groupThousands(n int64) string {
	neg := n < 0
	s := strconv.FormatInt(n, 10)
	if neg {
		s = s[1:] // strip leading '-'; re-added below
	}
	if len(s) > 3 {
		var b strings.Builder
		pre := len(s) % 3
		if pre > 0 {
			b.WriteString(s[:pre])
			b.WriteByte(',')
		}
		for i := pre; i < len(s); i += 3 {
			b.WriteString(s[i : i+3])
			if i+3 < len(s) {
				b.WriteByte(',')
			}
		}
		s = b.String()
	}
	if neg {
		return "-" + s
	}
	return s
}

// compactSig3 renders v (>= 1e6) as a 3-significant-figure mantissa plus an
// M/G suffix: 2 decimals in [1,10) ("1.23M"), 1 in [10,100) ("12.3M"), 0 in
// [100,1000) ("123M"), with trailing zeros trimmed and magnitude carry
// ("999.6M" -> "1G"). Used only for the 24h bar's M/G safety band (#324).
func compactSig3(v float64) string {
	mant, exp := scaleCompact(v)
	dec := 0
	switch {
	case mant < 10:
		dec = 2
	case mant < 100:
		dec = 1
	}
	s, exp := roundCompact(mant, exp, dec)
	return s + compactSuffix[exp]
}

// formatBarValue renders v as the compact in-bar label for the active unit
// (#308, precision reworked in #324). Below 1,000,000 the full value is shown
// with thousands separators — cost as whole dollars ("$1,234"), with cents for
// sub-dollar amounts ("$0.45"), tokens as a full integer ("12,340"). At or
// above 1,000,000 a 3-significant-figure M/G suffix is used ("1.23M", "1.2G");
// for cost this is a practically-unreachable safety net. Every label fits the
// 24h BarWidth (10 cols). Distinct from formatUnitValue (the 5-col Y-axis
// label), which keeps the k/M compact form because its slot can't fit a full
// number.
func formatBarValue(v float64, unit chartUnit) string {
	if unit == chartUnitCost {
		switch {
		case v <= 0:
			return "$0"
		case v < 1:
			return "$" + strconv.FormatFloat(v, 'f', 2, 64)
		}
		d := math.Round(v)
		if d < 1_000_000 {
			return "$" + groupThousands(int64(d))
		}
		return "$" + compactSig3(d)
	}
	// tokens
	if v <= 0 {
		return "0"
	}
	n := math.Round(v)
	if n < 1_000_000 {
		return groupThousands(int64(n))
	}
	return compactSig3(n)
}
