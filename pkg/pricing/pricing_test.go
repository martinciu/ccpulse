package pricing

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io/fs"
	"math"
	"strings"
	"testing"
	"time"

	"github.com/martinciu/ccpulse/pkg/parse"
)

func TestLoadEmbedded(t *testing.T) {
	h, err := Load()
	if err != nil {
		t.Fatal(err)
	}
	tab := h.Latest()
	if tab.Version == "" {
		t.Error("Version empty")
	}
	op, ok := tab.Models["claude-opus-4-7"]
	if !ok {
		t.Fatal("opus-4-7 missing")
	}
	if op.InputPerMtok <= 0 {
		t.Errorf("input_per_mtok = %v", op.InputPerMtok)
	}
}

func TestCostFor(t *testing.T) {
	h, _ := Load()
	tab := h.Latest()
	m := parse.Message{
		Model:              "claude-opus-4-7",
		InputTokens:        1_000_000, // 1 Mtok
		OutputTokens:       0,
		CacheReadTokens:    0,
		CacheWrite5mTokens: 0,
		CacheWrite1hTokens: 0,
	}
	cost, unknown := tab.CostFor(m)
	if unknown {
		t.Fatal("opus-4-7 should be known")
	}
	want := tab.Models["claude-opus-4-7"].InputPerMtok
	if cost != want {
		t.Errorf("cost = %v, want %v", cost, want)
	}
}

func TestCostForUnknown(t *testing.T) {
	h, _ := Load()
	tab := h.Latest()
	m := parse.Message{Model: "claude-future-9-9", InputTokens: 100}
	cost, unknown := tab.CostFor(m)
	if !unknown {
		t.Error("expected unknown=true")
	}
	if cost != 0 {
		t.Errorf("cost = %v, want 0", cost)
	}
}

// TestTable_CostFor_LongContextTier pins tier selection on a constructed
// Table. Every rate is distinct per field, so pricing a token kind at the
// wrong field's rate (or the wrong tier) shows up as a cost mismatch.
func TestTable_CostFor_LongContextTier(t *testing.T) {
	t.Parallel()

	tab := Table{Version: "t", Currency: "USD", Models: map[string]ModelRate{
		"tiered": {
			InputPerMtok: 1, OutputPerMtok: 2, CacheReadPerMtok: 3, CacheWrite5mPerMtok: 4, CacheWrite1hPerMtok: 5,
			LongContext: LongContextRate{
				OverPromptTokens: 100_000,
				InputPerMtok:     10, OutputPerMtok: 20, CacheReadPerMtok: 30, CacheWrite5mPerMtok: 40, CacheWrite1hPerMtok: 50,
			},
		},
		"flat": {InputPerMtok: 1, OutputPerMtok: 2, CacheReadPerMtok: 3, CacheWrite5mPerMtok: 4, CacheWrite1hPerMtok: 5},
	}}
	tests := []struct {
		name                    string
		model                   string
		in, out, cr, cw5m, cw1h int64
		want                    float64
	}{
		{"exactly at threshold stays base", "tiered", 100_000, 0, 0, 0, 0, 0.1},
		{"one over threshold goes long", "tiered", 100_001, 0, 0, 0, 0, 1.00001},
		{"cache read counts toward prompt", "tiered", 1, 0, 100_000, 0, 0, 3.00001},
		{"5m cache write counts toward prompt", "tiered", 1, 0, 0, 100_000, 0, 4.00001},
		{"1h cache write counts toward prompt", "tiered", 1, 0, 0, 0, 100_000, 5.00001},
		{"output does not count toward prompt", "tiered", 50_000, 200_000, 0, 0, 0, 0.45},
		{"output billed at long rate when long", "tiered", 100_001, 1_000_000, 0, 0, 0, 21.00001},
		{"untiered model ignores prompt size", "flat", 1_000_000, 0, 0, 0, 0, 1.0},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			m := parse.Message{
				Model:              tt.model,
				InputTokens:        tt.in,
				OutputTokens:       tt.out,
				CacheReadTokens:    tt.cr,
				CacheWrite5mTokens: tt.cw5m,
				CacheWrite1hTokens: tt.cw1h,
			}
			got, unknown := tab.CostFor(m)
			if unknown {
				t.Fatal("unknown = true, want false")
			}
			if math.Abs(got-tt.want) > 1e-9 {
				t.Errorf("cost = %v, want %v", got, tt.want)
			}
		})
	}
}

func TestHistory_Load_AllEmbedded(t *testing.T) {
	h, err := Load()
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	versions := h.Versions()
	if len(versions) < 2 {
		t.Fatalf("expected at least 2 history entries, got %d: %v", len(versions), versions)
	}
	for i := 1; i < len(versions); i++ {
		if versions[i-1] >= versions[i] {
			t.Errorf("Versions() not strictly ascending: %v", versions)
		}
	}
}

// TestHistory_EmbeddedSnapshotsWellFormed guards the embedded snapshots against
// silent drift. The pricing-drift workflow resolves the effective snapshot by
// filename while Load() resolves it by the "version" field, so the two must
// agree. encoding/json also tolerates unknown fields and keeps the last value
// of a duplicated key, so each file is decoded strictly and token-walked for
// duplicate keys at every depth.
func TestHistory_EmbeddedSnapshotsWellFormed(t *testing.T) {
	files, err := fs.ReadDir(historyFS, "history")
	if err != nil {
		t.Fatalf("ReadDir: %v", err)
	}
	for _, f := range files {
		if f.IsDir() {
			continue
		}
		t.Run(f.Name(), func(t *testing.T) {
			b, err := fs.ReadFile(historyFS, "history/"+f.Name())
			if err != nil {
				t.Fatalf("ReadFile: %v", err)
			}

			var tab Table
			dec := json.NewDecoder(bytes.NewReader(b))
			dec.DisallowUnknownFields()
			if err := dec.Decode(&tab); err != nil {
				t.Errorf("strict decode: %v", err)
			}
			if got := tab.Version + ".json"; got != f.Name() {
				t.Errorf("version %q implies filename %q, want %q", tab.Version, got, f.Name())
			}
			if _, err := time.Parse("2006-01-02", tab.Version); err != nil {
				t.Errorf("version %q is not a YYYY-MM-DD date: %v", tab.Version, err)
			}
			if err := findDuplicateKey(json.NewDecoder(bytes.NewReader(b)), "$"); err != nil {
				t.Error(err)
			}
			// An explicit empty "long_context": {} decodes to the zero value
			// and would load as untiered; parseTable tolerates it, so guard
			// the build-time data here.
			var raw struct {
				Models map[string]map[string]json.RawMessage `json:"models"`
			}
			if err := json.Unmarshal(b, &raw); err != nil {
				t.Fatalf("raw decode: %v", err)
			}
			for name, fields := range raw.Models {
				if _, ok := fields["long_context"]; ok && tab.Models[name].LongContext == (LongContextRate{}) {
					t.Errorf("model %q: explicit long_context decodes to the zero value (empty block?)", name)
				}
			}
		})
	}
}

// findDuplicateKey consumes one JSON value from dec and returns an error naming
// the first object key (exact, case-sensitive match) that repeats within the
// same object, together with its path. Each object gets a fresh seen-set.
func findDuplicateKey(dec *json.Decoder, path string) error {
	tok, err := dec.Token()
	if err != nil {
		return fmt.Errorf("token at %s: %w", path, err)
	}
	delim, ok := tok.(json.Delim)
	if !ok {
		return nil // scalar
	}
	switch delim {
	case '{':
		seen := map[string]bool{}
		for dec.More() {
			kt, err := dec.Token()
			if err != nil {
				return fmt.Errorf("key at %s: %w", path, err)
			}
			key, _ := kt.(string)
			if seen[key] {
				return fmt.Errorf("duplicate key %q in object at %s", key, path)
			}
			seen[key] = true
			if err := findDuplicateKey(dec, path+"."+key); err != nil {
				return err
			}
		}
	case '[':
		for i := 0; dec.More(); i++ {
			if err := findDuplicateKey(dec, fmt.Sprintf("%s[%d]", path, i)); err != nil {
				return err
			}
		}
	}
	if _, err := dec.Token(); err != nil { // closing delimiter
		return fmt.Errorf("closing delimiter at %s: %w", path, err)
	}
	return nil
}

func TestHistory_Latest(t *testing.T) {
	h, err := Load()
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	latest := h.Latest()
	versions := h.Versions()
	if latest.Version != versions[len(versions)-1] {
		t.Errorf("Latest().Version = %q, want last of Versions() = %q", latest.Version, versions[len(versions)-1])
	}
	if latest.Currency != "USD" {
		t.Errorf("Latest().Currency = %q, want USD", latest.Currency)
	}
}

func TestParseTable(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name             string
		data             string
		wantErr          string  // substring to look for in err.Error(); empty means expect nil error
		wantVer          string  // expected Table.Version when no error
		wantModelKey     string  // if non-empty, assert tab.Models has this key
		wantInputPerMtok float64 // expected InputPerMtok for wantModelKey
		wantLongInput    float64 // if non-zero, expected LongContext.InputPerMtok for wantModelKey
		wantUntiered     bool    // if true, assert LongContext for wantModelKey is the zero value
	}{
		{
			name:    "usd_accepted",
			data:    `{"version":"test","currency":"USD","models":{"claude-x":{"input_per_mtok":5,"output_per_mtok":25,"cache_read_per_mtok":0.5,"cache_write_5m_per_mtok":6.25,"cache_write_1h_per_mtok":10}}}`,
			wantVer: "test",
		},
		{
			name:    "empty_models_rejected",
			data:    `{"version":"test","currency":"USD","models":{}}`,
			wantErr: "no models",
		},
		{
			// A misspelled "models" key decodes to a nil map — the whole
			// table would silently price every message unknown.
			name:    "missing_models_key_rejected",
			data:    `{"version":"test","currency":"USD","modles":{"claude-x":{"input_per_mtok":5}}}`,
			wantErr: "no models",
		},
		{
			name:             "happy_path_with_models",
			data:             `{"version":"test","currency":"USD","models":{"claude-opus-4-7":{"input_per_mtok":5,"output_per_mtok":25,"cache_read_per_mtok":0.5,"cache_write_5m_per_mtok":6.25,"cache_write_1h_per_mtok":10}}}`,
			wantVer:          "test",
			wantModelKey:     "claude-opus-4-7",
			wantInputPerMtok: 5,
		},
		{
			name:    "non_usd_rejected",
			data:    `{"version":"test","currency":"EUR","models":{}}`,
			wantErr: `unsupported currency "EUR" (expected USD)`,
		},
		{
			name:    "missing_currency_rejected",
			data:    `{"version":"test","models":{}}`,
			wantErr: `unsupported currency "" (expected USD)`,
		},
		{
			name:    "missing_version_rejected",
			data:    `{"currency":"USD","models":{}}`,
			wantErr: "missing version field",
		},
		{
			name:    "malformed_json_rejected",
			data:    `{not json`,
			wantErr: "unmarshal:",
		},
		{
			// cache_read_per_mtok key is absent entirely: encoding/json leaves
			// it at the float64 zero value, indistinguishable from an explicit
			// 0 — parseTable must reject it rather than silently pricing the
			// dimension free.
			name:    "missing_rate_key_rejected",
			data:    `{"version":"test","currency":"USD","models":{"claude-x":{"input_per_mtok":5,"output_per_mtok":25,"cache_write_5m_per_mtok":6.25,"cache_write_1h_per_mtok":10}}}`,
			wantErr: `model "claude-x": cache_read_per_mtok must be a positive finite rate, got 0`,
		},
		{
			name:    "zero_rate_rejected",
			data:    `{"version":"test","currency":"USD","models":{"claude-x":{"input_per_mtok":0,"output_per_mtok":25,"cache_read_per_mtok":0.5,"cache_write_5m_per_mtok":6.25,"cache_write_1h_per_mtok":10}}}`,
			wantErr: `model "claude-x": input_per_mtok must be a positive finite rate, got 0`,
		},
		{
			name:    "negative_rate_rejected",
			data:    `{"version":"test","currency":"USD","models":{"claude-x":{"input_per_mtok":5,"output_per_mtok":-25,"cache_read_per_mtok":0.5,"cache_write_5m_per_mtok":6.25,"cache_write_1h_per_mtok":10}}}`,
			wantErr: `model "claude-x": output_per_mtok must be a positive finite rate, got -25`,
		},
		{
			// Two violating models: the error must name the alphabetically
			// first one regardless of map iteration order. claude-b appears
			// first in the JSON on purpose.
			name:    "first_error_names_alphabetically_first_model",
			data:    `{"version":"test","currency":"USD","models":{"claude-b":{"input_per_mtok":5,"output_per_mtok":0,"cache_read_per_mtok":0.5,"cache_write_5m_per_mtok":6.25,"cache_write_1h_per_mtok":10},"claude-a":{"input_per_mtok":5,"output_per_mtok":25,"cache_write_5m_per_mtok":6.25,"cache_write_1h_per_mtok":10}}}`,
			wantErr: `model "claude-a": cache_read_per_mtok must be a positive finite rate, got 0`,
		},
		{
			name:    "empty_model_name_rejected",
			data:    `{"version":"test","currency":"USD","models":{"":{"input_per_mtok":5,"output_per_mtok":25,"cache_read_per_mtok":0.5,"cache_write_5m_per_mtok":6.25,"cache_write_1h_per_mtok":10}}}`,
			wantErr: "model name must not be empty",
		},
		{
			name:             "multi_model_table_accepted",
			data:             `{"version":"test","currency":"USD","models":{"claude-a":{"input_per_mtok":1,"output_per_mtok":2,"cache_read_per_mtok":0.1,"cache_write_5m_per_mtok":1.25,"cache_write_1h_per_mtok":2},"claude-b":{"input_per_mtok":3,"output_per_mtok":4,"cache_read_per_mtok":0.3,"cache_write_5m_per_mtok":3.75,"cache_write_1h_per_mtok":6}}}`,
			wantVer:          "test",
			wantModelKey:     "claude-b",
			wantInputPerMtok: 3,
		},
		{
			name:             "long_context_accepted",
			data:             `{"version":"test","currency":"USD","models":{"claude-x":{"input_per_mtok":0.1,"output_per_mtok":0.5,"cache_read_per_mtok":0.01,"cache_write_5m_per_mtok":0.125,"cache_write_1h_per_mtok":0.2,"long_context":{"over_prompt_tokens":100000,"input_per_mtok":0.5,"output_per_mtok":2.5,"cache_read_per_mtok":0.05,"cache_write_5m_per_mtok":0.625,"cache_write_1h_per_mtok":1}}}}`,
			wantVer:          "test",
			wantModelKey:     "claude-x",
			wantInputPerMtok: 0.1,
			wantLongInput:    0.5,
		},
		{
			// A tier without a threshold would price every message long.
			name:    "long_context_zero_threshold_rejected",
			data:    `{"version":"test","currency":"USD","models":{"claude-x":{"input_per_mtok":0.1,"output_per_mtok":0.5,"cache_read_per_mtok":0.01,"cache_write_5m_per_mtok":0.125,"cache_write_1h_per_mtok":0.2,"long_context":{"over_prompt_tokens":0,"input_per_mtok":0.5,"output_per_mtok":2.5,"cache_read_per_mtok":0.05,"cache_write_5m_per_mtok":0.625,"cache_write_1h_per_mtok":1}}}}`,
			wantErr: `model "claude-x": long_context.over_prompt_tokens must be positive, got 0`,
		},
		{
			name:    "long_context_negative_threshold_rejected",
			data:    `{"version":"test","currency":"USD","models":{"claude-x":{"input_per_mtok":0.1,"output_per_mtok":0.5,"cache_read_per_mtok":0.01,"cache_write_5m_per_mtok":0.125,"cache_write_1h_per_mtok":0.2,"long_context":{"over_prompt_tokens":-1,"input_per_mtok":0.5,"output_per_mtok":2.5,"cache_read_per_mtok":0.05,"cache_write_5m_per_mtok":0.625,"cache_write_1h_per_mtok":1}}}}`,
			wantErr: `model "claude-x": long_context.over_prompt_tokens must be positive, got -1`,
		},
		{
			// A misspelled threshold key decodes to 0, same as an explicit 0.
			name:    "long_context_threshold_key_typo_rejected",
			data:    `{"version":"test","currency":"USD","models":{"claude-x":{"input_per_mtok":0.1,"output_per_mtok":0.5,"cache_read_per_mtok":0.01,"cache_write_5m_per_mtok":0.125,"cache_write_1h_per_mtok":0.2,"long_context":{"over_prompt_token":100000,"input_per_mtok":0.5,"output_per_mtok":2.5,"cache_read_per_mtok":0.05,"cache_write_5m_per_mtok":0.625,"cache_write_1h_per_mtok":1}}}}`,
			wantErr: `model "claude-x": long_context.over_prompt_tokens must be positive, got 0`,
		},
		{
			name:    "long_context_missing_rate_rejected",
			data:    `{"version":"test","currency":"USD","models":{"claude-x":{"input_per_mtok":0.1,"output_per_mtok":0.5,"cache_read_per_mtok":0.01,"cache_write_5m_per_mtok":0.125,"cache_write_1h_per_mtok":0.2,"long_context":{"over_prompt_tokens":100000,"input_per_mtok":0.5,"output_per_mtok":2.5,"cache_write_5m_per_mtok":0.625,"cache_write_1h_per_mtok":1}}}}`,
			wantErr: `model "claude-x": long_context.cache_read_per_mtok must be a positive finite rate, got 0`,
		},
		{
			name:             "long_context_absent_is_untiered",
			data:             `{"version":"test","currency":"USD","models":{"claude-x":{"input_per_mtok":0.1,"output_per_mtok":0.5,"cache_read_per_mtok":0.01,"cache_write_5m_per_mtok":0.125,"cache_write_1h_per_mtok":0.2}}}`,
			wantVer:          "test",
			wantModelKey:     "claude-x",
			wantInputPerMtok: 0.1,
			wantUntiered:     true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			tab, err := parseTable([]byte(tt.data))
			if tt.wantErr == "" {
				if err != nil {
					t.Fatalf("parseTable(%q) returned error: %v", tt.data, err)
				}
				if tab.Version != tt.wantVer {
					t.Errorf("Version = %q, want %q", tab.Version, tt.wantVer)
				}
				if tt.wantModelKey != "" {
					rate, ok := tab.Models[tt.wantModelKey]
					if !ok {
						t.Errorf("Models[%q] missing", tt.wantModelKey)
					} else if rate.InputPerMtok != tt.wantInputPerMtok {
						t.Errorf("Models[%q].InputPerMtok = %v, want %v", tt.wantModelKey, rate.InputPerMtok, tt.wantInputPerMtok)
					}
					if tt.wantLongInput != 0 && rate.LongContext.InputPerMtok != tt.wantLongInput {
						t.Errorf("Models[%q].LongContext.InputPerMtok = %v, want %v", tt.wantModelKey, rate.LongContext.InputPerMtok, tt.wantLongInput)
					}
					if tt.wantUntiered && rate.LongContext != (LongContextRate{}) {
						t.Errorf("Models[%q].LongContext = %+v, want zero value (untiered)", tt.wantModelKey, rate.LongContext)
					}
				}
				return
			}
			if err == nil {
				t.Fatalf("parseTable(%q) returned nil error, want error containing %q", tt.data, tt.wantErr)
			}
			if !strings.Contains(err.Error(), tt.wantErr) {
				t.Errorf("error = %q, want substring %q", err.Error(), tt.wantErr)
			}
		})
	}
}

// TestValidateModels_NonFiniteRejected exercises the NaN/Inf branch of
// validateModels directly. encoding/json rejects out-of-range literals
// (e.g. 1e999) before they ever reach a float64, so this path is
// unreachable through parseTable's JSON input and must be tested against
// the helper with a constructed ModelRate instead (issue #514).
func TestValidateModels_NonFiniteRejected(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name    string
		rate    ModelRate
		wantErr string
	}{
		{
			name:    "nan_input",
			rate:    ModelRate{InputPerMtok: math.NaN(), OutputPerMtok: 1, CacheReadPerMtok: 1, CacheWrite5mPerMtok: 1, CacheWrite1hPerMtok: 1},
			wantErr: `model "claude-x": input_per_mtok must be a positive finite rate, got NaN`,
		},
		{
			name:    "pos_inf_output",
			rate:    ModelRate{InputPerMtok: 1, OutputPerMtok: math.Inf(1), CacheReadPerMtok: 1, CacheWrite5mPerMtok: 1, CacheWrite1hPerMtok: 1},
			wantErr: `model "claude-x": output_per_mtok must be a positive finite rate, got +Inf`,
		},
		{
			name:    "neg_inf_cache_write_1h",
			rate:    ModelRate{InputPerMtok: 1, OutputPerMtok: 1, CacheReadPerMtok: 1, CacheWrite5mPerMtok: 1, CacheWrite1hPerMtok: math.Inf(-1)},
			wantErr: `model "claude-x": cache_write_1h_per_mtok must be a positive finite rate, got -Inf`,
		},
		{
			name: "nan_long_context_output",
			rate: ModelRate{
				InputPerMtok: 1, OutputPerMtok: 1, CacheReadPerMtok: 1, CacheWrite5mPerMtok: 1, CacheWrite1hPerMtok: 1,
				LongContext: LongContextRate{OverPromptTokens: 100, InputPerMtok: 1, OutputPerMtok: math.NaN(), CacheReadPerMtok: 1, CacheWrite5mPerMtok: 1, CacheWrite1hPerMtok: 1},
			},
			wantErr: `model "claude-x": long_context.output_per_mtok must be a positive finite rate, got NaN`,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			err := validateModels(map[string]ModelRate{"claude-x": tt.rate})
			if err == nil {
				t.Fatalf("validateModels(%+v) returned nil error, want error containing %q", tt.rate, tt.wantErr)
			}
			if !strings.Contains(err.Error(), tt.wantErr) {
				t.Errorf("error = %q, want substring %q", err.Error(), tt.wantErr)
			}
		})
	}
}

// TestModelRate_ComparableAcrossDecodes guards the value-typed LongContext:
// with a pointer, two decodes of identical JSON would compare unequal and
// TestHistory_CarryForward_AllSnapshots would silently change meaning.
func TestModelRate_ComparableAcrossDecodes(t *testing.T) {
	t.Parallel()

	const data = `{"version":"test","currency":"USD","models":{"claude-x":{"input_per_mtok":0.1,"output_per_mtok":0.5,"cache_read_per_mtok":0.01,"cache_write_5m_per_mtok":0.125,"cache_write_1h_per_mtok":0.2,"long_context":{"over_prompt_tokens":100000,"input_per_mtok":0.5,"output_per_mtok":2.5,"cache_read_per_mtok":0.05,"cache_write_5m_per_mtok":0.625,"cache_write_1h_per_mtok":1}}}}`
	a, errA := parseTable([]byte(data))
	b, errB := parseTable([]byte(data))
	if errA != nil || errB != nil {
		t.Fatalf("parseTable: %v / %v", errA, errB)
	}
	if a.Models["claude-x"] != b.Models["claude-x"] {
		t.Errorf("two decodes of identical JSON compare unequal: %+v != %+v", a.Models["claude-x"], b.Models["claude-x"])
	}
}

func TestHistory_TableAt(t *testing.T) {
	h, err := Load()
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	mustTime := func(s string) time.Time {
		ts, err := time.Parse(time.RFC3339, s)
		if err != nil {
			t.Fatalf("parse %s: %v", s, err)
		}
		return ts
	}

	versions := h.Versions()
	earliest, latest := versions[0], versions[len(versions)-1]

	cases := []struct {
		name        string
		ts          time.Time
		wantVersion string
	}{
		{"before earliest -> earliest", mustTime("2025-01-01T00:00:00Z"), earliest},
		{"exact earliest", mustTime("2026-05-09T00:00:00Z"), "2026-05-09"},
		{"between versions -> preceding", mustTime("2026-05-09T23:59:59Z"), "2026-05-09"},
		{"exact later version", mustTime("2026-05-10T00:00:00Z"), "2026-05-10"},
		{"day before 2026-07-24 -> 2026-07-01", mustTime("2026-07-23T23:59:59Z"), "2026-07-01"},
		{"intro window end -> 2026-07-24", mustTime("2026-08-31T23:59:59Z"), "2026-07-24"},
		{"standard rates start -> 2026-09-01", mustTime("2026-09-01T00:00:00Z"), "2026-09-01"},
		{"last second before 2026-09-02 -> 2026-09-01", mustTime("2026-09-01T23:59:59Z"), "2026-09-01"},
		{"fable 5.1 snapshot -> 2026-09-02", mustTime("2026-09-02T00:00:00Z"), "2026-09-02"},
		{"last second before 2026-09-22 -> 2026-09-02", mustTime("2026-09-21T23:59:59Z"), "2026-09-02"},
		{"opus 5.5 snapshot -> 2026-09-22", mustTime("2026-09-22T00:00:00Z"), "2026-09-22"},
		{"last second before 2026-09-28 -> 2026-09-22", mustTime("2026-09-27T23:59:59Z"), "2026-09-22"},
		{"01:30 CEST on 2026-09-28 is still 2026-09-27 UTC -> 2026-09-22", mustTime("2026-09-28T01:30:00+02:00"), "2026-09-22"},
		{"sonnet 5.5 snapshot -> 2026-09-28", mustTime("2026-09-28T00:00:00Z"), "2026-09-28"},
		{"last second before 2026-10-08 -> 2026-09-28", mustTime("2026-10-07T23:59:59Z"), "2026-09-28"},
		{"haiku 5.5 + sonnet 5.5 cache-read snapshot -> 2026-10-08", mustTime("2026-10-08T00:00:00Z"), "2026-10-08"},
		{"last second before 2026-11-09 -> 2026-10-08", mustTime("2026-11-08T23:59:59Z"), "2026-10-08"},
		{"fable 5.2 snapshot -> 2026-11-09", mustTime("2026-11-09T00:00:00Z"), "2026-11-09"},
		{"last second before 2026-12-21 -> 2026-11-09", mustTime("2026-12-20T23:59:59Z"), "2026-11-09"},
		{"opus 5.6 + sonnet 5.6 snapshot -> 2026-12-21", mustTime("2026-12-21T00:00:00Z"), "2026-12-21"},
		{"after latest -> latest", mustTime("2099-01-01T00:00:00Z"), latest},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got := h.TableAt(c.ts).Version
			if got != c.wantVersion {
				t.Errorf("TableAt(%s).Version = %q, want %q", c.ts.Format(time.RFC3339), got, c.wantVersion)
			}
		})
	}
}

// TestHistory_ResolvesByUTCDate_UnderNonUTCLocalZone pins that snapshots are
// keyed on the UTC calendar date, not the process-local one. CI runs with
// TZ=UTC, so the CEST rows elsewhere cannot catch a regression that resolves
// via ts.Local(); here time.Local is swapped for UTC-10, where 05:00 UTC on
// 2026-09-28 is still 2026-09-27 locally. Not parallel: it mutates time.Local.
func TestHistory_ResolvesByUTCDate_UnderNonUTCLocalZone(t *testing.T) {
	orig := time.Local
	time.Local = time.FixedZone("UTC-10", -10*60*60)
	t.Cleanup(func() { time.Local = orig })

	h, err := Load()
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	ts := time.Date(2026, 9, 28, 5, 0, 0, 0, time.UTC)
	if got := h.TableAt(ts).Version; got != "2026-09-28" {
		t.Errorf("TableAt(%s).Version = %q, want %q", ts.Format(time.RFC3339), got, "2026-09-28")
	}
	cost, version, unknown := h.CostFor(parse.Message{Timestamp: ts, Model: "claude-sonnet-5", InputTokens: 1_000_000})
	if unknown {
		t.Fatalf("CostFor unknown = true, want false")
	}
	if version != "2026-09-28" {
		t.Errorf("CostFor version = %q, want %q", version, "2026-09-28")
	}
	if cost != 2.00 {
		t.Errorf("CostFor cost = %v, want 2.00", cost)
	}
}

func TestHistory_CostFor_StampsResolvedVersion(t *testing.T) {
	h, err := Load()
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	m := parse.Message{
		Timestamp:   time.Date(2026, 5, 9, 12, 0, 0, 0, time.UTC),
		Model:       "claude-opus-4-7",
		InputTokens: 1_000_000,
	}
	cost, version, unknown := h.CostFor(m)
	if unknown {
		t.Fatalf("expected model known in 2026-05-09 table")
	}
	if version != "2026-05-09" {
		t.Errorf("version = %q, want 2026-05-09 (resolved, not latest)", version)
	}
	if cost <= 0 {
		t.Errorf("cost = %v, want positive", cost)
	}
}

func TestHistory_CostFor_UnknownModel(t *testing.T) {
	h, err := Load()
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	m := parse.Message{
		Timestamp: time.Date(2026, 5, 10, 0, 0, 0, 0, time.UTC),
		Model:     "no-such-model-xyz",
	}
	cost, version, unknown := h.CostFor(m)
	if !unknown {
		t.Errorf("expected unknown=true for missing model, got false")
	}
	if cost != 0 {
		t.Errorf("expected cost=0 for unknown model, got %v", cost)
	}
	if version != "2026-05-10" {
		t.Errorf("version = %q, want 2026-05-10 (still resolves)", version)
	}
}

func TestHistory_CostFor_FallForward(t *testing.T) {
	v1 := Table{Version: "2026-01-01", Currency: "USD", Models: map[string]ModelRate{
		"modelA": {InputPerMtok: 10},
		"modelR": {InputPerMtok: 99}, // retired: present only in the earliest table
	}}
	v2 := Table{Version: "2026-02-01", Currency: "USD", Models: map[string]ModelRate{
		"modelA": {InputPerMtok: 8},
		"modelB": {InputPerMtok: 20},
	}}
	v3 := Table{Version: "2026-03-01", Currency: "USD", Models: map[string]ModelRate{
		"modelA": {InputPerMtok: 6},
		"modelB": {InputPerMtok: 18},
		"modelC": {InputPerMtok: 30},
	}}
	h, err := HistoryForTest([]Table{v1, v2, v3})
	if err != nil {
		t.Fatalf("HistoryForTest: %v", err)
	}
	mustTime := func(s string) time.Time {
		ts, err := time.Parse(time.RFC3339, s)
		if err != nil {
			t.Fatalf("parse %s: %v", s, err)
		}
		return ts
	}
	const Mtok = 1_000_000
	tests := []struct {
		name        string
		ts          time.Time
		model       string
		wantVersion string
		wantUnknown bool
		wantCost    float64 // checked only when !wantUnknown
	}{
		{"model in resolved table", mustTime("2026-01-15T00:00:00Z"), "modelA", "2026-01-01", false, 10},
		{"fall-forward one step", mustTime("2026-01-15T00:00:00Z"), "modelB", "2026-02-01", false, 20},
		{"fall-forward earliest of several", mustTime("2026-01-15T00:00:00Z"), "modelC", "2026-03-01", false, 30},
		{"present in resolved, no walk", mustTime("2026-02-15T00:00:00Z"), "modelB", "2026-02-01", false, 20},
		{"unknown everywhere -> date-resolved stamp", mustTime("2026-02-15T00:00:00Z"), "modelZ", "2026-02-01", true, 0},
		{"before earliest -> earliest table", mustTime("2025-12-01T00:00:00Z"), "modelA", "2026-01-01", false, 10},
		{"retired (only earlier) -> not rescued backward", mustTime("2026-02-15T00:00:00Z"), "modelR", "2026-02-01", true, 0},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			m := parse.Message{Timestamp: tt.ts, Model: tt.model, InputTokens: Mtok}
			cost, version, unknown := h.CostFor(m)
			if unknown != tt.wantUnknown {
				t.Errorf("unknown = %v, want %v", unknown, tt.wantUnknown)
			}
			if version != tt.wantVersion {
				t.Errorf("version = %q, want %q", version, tt.wantVersion)
			}
			if !tt.wantUnknown && cost != tt.wantCost {
				t.Errorf("cost = %v, want %v", cost, tt.wantCost)
			}
			if got := h.VersionFor(tt.ts, tt.model); got != tt.wantVersion {
				t.Errorf("VersionFor = %q, want %q", got, tt.wantVersion)
			}
		})
	}
}

// mustParseDate parses a snapshot version string ("2006-01-02") into the
// midnight-UTC instant TableAt resolves to that exact snapshot.
func mustParseDate(t *testing.T, s string) time.Time {
	t.Helper()
	ts, err := time.Parse("2006-01-02", s)
	if err != nil {
		t.Fatalf("parse version %s: %v", s, err)
	}
	return ts
}

func TestSnapshot20260609_FableAndMythos(t *testing.T) {
	h, err := Load()
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	tab := h.TableAt(mustParseDate(t, "2026-06-09"))
	if tab.Version != "2026-06-09" {
		t.Fatalf("TableAt(2026-06-09).Version = %q, want 2026-06-09", tab.Version)
	}
	want := ModelRate{
		InputPerMtok:        10.00,
		OutputPerMtok:       50.00,
		CacheReadPerMtok:    1.00,
		CacheWrite5mPerMtok: 12.50,
		CacheWrite1hPerMtok: 20.00,
	}
	for _, model := range []string{"claude-fable-5", "claude-mythos-5", "fable", "mythos"} {
		got, ok := tab.Models[model]
		if !ok {
			t.Errorf("Models[%q] missing", model)
			continue
		}
		if got != want {
			t.Errorf("Models[%q] = %+v, want %+v", model, got, want)
		}
	}
}

// carryForwardExceptionKey identifies one declared, intentional rate change
// between consecutive snapshots: the NEWER snapshot's version and the model
// whose rate changed.
type carryForwardExceptionKey struct{ version, model string }

// carryForwardExceptions declares every intentional rate change between
// consecutive snapshots for TestHistory_CarryForward_AllSnapshots, keyed by
// the newer snapshot's version and model name. The value is the ModelRate
// expected AFTER the change. Undeclared entries are required to carry
// forward with byte-identical rates; a declared entry must both match this
// value in the newer snapshot and actually differ from the model's rate in
// the immediately preceding snapshot, so a stale declaration (left behind
// after a later edit reverts the change) fails the test. See issue #514.
var carryForwardExceptions = map[carryForwardExceptionKey]ModelRate{
	// Intentional Opus 4.7 price cut that shipped with the 2026-05-10
	// snapshot: input/output/cache rates all dropped roughly 3x from the
	// 2026-05-09 launch pricing.
	{version: "2026-05-10", model: "claude-opus-4-7"}: {
		InputPerMtok:        5.00,
		OutputPerMtok:       25.00,
		CacheReadPerMtok:    0.50,
		CacheWrite5mPerMtok: 6.25,
		CacheWrite1hPerMtok: 10.00,
	},
	// The pricing page extended the 0.05x cache-hit footnote (until then
	// Opus 5.5 only) to Sonnet 5.5 on 2026-10-08: cache reads dropped from
	// $0.20 to $0.10/MTok; the other four rates are unchanged (issue #559).
	{version: "2026-10-08", model: "claude-sonnet-5-5"}: {
		InputPerMtok:        2.00,
		OutputPerMtok:       10.00,
		CacheReadPerMtok:    0.10,
		CacheWrite5mPerMtok: 2.50,
		CacheWrite1hPerMtok: 4.00,
	},
}

// diffModelRate returns one "field: prev -> cur" string per ModelRate field
// (in JSON-tag name, long_context fields behind a "long_context." prefix)
// that differs between prev and cur.
func diffModelRate(prev, cur ModelRate) []string {
	plc, clc := prev.LongContext, cur.LongContext
	fields := []struct {
		json      string
		prev, cur float64
	}{
		{"input_per_mtok", prev.InputPerMtok, cur.InputPerMtok},
		{"output_per_mtok", prev.OutputPerMtok, cur.OutputPerMtok},
		{"cache_read_per_mtok", prev.CacheReadPerMtok, cur.CacheReadPerMtok},
		{"cache_write_5m_per_mtok", prev.CacheWrite5mPerMtok, cur.CacheWrite5mPerMtok},
		{"cache_write_1h_per_mtok", prev.CacheWrite1hPerMtok, cur.CacheWrite1hPerMtok},
		{"long_context.input_per_mtok", plc.InputPerMtok, clc.InputPerMtok},
		{"long_context.output_per_mtok", plc.OutputPerMtok, clc.OutputPerMtok},
		{"long_context.cache_read_per_mtok", plc.CacheReadPerMtok, clc.CacheReadPerMtok},
		{"long_context.cache_write_5m_per_mtok", plc.CacheWrite5mPerMtok, clc.CacheWrite5mPerMtok},
		{"long_context.cache_write_1h_per_mtok", plc.CacheWrite1hPerMtok, clc.CacheWrite1hPerMtok},
	}
	var diffs []string
	for _, f := range fields {
		if f.prev != f.cur {
			diffs = append(diffs, fmt.Sprintf("%s: %v -> %v", f.json, f.prev, f.cur))
		}
	}
	if plc.OverPromptTokens != clc.OverPromptTokens {
		diffs = append(diffs, fmt.Sprintf("long_context.over_prompt_tokens: %d -> %d", plc.OverPromptTokens, clc.OverPromptTokens))
	}
	return diffs
}

// TestHistory_CarryForward_AllSnapshots encodes the snapshot convention:
// every dated file carries every model forward from its predecessor with
// IDENTICAL rates — snapshots only add entries or make an intentional,
// declared rate change (retired models keep their last known rate). An
// intentional change must be declared in carryForwardExceptions; a carried
// rate that drifts without a declaration (e.g. a typo introduced while
// hand-editing a later snapshot) fails the test. See issue #514.
func TestHistory_CarryForward_AllSnapshots(t *testing.T) {
	h, err := Load()
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	versions := h.Versions()
	visited := make(map[carryForwardExceptionKey]bool, len(carryForwardExceptions))
	for i := 1; i < len(versions); i++ {
		prev := h.TableAt(mustParseDate(t, versions[i-1]))
		cur := h.TableAt(mustParseDate(t, versions[i]))
		if prev.Version != versions[i-1] || cur.Version != versions[i] {
			t.Fatalf("TableAt resolved %s/%s, want %s/%s",
				prev.Version, cur.Version, versions[i-1], versions[i])
		}
		for model, prevRate := range prev.Models {
			curRate, ok := cur.Models[model]
			if !ok {
				t.Errorf("model %q present in %s but missing from %s", model, prev.Version, cur.Version)
				continue
			}
			key := carryForwardExceptionKey{version: cur.Version, model: model}
			if want, declared := carryForwardExceptions[key]; declared {
				visited[key] = true
				if curRate != want {
					t.Errorf("declared exception %+v: %s.Models[%q] = %+v, want declared %+v",
						key, cur.Version, model, curRate, want)
				}
				if curRate == prevRate {
					t.Errorf("declared exception %+v is stale: %s.Models[%q] no longer differs from %s.Models[%q] (%+v)",
						key, cur.Version, model, prev.Version, model, prevRate)
				}
				continue
			}
			if curRate != prevRate {
				t.Errorf("model %q rate changed from %s to %s without a declared carryForwardExceptions entry: %s",
					model, prev.Version, cur.Version, strings.Join(diffModelRate(prevRate, curRate), "; "))
			}
		}
	}
	// An exception whose (version, model) never matched a carried-forward
	// pair above (typo'd version/model, or naming a model that isn't
	// actually carried forward from its predecessor) would otherwise sit
	// unverified forever — fail loudly instead.
	for key := range carryForwardExceptions {
		if !visited[key] {
			t.Errorf("carryForwardExceptions entry %+v was never matched against a carried-forward model pair (typo'd version/model?)", key)
		}
	}
}

func TestSonnet5Snapshots(t *testing.T) {
	h, err := Load()
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	intro := ModelRate{
		InputPerMtok:        2.00,
		OutputPerMtok:       10.00,
		CacheReadPerMtok:    0.20,
		CacheWrite5mPerMtok: 2.50,
		CacheWrite1hPerMtok: 4.00,
	}
	for _, tc := range []struct {
		version string
		want    ModelRate
	}{
		{"2026-07-01", intro},
		{"2026-07-24", intro},
		// The $3/$15 increase scheduled for 2026-09-01 was cancelled; the
		// intro rates are the standard price (issue #496).
		{"2026-09-01", intro},
		{"2026-09-02", intro},
	} {
		t.Run(tc.version, func(t *testing.T) {
			tab := h.TableAt(mustParseDate(t, tc.version))
			if tab.Version != tc.version {
				t.Fatalf("TableAt(%s).Version = %q, want %q", tc.version, tab.Version, tc.version)
			}
			got, ok := tab.Models["claude-sonnet-5"]
			if !ok {
				t.Fatalf("Models[claude-sonnet-5] missing from %s", tc.version)
			}
			if got != tc.want {
				t.Errorf("claude-sonnet-5 = %+v, want %+v", got, tc.want)
			}
		})
	}
}

// TestSonnet5Resolution pins timestamp-based resolution across the snapshot
// boundaries: pre-snapshot Sonnet 5 usage falls forward to intro rates (issue
// #368 semantics), and the intro rates persist past 2026-09-01 because the
// scheduled increase was cancelled (issue #496).
func TestSonnet5Resolution(t *testing.T) {
	h, err := Load()
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	const Mtok = 1_000_000
	cases := []struct {
		name        string
		ts          time.Time
		wantVersion string
		wantCost    float64
	}{
		{"fall-forward before first snapshot", time.Date(2026, 6, 15, 0, 0, 0, 0, time.UTC), "2026-07-01", 2.00},
		{"intro window last second", time.Date(2026, 8, 31, 23, 59, 59, 0, time.UTC), "2026-07-24", 2.00},
		{"intro rates persist from Sept 1", time.Date(2026, 9, 1, 0, 0, 0, 0, time.UTC), "2026-09-01", 2.00},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			m := parse.Message{Timestamp: tc.ts, Model: "claude-sonnet-5", InputTokens: Mtok}
			cost, version, unknown := h.CostFor(m)
			if unknown {
				t.Fatal("unknown = true, want false")
			}
			if version != tc.wantVersion {
				t.Errorf("version = %q, want %q", version, tc.wantVersion)
			}
			if cost != tc.wantCost {
				t.Errorf("cost = %v, want %v", cost, tc.wantCost)
			}
		})
	}
}

func TestOpus5Snapshots(t *testing.T) {
	h, err := Load()
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	want := ModelRate{
		InputPerMtok:        5.00,
		OutputPerMtok:       25.00,
		CacheReadPerMtok:    0.50,
		CacheWrite5mPerMtok: 6.25,
		CacheWrite1hPerMtok: 10.00,
	}
	for _, tc := range []struct {
		version string
		want    ModelRate
	}{
		{"2026-07-24", want},
		{"2026-09-01", want},
		{"2026-09-02", want},
	} {
		t.Run(tc.version, func(t *testing.T) {
			tab := h.TableAt(mustParseDate(t, tc.version))
			if tab.Version != tc.version {
				t.Fatalf("TableAt(%s).Version = %q, want %q", tc.version, tab.Version, tc.version)
			}
			got, ok := tab.Models["claude-opus-5"]
			if !ok {
				t.Fatalf("Models[claude-opus-5] missing from %s", tc.version)
			}
			if got != tc.want {
				t.Errorf("claude-opus-5 = %+v, want %+v", got, tc.want)
			}
		})
	}
}

// TestOpus5Resolution pins the pricing_version stamped and the resolved cost
// for Claude Opus 5 across the 2026-07-24 intro window and the 2026-09-02
// carry-forward table. Resolution walks forward only, so a model absent from
// a later snapshot costs $0 rather than falling back (issue #470).
func TestOpus5Resolution(t *testing.T) {
	h, err := Load()
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	const Mtok = 1_000_000
	cases := []struct {
		name        string
		ts          time.Time
		wantVersion string
		wantCost    float64
	}{
		{"fall-forward before snapshot", time.Date(2026, 7, 10, 0, 0, 0, 0, time.UTC), "2026-07-24", 5.00},
		{"exact snapshot date", time.Date(2026, 7, 24, 0, 0, 0, 0, time.UTC), "2026-07-24", 5.00},
		{"intro window last second", time.Date(2026, 8, 31, 23, 59, 59, 0, time.UTC), "2026-07-24", 5.00},
		{"after fable 5.1 snapshot", time.Date(2026, 9, 15, 0, 0, 0, 0, time.UTC), "2026-09-02", 5.00},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			m := parse.Message{Timestamp: tc.ts, Model: "claude-opus-5", InputTokens: Mtok}
			cost, version, unknown := h.CostFor(m)
			if unknown {
				t.Fatal("unknown = true, want false")
			}
			if version != tc.wantVersion {
				t.Errorf("version = %q, want %q", version, tc.wantVersion)
			}
			if cost != tc.wantCost {
				t.Errorf("cost = %v, want %v", cost, tc.wantCost)
			}
		})
	}
}

// TestFable51Snapshots pins the Claude Fable 5.1 / Mythos 5.1 rates introduced
// by the 2026-09-02 snapshot. The cache-read rate is 0.025x base input
// ($0.25/MTok), not the 0.1x every other model uses — the pricing page carries
// an explicit footnote for it (issue #511). The trailing claude-fable-5 check
// proves the new rate was not also applied to the previous generation.
func TestFable51Snapshots(t *testing.T) {
	h, err := Load()
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	tab := h.TableAt(mustParseDate(t, "2026-09-02"))
	if tab.Version != "2026-09-02" {
		t.Fatalf("TableAt(2026-09-02).Version = %q, want 2026-09-02", tab.Version)
	}
	want := ModelRate{
		InputPerMtok:        10.00,
		OutputPerMtok:       50.00,
		CacheReadPerMtok:    0.25,
		CacheWrite5mPerMtok: 12.50,
		CacheWrite1hPerMtok: 20.00,
	}
	for _, model := range []string{"claude-fable-5-1", "claude-mythos-5-1"} {
		got, ok := tab.Models[model]
		if !ok {
			t.Errorf("Models[%q] missing from 2026-09-02", model)
			continue
		}
		if got != want {
			t.Errorf("Models[%q] = %+v, want %+v", model, got, want)
		}
	}
	for _, model := range []string{"claude-fable-5", "claude-mythos-5"} {
		prev, ok := tab.Models[model]
		if !ok {
			t.Errorf("Models[%q] missing from 2026-09-02 (carry-forward broken)", model)
			continue
		}
		if prev.CacheReadPerMtok != 1.00 {
			t.Errorf("Models[%q].CacheReadPerMtok = %v, want 1.00 (0.1x rate must stay on the previous generation)", model, prev.CacheReadPerMtok)
		}
	}
}

// TestFable51Resolution pins the pricing_version stamped and the resolved cost
// for Claude Fable 5.1 / Mythos 5.1 around the 2026-09-02 snapshot. Row 1 is
// the rescue path for rows ingested before the snapshot existed (fall-forward,
// issue #368 semantics). The cache-read rows are the reason the snapshot
// exists: $0.25/MTok is 0.025x base input, while the previous generation keeps
// the standard 0.1x ($1.00/MTok) on the same table (issue #511).
func TestFable51Resolution(t *testing.T) {
	h, err := Load()
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	const Mtok = 1_000_000
	cases := []struct {
		name        string
		ts          time.Time
		model       string
		input       int64
		cacheRead   int64
		wantVersion string
		wantCost    float64
	}{
		{"fall-forward before snapshot", time.Date(2026, 9, 1, 12, 0, 0, 0, time.UTC), "claude-fable-5-1", Mtok, 0, "2026-09-02", 10.00},
		{"exact snapshot date", time.Date(2026, 9, 2, 0, 0, 0, 0, time.UTC), "claude-fable-5-1", Mtok, 0, "2026-09-02", 10.00},
		{"after snapshot", time.Date(2026, 9, 3, 12, 0, 0, 0, time.UTC), "claude-fable-5-1", Mtok, 0, "2026-09-02", 10.00},
		{"fable 5.1 cache read at 0.025x", time.Date(2026, 9, 2, 0, 0, 0, 0, time.UTC), "claude-fable-5-1", 0, Mtok, "2026-09-02", 0.25},
		{"mythos 5.1 cache read at 0.025x", time.Date(2026, 9, 2, 0, 0, 0, 0, time.UTC), "claude-mythos-5-1", 0, Mtok, "2026-09-02", 0.25},
		{"fable 5 cache read stays 0.1x", time.Date(2026, 9, 2, 0, 0, 0, 0, time.UTC), "claude-fable-5", 0, Mtok, "2026-09-02", 1.00},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			m := parse.Message{
				Timestamp:       tc.ts,
				Model:           tc.model,
				InputTokens:     tc.input,
				CacheReadTokens: tc.cacheRead,
			}
			cost, version, unknown := h.CostFor(m)
			if unknown {
				t.Fatal("unknown = true, want false")
			}
			if version != tc.wantVersion {
				t.Errorf("version = %q, want %q", version, tc.wantVersion)
			}
			if cost != tc.wantCost {
				t.Errorf("cost = %v, want %v", cost, tc.wantCost)
			}
		})
	}
}

// TestOpus55Snapshots pins the Claude Opus 5.5 rates introduced by the
// 2026-09-22 snapshot. The cache-read rate is 0.05x base input ($0.20/MTok),
// not the standard 0.1x — the pricing page carries an explicit footnote for it
// (issue #543). The trailing claude-opus-5 check proves the new rate was not
// also applied to the previous Opus.
func TestOpus55Snapshots(t *testing.T) {
	h, err := Load()
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	tab := h.TableAt(mustParseDate(t, "2026-09-22"))
	if tab.Version != "2026-09-22" {
		t.Fatalf("TableAt(2026-09-22).Version = %q, want 2026-09-22", tab.Version)
	}
	want := ModelRate{
		InputPerMtok:        4.00,
		OutputPerMtok:       20.00,
		CacheReadPerMtok:    0.20,
		CacheWrite5mPerMtok: 5.00,
		CacheWrite1hPerMtok: 8.00,
	}
	got, ok := tab.Models["claude-opus-5-5"]
	if !ok {
		t.Fatal("Models[claude-opus-5-5] missing from 2026-09-22")
	}
	if got != want {
		t.Errorf("claude-opus-5-5 = %+v, want %+v", got, want)
	}
	prev, ok := tab.Models["claude-opus-5"]
	if !ok {
		t.Fatal("Models[claude-opus-5] missing from 2026-09-22 (carry-forward broken)")
	}
	if prev.CacheReadPerMtok != 0.50 {
		t.Errorf("claude-opus-5 CacheReadPerMtok = %v, want 0.50 (0.1x rate must stay on the previous Opus)", prev.CacheReadPerMtok)
	}
}

// TestOpus55Resolution pins the pricing_version stamped and the resolved cost
// for Claude Opus 5.5 around the 2026-09-22 snapshot. The fall-forward row is
// the rescue path for rows ingested before the snapshot existed (issue #368
// semantics). The cache-read rows are the reason the entry needs its own
// footnote-checked rate: $0.20/MTok is 0.05x base input, while Opus 5 keeps
// the standard 0.1x ($0.50/MTok) on the same table (issue #543). The CEST row
// pins that the snapshot boundary is a UTC date: 01:30 local on 2026-09-22 is
// still 2026-09-21 UTC, so Opus 5 resolves to the previous table.
func TestOpus55Resolution(t *testing.T) {
	h, err := Load()
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	const Mtok = 1_000_000
	cest := time.FixedZone("CEST", 2*60*60)
	cases := []struct {
		name        string
		ts          time.Time
		model       string
		input       int64
		cacheRead   int64
		wantVersion string
		wantCost    float64
	}{
		{"fall-forward before snapshot", time.Date(2026, 9, 21, 12, 0, 0, 0, time.UTC), "claude-opus-5-5", Mtok, 0, "2026-09-22", 4.00},
		{"exact snapshot date", time.Date(2026, 9, 22, 0, 0, 0, 0, time.UTC), "claude-opus-5-5", Mtok, 0, "2026-09-22", 4.00},
		{"after snapshot", time.Date(2026, 9, 23, 12, 0, 0, 0, time.UTC), "claude-opus-5-5", Mtok, 0, "2026-09-22", 4.00},
		{"opus 5.5 cache read at 0.05x", time.Date(2026, 9, 22, 0, 0, 0, 0, time.UTC), "claude-opus-5-5", 0, Mtok, "2026-09-22", 0.20},
		{"opus 5 cache read stays 0.1x", time.Date(2026, 9, 22, 0, 0, 0, 0, time.UTC), "claude-opus-5", 0, Mtok, "2026-09-22", 0.50},
		{"01:30 CEST on 2026-09-22 is still 2026-09-21 UTC", time.Date(2026, 9, 22, 1, 30, 0, 0, cest), "claude-opus-5", Mtok, 0, "2026-09-02", 5.00},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			m := parse.Message{
				Timestamp:       tc.ts,
				Model:           tc.model,
				InputTokens:     tc.input,
				CacheReadTokens: tc.cacheRead,
			}
			cost, version, unknown := h.CostFor(m)
			if unknown {
				t.Fatal("unknown = true, want false")
			}
			if version != tc.wantVersion {
				t.Errorf("version = %q, want %q", version, tc.wantVersion)
			}
			if cost != tc.wantCost {
				t.Errorf("cost = %v, want %v", cost, tc.wantCost)
			}
		})
	}
}

// TestSonnet55Snapshots pins the Claude Sonnet 5.5 rates introduced by the
// 2026-09-28 snapshot (issue #551). The cache-read rate is the standard 0.1x of
// base input ($0.20/MTok): until 2026-10-08 the pricing page carried no
// footnote for Sonnet 5.5, unlike Fable 5.1 and Opus 5.5. On 2026-10-08 the
// page extended the 0.05x footnote to Sonnet 5.5 (Wayback captures; issue
// #559), recorded in the 2026-10-08 snapshot and pinned by
// TestHaiku55Snapshots. There is no previous-model guard because the rates
// equal Sonnet 5's, and TestHistory_CarryForward_AllSnapshots already guards
// every carried rate.
func TestSonnet55Snapshots(t *testing.T) {
	h, err := Load()
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	tab := h.TableAt(mustParseDate(t, "2026-09-28"))
	if tab.Version != "2026-09-28" {
		t.Fatalf("TableAt(2026-09-28).Version = %q, want 2026-09-28", tab.Version)
	}
	want := ModelRate{
		InputPerMtok:        2.00,
		OutputPerMtok:       10.00,
		CacheReadPerMtok:    0.20,
		CacheWrite5mPerMtok: 2.50,
		CacheWrite1hPerMtok: 4.00,
	}
	got, ok := tab.Models["claude-sonnet-5-5"]
	if !ok {
		t.Fatal("Models[claude-sonnet-5-5] missing from 2026-09-28")
	}
	if got != want {
		t.Errorf("claude-sonnet-5-5 = %+v, want %+v", got, want)
	}
}

// TestSonnet55Resolution pins the pricing_version stamped and the resolved
// cost for Claude Sonnet 5.5 around the 2026-09-28 snapshot. The fall-forward
// row is the rescue path for Sonnet 5.5 rows ingested before the snapshot
// existed (issue #368 semantics). The cache-read row pins the standard 0.1x
// rate, which held until 2026-10-08, when the page extended the 0.05x
// footnote to Sonnet 5.5 (Wayback captures; issue #559): the trailing rows pin
// $0.20 through the last second of 2026-10-07 UTC and $0.10 from 2026-10-08.
// The CEST rows pin that each snapshot boundary is a UTC date: 01:30 local on
// 2026-09-28 is still 2026-09-27 UTC, so Sonnet 5 resolves to the previous
// table, and 01:30 local on 2026-10-08 still bills Sonnet 5.5 cache reads at
// $0.20.
func TestSonnet55Resolution(t *testing.T) {
	h, err := Load()
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	const Mtok = 1_000_000
	cest := time.FixedZone("CEST", 2*60*60)
	cases := []struct {
		name        string
		ts          time.Time
		model       string
		input       int64
		cacheRead   int64
		wantVersion string
		wantCost    float64
	}{
		{"fall-forward before snapshot", time.Date(2026, 9, 27, 12, 0, 0, 0, time.UTC), "claude-sonnet-5-5", Mtok, 0, "2026-09-28", 2.00},
		{"exact snapshot date", time.Date(2026, 9, 28, 0, 0, 0, 0, time.UTC), "claude-sonnet-5-5", Mtok, 0, "2026-09-28", 2.00},
		{"after snapshot", time.Date(2026, 9, 29, 12, 0, 0, 0, time.UTC), "claude-sonnet-5-5", Mtok, 0, "2026-09-28", 2.00},
		{"sonnet 5.5 cache read at standard 0.1x", time.Date(2026, 9, 28, 0, 0, 0, 0, time.UTC), "claude-sonnet-5-5", 0, Mtok, "2026-09-28", 0.20},
		{"01:30 CEST on 2026-09-28 is still 2026-09-27 UTC", time.Date(2026, 9, 28, 1, 30, 0, 0, cest), "claude-sonnet-5", Mtok, 0, "2026-09-22", 2.00},
		{"sonnet 5.5 cache read last second before 2026-10-08", time.Date(2026, 10, 7, 23, 59, 59, 0, time.UTC), "claude-sonnet-5-5", 0, Mtok, "2026-09-28", 0.20},
		{"sonnet 5.5 cache read at 0.05x from 2026-10-08", time.Date(2026, 10, 8, 0, 0, 0, 0, time.UTC), "claude-sonnet-5-5", 0, Mtok, "2026-10-08", 0.10},
		{"01:30 CEST on 2026-10-08 is still 2026-10-07 UTC", time.Date(2026, 10, 8, 1, 30, 0, 0, cest), "claude-sonnet-5-5", 0, Mtok, "2026-09-28", 0.20},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			m := parse.Message{
				Timestamp:       tc.ts,
				Model:           tc.model,
				InputTokens:     tc.input,
				CacheReadTokens: tc.cacheRead,
			}
			cost, version, unknown := h.CostFor(m)
			if unknown {
				t.Fatal("unknown = true, want false")
			}
			if version != tc.wantVersion {
				t.Errorf("version = %q, want %q", version, tc.wantVersion)
			}
			if cost != tc.wantCost {
				t.Errorf("cost = %v, want %v", cost, tc.wantCost)
			}
		})
	}
}

// TestHaiku55Snapshots pins the 2026-10-08 snapshot (issue #559): Claude
// Haiku 5.5 with both prompt-length tiers (the page prices prompts over
// 100,000 tokens at 5x on every dimension, output included), and Sonnet 5.5
// cache reads at 0.05x base input ($0.10/MTok) now that the page's footnote
// names it. The trailing alias check proves the bare "haiku" alias kept its
// legacy rate (#498 precedent).
func TestHaiku55Snapshots(t *testing.T) {
	h, err := Load()
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	tab := h.TableAt(mustParseDate(t, "2026-10-08"))
	if tab.Version != "2026-10-08" {
		t.Fatalf("TableAt(2026-10-08).Version = %q, want 2026-10-08", tab.Version)
	}
	wantHaiku := ModelRate{
		InputPerMtok:        0.10,
		OutputPerMtok:       0.50,
		CacheReadPerMtok:    0.01,
		CacheWrite5mPerMtok: 0.125,
		CacheWrite1hPerMtok: 0.20,
		LongContext: LongContextRate{
			OverPromptTokens:    100_000,
			InputPerMtok:        0.50,
			OutputPerMtok:       2.50,
			CacheReadPerMtok:    0.05,
			CacheWrite5mPerMtok: 0.625,
			CacheWrite1hPerMtok: 1.00,
		},
	}
	got, ok := tab.Models["claude-haiku-5-5"]
	if !ok {
		t.Fatal("Models[claude-haiku-5-5] missing from 2026-10-08")
	}
	if got != wantHaiku {
		t.Errorf("claude-haiku-5-5 = %+v, want %+v", got, wantHaiku)
	}
	wantSonnet := ModelRate{
		InputPerMtok:        2.00,
		OutputPerMtok:       10.00,
		CacheReadPerMtok:    0.10,
		CacheWrite5mPerMtok: 2.50,
		CacheWrite1hPerMtok: 4.00,
	}
	if got := tab.Models["claude-sonnet-5-5"]; got != wantSonnet {
		t.Errorf("claude-sonnet-5-5 = %+v, want %+v", got, wantSonnet)
	}
	if got := tab.Models["haiku"].InputPerMtok; got != 0.80 {
		t.Errorf("haiku alias InputPerMtok = %v, want 0.80 (aliases keep legacy rates)", got)
	}
}

// TestHaiku55Resolution pins the pricing_version stamped and the resolved cost
// for Claude Haiku 5.5 around the 2026-10-08 snapshot. Haiku 5.5 first appeared
// on the pricing page on the evening of 2026-10-07 UTC, so those turns resolve
// by fall-forward (issue #368 semantics) and must get the long tier too, not
// just the base rate. A prompt counts input plus cache reads and writes, so a
// mostly-cache-read prompt crosses the 100,000-token threshold; exactly
// 100,000 stays on the base rates (issue #559).
func TestHaiku55Resolution(t *testing.T) {
	h, err := Load()
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	cases := []struct {
		name        string
		ts          time.Time
		input       int64
		output      int64
		cacheRead   int64
		wantVersion string
		wantCost    float64
	}{
		{"fall-forward before snapshot, short prompt", time.Date(2026, 10, 7, 21, 30, 0, 0, time.UTC), 0, 1_000_000, 0, "2026-10-08", 0.50},
		{"fall-forward before snapshot, long prompt", time.Date(2026, 10, 7, 21, 30, 0, 0, time.UTC), 1_000_000, 1_000_000, 0, "2026-10-08", 3.00},
		{"exact snapshot date, short prompt", time.Date(2026, 10, 8, 0, 0, 0, 0, time.UTC), 50_000, 0, 0, "2026-10-08", 0.005},
		{"after snapshot, mostly cache reads crosses threshold", time.Date(2026, 10, 9, 12, 0, 0, 0, time.UTC), 1, 0, 100_000, "2026-10-08", 0.0050005},
		{"exactly 100,000 prompt tokens stays base", time.Date(2026, 10, 9, 12, 0, 0, 0, time.UTC), 50_000, 0, 50_000, "2026-10-08", 0.0055},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			m := parse.Message{
				Timestamp:       tc.ts,
				Model:           "claude-haiku-5-5",
				InputTokens:     tc.input,
				OutputTokens:    tc.output,
				CacheReadTokens: tc.cacheRead,
			}
			cost, version, unknown := h.CostFor(m)
			if unknown {
				t.Fatal("unknown = true, want false")
			}
			if version != tc.wantVersion {
				t.Errorf("version = %q, want %q", version, tc.wantVersion)
			}
			if math.Abs(cost-tc.wantCost) > 1e-9 {
				t.Errorf("cost = %v, want %v", cost, tc.wantCost)
			}
		})
	}
}

// TestFable52Snapshots pins the Claude Fable 5.2 / Mythos 5.2 rates introduced
// by the 2026-11-09 snapshot (issue #579). Every one of the five rates differs
// from the 5.1 generation, so the trailing 5.1 checks catch an edit that leaked
// a 5.2 value into a 5.1 block on the same table.
func TestFable52Snapshots(t *testing.T) {
	h, err := Load()
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	tab := h.TableAt(mustParseDate(t, "2026-11-09"))
	if tab.Version != "2026-11-09" {
		t.Fatalf("TableAt(2026-11-09).Version = %q, want 2026-11-09", tab.Version)
	}
	want := ModelRate{
		InputPerMtok:        8.00,
		OutputPerMtok:       40.00,
		CacheReadPerMtok:    0.20,
		CacheWrite5mPerMtok: 10.00,
		CacheWrite1hPerMtok: 16.00,
	}
	for _, model := range []string{"claude-fable-5-2", "claude-mythos-5-2"} {
		got, ok := tab.Models[model]
		if !ok {
			t.Errorf("Models[%q] missing from 2026-11-09", model)
			continue
		}
		if got != want {
			t.Errorf("Models[%q] = %+v, want %+v", model, got, want)
		}
	}
	prev := ModelRate{
		InputPerMtok:        10.00,
		OutputPerMtok:       50.00,
		CacheReadPerMtok:    0.25,
		CacheWrite5mPerMtok: 12.50,
		CacheWrite1hPerMtok: 20.00,
	}
	for _, model := range []string{"claude-fable-5-1", "claude-mythos-5-1"} {
		got, ok := tab.Models[model]
		if !ok {
			t.Errorf("Models[%q] missing from 2026-11-09 (carry-forward broken)", model)
			continue
		}
		if got != prev {
			t.Errorf("Models[%q] = %+v, want %+v (5.1 rates must stay on the previous generation)", model, got, prev)
		}
	}
}

// TestFable52Resolution pins the pricing_version stamped and the resolved cost
// for Claude Fable 5.2 / Mythos 5.2 around the 2026-11-09 snapshot. Row 1 is
// the rescue path for rows ingested before the snapshot existed (fall-forward,
// issue #368 semantics): without it those turns stay at $0 and pricing_unknown.
// The last row proves the 5.1 generation keeps its own rate on the same table
// (issue #579).
func TestFable52Resolution(t *testing.T) {
	h, err := Load()
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	const Mtok = 1_000_000
	cases := []struct {
		name        string
		ts          time.Time
		model       string
		input       int64
		cacheRead   int64
		wantVersion string
		wantCost    float64
	}{
		{"fall-forward before snapshot", time.Date(2026, 11, 8, 12, 0, 0, 0, time.UTC), "claude-fable-5-2", Mtok, 0, "2026-11-09", 8.00},
		{"exact snapshot date", time.Date(2026, 11, 9, 0, 0, 0, 0, time.UTC), "claude-fable-5-2", Mtok, 0, "2026-11-09", 8.00},
		{"after snapshot", time.Date(2026, 11, 10, 12, 0, 0, 0, time.UTC), "claude-fable-5-2", Mtok, 0, "2026-11-09", 8.00},
		{"mythos 5.2 input", time.Date(2026, 11, 9, 0, 0, 0, 0, time.UTC), "claude-mythos-5-2", Mtok, 0, "2026-11-09", 8.00},
		{"fable 5.2 cache read", time.Date(2026, 11, 9, 0, 0, 0, 0, time.UTC), "claude-fable-5-2", 0, Mtok, "2026-11-09", 0.20},
		{"mythos 5.2 cache read", time.Date(2026, 11, 9, 0, 0, 0, 0, time.UTC), "claude-mythos-5-2", 0, Mtok, "2026-11-09", 0.20},
		{"fable 5.1 keeps its own rate", time.Date(2026, 11, 9, 0, 0, 0, 0, time.UTC), "claude-fable-5-1", Mtok, 0, "2026-11-09", 10.00},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			m := parse.Message{
				Timestamp:       tc.ts,
				Model:           tc.model,
				InputTokens:     tc.input,
				CacheReadTokens: tc.cacheRead,
			}
			cost, version, unknown := h.CostFor(m)
			if unknown {
				t.Fatal("unknown = true, want false")
			}
			if version != tc.wantVersion {
				t.Errorf("version = %q, want %q", version, tc.wantVersion)
			}
			if cost != tc.wantCost {
				t.Errorf("cost = %v, want %v", cost, tc.wantCost)
			}
		})
	}
}

// TestClaude56Snapshots pins the Claude Opus 5.6 and Claude Sonnet 5.6 rates
// introduced by the 2026-12-21 snapshot (issue #605). Cache reads are 0.05x
// base input for both, per the pricing page's footnote, not the standard 0.1x.
// There is no "5.5 keeps its own rate" guard: the 5.6 rates equal the 5.5 rates
// on this table, so it could not catch a 5.6 value leaking into a 5.5 block.
// The neighbour checks use Opus 5 and Sonnet 5 instead, which keep 0.1x cache
// reads.
func TestClaude56Snapshots(t *testing.T) {
	h, err := Load()
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	tab := h.TableAt(mustParseDate(t, "2026-12-21"))
	if tab.Version != "2026-12-21" {
		t.Fatalf("TableAt(2026-12-21).Version = %q, want 2026-12-21", tab.Version)
	}
	want := map[string]ModelRate{
		"claude-opus-5-6": {
			InputPerMtok:        4.00,
			OutputPerMtok:       20.00,
			CacheReadPerMtok:    0.20,
			CacheWrite5mPerMtok: 5.00,
			CacheWrite1hPerMtok: 8.00,
		},
		"claude-sonnet-5-6": {
			InputPerMtok:        2.00,
			OutputPerMtok:       10.00,
			CacheReadPerMtok:    0.10,
			CacheWrite5mPerMtok: 2.50,
			CacheWrite1hPerMtok: 4.00,
		},
	}
	for model, rate := range want {
		got, ok := tab.Models[model]
		if !ok {
			t.Errorf("Models[%q] missing from 2026-12-21", model)
			continue
		}
		if got != rate {
			t.Errorf("Models[%q] = %+v, want %+v", model, got, rate)
		}
	}
	prevCacheRead := map[string]float64{
		"claude-opus-5":   0.50,
		"claude-sonnet-5": 0.20,
	}
	for model, rate := range prevCacheRead {
		got, ok := tab.Models[model]
		if !ok {
			t.Errorf("Models[%q] missing from 2026-12-21 (carry-forward broken)", model)
			continue
		}
		if got.CacheReadPerMtok != rate {
			t.Errorf("Models[%q].CacheReadPerMtok = %v, want %v (must stay at 0.1x input)", model, got.CacheReadPerMtok, rate)
		}
	}
}

// TestClaude56Resolution pins the pricing_version stamped and the resolved cost
// for Claude Opus 5.6 and Claude Sonnet 5.6 around the 2026-12-21 snapshot. The
// first two rows are the rescue path for turns dated before the snapshot
// (fall-forward, issue #368 semantics): without it they stay at $0 and
// pricing_unknown (issue #605).
func TestClaude56Resolution(t *testing.T) {
	h, err := Load()
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	const Mtok = 1_000_000
	cases := []struct {
		name        string
		ts          time.Time
		model       string
		input       int64
		cacheRead   int64
		wantVersion string
		wantCost    float64
	}{
		{"opus 5.6 fall-forward before snapshot", time.Date(2026, 12, 20, 12, 0, 0, 0, time.UTC), "claude-opus-5-6", Mtok, 0, "2026-12-21", 4.00},
		{"sonnet 5.6 fall-forward before snapshot", time.Date(2026, 12, 20, 12, 0, 0, 0, time.UTC), "claude-sonnet-5-6", Mtok, 0, "2026-12-21", 2.00},
		{"opus 5.6 on snapshot date", time.Date(2026, 12, 21, 0, 0, 0, 0, time.UTC), "claude-opus-5-6", Mtok, 0, "2026-12-21", 4.00},
		{"sonnet 5.6 on snapshot date", time.Date(2026, 12, 21, 0, 0, 0, 0, time.UTC), "claude-sonnet-5-6", Mtok, 0, "2026-12-21", 2.00},
		{"opus 5.6 after snapshot", time.Date(2026, 12, 22, 12, 0, 0, 0, time.UTC), "claude-opus-5-6", Mtok, 0, "2026-12-21", 4.00},
		{"opus 5.6 cache read at 0.05x", time.Date(2026, 12, 21, 0, 0, 0, 0, time.UTC), "claude-opus-5-6", 0, Mtok, "2026-12-21", 0.20},
		{"sonnet 5.6 cache read at 0.05x", time.Date(2026, 12, 21, 0, 0, 0, 0, time.UTC), "claude-sonnet-5-6", 0, Mtok, "2026-12-21", 0.10},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			m := parse.Message{
				Timestamp:       tc.ts,
				Model:           tc.model,
				InputTokens:     tc.input,
				CacheReadTokens: tc.cacheRead,
			}
			cost, version, unknown := h.CostFor(m)
			if unknown {
				t.Fatal("unknown = true, want false")
			}
			if version != tc.wantVersion {
				t.Errorf("version = %q, want %q", version, tc.wantVersion)
			}
			if cost != tc.wantCost {
				t.Errorf("cost = %v, want %v", cost, tc.wantCost)
			}
		})
	}
}

// TestHistory_ContentHash pins that ContentHash covers snapshot CONTENTS, not
// just the set of version strings — the guard issue #512 needs so an in-place
// edit to an existing snapshot (new model, corrected rate) is distinguishable
// from an untouched one.
func TestHistory_ContentHash(t *testing.T) {
	baseTables := func() []Table {
		return []Table{
			{
				Version:  "2026-01-01",
				Currency: "USD",
				Models: map[string]ModelRate{
					"modelA": {InputPerMtok: 10, OutputPerMtok: 50},
					"modelB": {InputPerMtok: 20, OutputPerMtok: 60},
				},
			},
			{
				Version:  "2026-02-01",
				Currency: "USD",
				Models: map[string]ModelRate{
					"modelA": {InputPerMtok: 8, OutputPerMtok: 40},
				},
			},
		}
	}

	t.Run("identical histories hash equal and stably", func(t *testing.T) {
		h1, err := HistoryForTest(baseTables())
		if err != nil {
			t.Fatalf("HistoryForTest: %v", err)
		}
		h2, err := HistoryForTest(baseTables())
		if err != nil {
			t.Fatalf("HistoryForTest: %v", err)
		}
		hash1 := h1.ContentHash()
		hash2 := h2.ContentHash()
		if hash1 == "" {
			t.Fatal("ContentHash() returned empty string")
		}
		if hash1 != hash2 {
			t.Errorf("ContentHash() = %q for h1, %q for h2, want equal for identical content", hash1, hash2)
		}
		// Calling it twice on the same History must be stable (no hidden
		// mutation, no map-iteration-order dependence).
		if again := h1.ContentHash(); again != hash1 {
			t.Errorf("ContentHash() called twice on same History = %q then %q, want stable", hash1, again)
		}
	})

	t.Run("single rate difference changes the hash", func(t *testing.T) {
		base, err := HistoryForTest(baseTables())
		if err != nil {
			t.Fatalf("HistoryForTest: %v", err)
		}
		edited := baseTables()
		editedModelA := edited[0].Models["modelA"]
		editedModelA.OutputPerMtok = 51 // was 50
		edited[0].Models["modelA"] = editedModelA
		editedHist, err := HistoryForTest(edited)
		if err != nil {
			t.Fatalf("HistoryForTest: %v", err)
		}
		if base.ContentHash() == editedHist.ContentHash() {
			t.Error("ContentHash() unchanged after editing one rate on one model, want different hash")
		}
		// The version set is identical — this is exactly the case the old
		// version-set-only fingerprint missed.
		if strings.Join(base.Versions(), ",") != strings.Join(editedHist.Versions(), ",") {
			t.Fatalf("test setup invalid: version sets differ")
		}
	})

	t.Run("model key difference changes the hash", func(t *testing.T) {
		base, err := HistoryForTest(baseTables())
		if err != nil {
			t.Fatalf("HistoryForTest: %v", err)
		}
		edited := baseTables()
		edited[1].Models["modelC"] = ModelRate{InputPerMtok: 8, OutputPerMtok: 40}
		editedHist, err := HistoryForTest(edited)
		if err != nil {
			t.Fatalf("HistoryForTest: %v", err)
		}
		if base.ContentHash() == editedHist.ContentHash() {
			t.Error("ContentHash() unchanged after adding a model key, want different hash")
		}
	})

	// tieredTables is baseTables with a long_context tier on the first
	// table's modelA; the existing subtests keep their untiered fixtures.
	tieredTables := func() []Table {
		tabs := baseTables()
		a := tabs[0].Models["modelA"]
		a.LongContext = LongContextRate{
			OverPromptTokens:    100_000,
			InputPerMtok:        50,
			OutputPerMtok:       250,
			CacheReadPerMtok:    5,
			CacheWrite5mPerMtok: 62.5,
			CacheWrite1hPerMtok: 100,
		}
		tabs[0].Models["modelA"] = a
		return tabs
	}
	tierCases := []struct {
		name  string
		base  func() []Table
		edit  func(*LongContextRate)
		label string
	}{
		{"editing long_context.input_per_mtok changes the hash", tieredTables, func(lc *LongContextRate) { lc.InputPerMtok = 51 }, "editing tier input"},
		{"editing long_context.output_per_mtok changes the hash", tieredTables, func(lc *LongContextRate) { lc.OutputPerMtok = 251 }, "editing tier output"},
		{"editing long_context.cache_read_per_mtok changes the hash", tieredTables, func(lc *LongContextRate) { lc.CacheReadPerMtok = 6 }, "editing tier cache_read"},
		{"editing long_context.cache_write_5m_per_mtok changes the hash", tieredTables, func(lc *LongContextRate) { lc.CacheWrite5mPerMtok = 63.5 }, "editing tier cache_write_5m"},
		{"editing long_context.cache_write_1h_per_mtok changes the hash", tieredTables, func(lc *LongContextRate) { lc.CacheWrite1hPerMtok = 101 }, "editing tier cache_write_1h"},
		{"editing the long_context threshold changes the hash", tieredTables, func(lc *LongContextRate) { lc.OverPromptTokens = 200_000 }, "editing the tier threshold"},
		{"adding a long_context tier changes the hash", baseTables, nil, "adding a tier"},
	}
	for _, tc := range tierCases {
		t.Run(tc.name, func(t *testing.T) {
			before, err := HistoryForTest(tc.base())
			if err != nil {
				t.Fatalf("HistoryForTest: %v", err)
			}
			edited := tieredTables()
			if tc.edit != nil {
				a := edited[0].Models["modelA"]
				tc.edit(&a.LongContext)
				edited[0].Models["modelA"] = a
			}
			after, err := HistoryForTest(edited)
			if err != nil {
				t.Fatalf("HistoryForTest: %v", err)
			}
			if before.ContentHash() == after.ContentHash() {
				t.Errorf("ContentHash() unchanged after %s, want different hash", tc.label)
			}
		})
	}

	t.Run("separator characters in a model name do not collide", func(t *testing.T) {
		// With bare '|' / '\n' separators, a single model named
		// "foo|1|1|1|1|1\nzbar" serialises to the same byte stream as the
		// two models "foo" and "zbar"; %q-quoted fields keep them distinct.
		one := ModelRate{InputPerMtok: 1, OutputPerMtok: 1, CacheReadPerMtok: 1, CacheWrite5mPerMtok: 1, CacheWrite1hPerMtok: 1}
		two := ModelRate{InputPerMtok: 2, OutputPerMtok: 2, CacheReadPerMtok: 2, CacheWrite5mPerMtok: 2, CacheWrite1hPerMtok: 2}
		split, err := HistoryForTest([]Table{{
			Version: "2026-01-01", Currency: "USD",
			Models: map[string]ModelRate{"foo": one, "zbar": two},
		}})
		if err != nil {
			t.Fatalf("HistoryForTest: %v", err)
		}
		joined, err := HistoryForTest([]Table{{
			Version: "2026-01-01", Currency: "USD",
			Models: map[string]ModelRate{"foo|1|1|1|1|1\nzbar": two},
		}})
		if err != nil {
			t.Fatalf("HistoryForTest: %v", err)
		}
		if split.ContentHash() == joined.ContentHash() {
			t.Error("ContentHash() collided for a model name containing separator characters")
		}
	})

	t.Run("Load() returns a non-empty hash", func(t *testing.T) {
		h, err := Load()
		if err != nil {
			t.Fatalf("Load: %v", err)
		}
		if hash := h.ContentHash(); hash == "" {
			t.Error("ContentHash() on embedded history returned empty string")
		}
	})
}
