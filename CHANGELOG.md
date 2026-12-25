# Changelog

All notable changes to ccpulse are documented here.
The format is based on [Keep a Changelog](https://keepachangelog.com/).

## [0.16.0] — 2026-12-25

### Added
- `ccpulse status --stdin` reads the JSON that Claude Code pipes to every
  statusline command and stores its 5h and 7d quota numbers. Anthropic's
  usage API can answer 429 for hours, which left the quota bars hours old;
  the statusline numbers are fresh and cost no request. `status`, the Stop
  hook and the TUI then show the newest 5h/7d reading from either source,
  also when the API call fails or there is no OAuth credential. It is
  opt-in: add `--stdin` to the `ccpulse status` call in your statusline.
  The README's "Fresh quota from the statusline" section has recipes for
  ccstatusline and a plain script (#568, #585)
- `status --json`: `quota_source` can now be `"statusline"`, and the new
  `api_updated_at` field says when the API-only numbers (the Fable row,
  extra usage) were fetched. It is omitted when there is no API data
  (#568, #585)
- The TUI adds a dim age such as `· 3h old` to the Fable row once the API
  data behind it is over an hour old, and `doctor` reports when the last
  statusline reading arrived (#568, #585)
- Pricing snapshot `2026-12-21` with Claude Opus 5.6 at $4 / $20 / $0.20 /
  $5 / $8 and Claude Sonnet 5.6 at $2 / $10 / $0.10 / $2.50 / $4 per MTok.
  Cache reads are 0.05× base input on both. Their turns previously priced
  at $0 and were flagged `pricing_unknown`; the new snapshot changes the
  recost fingerprint, so cached rows are repriced once on the next launch
  with no manual step (#605, #610)

### Changed
- While statusline data is fresh (newest reading under 10 minutes old),
  ccpulse asks the usage API at most every 30 minutes instead of every 3.
  Without `--stdin` in your statusline nothing changes (#568, #585)

### Fixed
- In time zones where daylight saving starts at midnight (e.g. Santiago,
  Havana, Cairo), the 24h chart no longer shows the day before the change
  twice or starts the days after it at the wrong hour (#547, #592)

### Internal
- Go toolchain 1.26.10 → 1.26.12, clearing GO-2026-6859, GO-2026-7049,
  GO-2026-7051 and GO-2026-7052 (all `net/http`), which had turned
  vulncheck red. Release binaries are built with 1.26.12 from this version
  on (#583, #584, #606, #608)
- `chart.go`, `cache.go` and `main.go` are split by responsibility, and the
  duplicated sub-day bucket queries, spring ticks, chart layout and
  crossfade code each moved into one shared helper. No behaviour change
  (#422, #424, #428, #597, #600, #601)
- Debug log: the `cache.IOTokenBuckets` and `cache.CostBuckets` records are
  now one `cache.subDayBuckets` record with a `unit` attribute (#597). The
  usage API's 429 warning carries `retry_after_s` (#585)
- Breakdown cells format their fixed-width slots with `fmt` instead of
  lipgloss: about a third less time and allocations per cell, with
  byte-identical output (#478, #594)
- The nightly label-triage workflow is gone; pricing-drift issues get their
  labels when they are opened (#607, #609)
- Bump `modernc.org/sqlite` 1.61.1 → 1.64.0 and `charmbracelet/x/ansi`
  0.11.9 → 0.12.1 (#589, #591, #604), `bubbletea` 1.3.10 → 1.3.11,
  `bubbles` 1.0.0 → 1.0.1, `lipgloss` 1.1.0 → 1.1.1 and
  `charmbracelet/log` 1.0.0 → 1.0.1 (#604), `actions/setup-go` 7.0.0 →
  7.1.0 (#588), and `anthropics/claude-code-action` 1.0.259 → 1.0.293
  (#578, #588, #590, #602)

## [0.15.0] — 2026-11-10

### Added
- Pricing snapshot `2026-11-09` with Claude Fable 5.2 and Claude Mythos 5.2
  at $8 / $40 / $0.20 / $10 / $16 per MTok. Cache reads are 0.025× base
  input, the same footnote as the 5.1 models. Their turns previously priced
  at $0 and were flagged `pricing_unknown`; the new snapshot changes the
  recost fingerprint, so cached rows are repriced once on the next launch
  with no manual step. The bare `fable` / `mythos` aliases stay at Fable 5
  rates (#579, #580)

### Fixed
- At 24h zoom, a scrolled-back chart no longer drifts one day to the left
  when it refreshes (a new transcript write, a resize or a unit toggle)
  (#573, #572)
- In the bar views (cost and output tokens), a scrolled-back chart keeps its
  left-edge day when older history is backfilled and across zoom changes.
  Zooming from 24h into 15m or 1h opens at that day's midnight instead of a
  few hours into it, and a full `z` cycle returns to the same day rather
  than the one before (#574, #575)
- Homebrew: the cask uses `postflight_steps` to clear the macOS quarantine
  attribute, so brew no longer prints "Calling `postflight` is deprecated!"
  on every command that loads the cask (#526, #581)

### Internal
- Go toolchain 1.26.9 → 1.26.10, clearing GO-2026-6809 (`crypto/x509`),
  which had turned vulncheck red. Release binaries are built with 1.26.10
  from this version on (#571, #572)
- `.goreleaser.yml` moves the cask hook to `hooks.post.install_steps`, which
  needs GoReleaser 2.19 or newer. The release workflow's `~> v2` already
  resolves past that; a local snapshot build needs the same (#526, #581)
- Bump `modernc.org/sqlite` 1.60.1 → 1.61.1 (#569, #576, #577) and
  `anthropics/claude-code-action` 1.0.251 → 1.0.259 (#570)

## [0.14.0] — 2026-10-18

### Added
- Pricing snapshot `2026-10-08` with Claude Haiku 5.5 at $0.10 / $0.50 /
  $0.01 / $0.125 / $0.20 per MTok. Haiku 5.5 is the first model priced by
  request size: a prompt over 100,000 tokens (input plus cache reads and
  writes; output does not count) bills every token kind, output included,
  at 5× ($0.50 / $2.50 / $0.05 / $0.625 / $1.00). Snapshots carry this as an
  optional per-model `long_context` tier, validated like the base rates.
  Haiku 5.5 turns previously priced at $0 and were flagged
  `pricing_unknown`; the new snapshot changes the recost fingerprint, so
  cached rows are repriced once on the next launch with no manual step
  (#559, #564)

### Changed
- Sonnet 5.5 cache reads are $0.10 per MTok (0.05× base input, the same
  footnote as Opus 5.5) instead of $0.20 for turns dated 2026-10-08 UTC or
  later. Earlier turns keep $0.20. The same one-time recost applies
  (#559, #564)

### Internal
- Go toolchain 1.25.13 → 1.26.9. Go 1.25 is out of upstream support, and
  1.26.9 clears nine standard-library advisories (net/http, net/textproto,
  crypto/tls) that had turned vulncheck red. Building from source now needs
  Go 1.26; `govulncheck` moves v1.7.0 → v1.8.0 in CI and `make vulncheck`
  (#555, #558, #562, #563)
- pricing-drift: the checker compares the pricing page's prompt-length rows
  against `long_context` and treats a tier mismatch in either direction as
  drift (#559, #564)
- Bump `modernc.org/sqlite` 1.59.0 → 1.60.1 (#558),
  `NimbleMarkets/ntcharts` 0.5.1 → 0.5.2 (#560), `charmbracelet/x/ansi`
  0.11.8 → 0.11.9 (#565), `goreleaser/goreleaser-action` 7.2.3 → 7.3.0
  (#566), `actions/upload-artifact` 7.0.1 → 7.0.2 and
  `actions/download-artifact` 8.0.1 → 8.0.2 (#561), and
  `anthropics/claude-code-action` 1.0.234 → 1.0.251 (#557, #561, #566)

## [0.13.0] — 2026-10-03

### Added
- Pricing snapshot `2026-09-28` with Claude Sonnet 5.5 at $2 / $10 / $0.20 /
  $2.50 / $4 per MTok, the same as Sonnet 5, with the standard 0.1× cache
  multiplier. Sonnet 5.5 turns previously priced at $0 and were flagged
  `pricing_unknown`; the new snapshot changes the recost fingerprint, so
  cached rows are repriced once on the next launch with no manual step
  (#551, #552)
- `doctor` reports how many assistant lines the parser refused in
  transcripts modified over the last 7 days
  (`ℹ transcript admission (7d): 0 of 19799 assistant lines refused`). It
  turns ✗ once refusals reach 1% with at least 5 lines refused, which is
  what a Claude Code transcript-format change that ccpulse no longer
  understands looks like: totals quietly under-counted. The line prints
  counts only, never paths or content (#532, #553)

### Changed
- An assistant transcript line counts as billed spend only when it carries
  a transcript envelope: a non-empty `sessionId` and `uuid`, checked before
  the timestamp guard. Before, `"type":"assistant"` alone was enough, so a
  hand-written fixture or another tool's JSONL under `projects_root` was
  counted as real spend — the file behind #527 was one. Refused lines go to
  `parse-errors.log` naming the missing key, and an assistant line that
  fails to decode (e.g. a usage field changing JSON type) is reported as
  such instead of as a generic JSON error. Existing cache rows are
  untouched; `ccpulse index --rebuild` applies the rule to already-indexed
  data (#532, #553)

### Internal
- Tests: embedded pricing snapshots are checked for filename/version drift,
  unknown fields and duplicate keys, and snapshot resolution is pinned to
  the UTC date under a non-UTC local zone (#551, #552). A scrubbed
  real-session transcript fixture pins the envelope rule, and the ingest
  tests assert how many rows landed rather than just `err == nil` (#532,
  #553)
- Bump `anthropics/claude-code-action` 1.0.228 → 1.0.234 (#550)

## [0.12.0] — 2026-09-22

### Added
- Pricing snapshot `2026-09-22` with Claude Opus 5.5 at $4 / $20 / $0.20 /
  $5 / $8 per MTok. Cache hits and refreshes on Opus 5.5 are 0.05× base
  input (a footnote on the pricing page), not the standard 0.1×. Opus 5.5
  turns previously priced at $0 and were flagged `pricing_unknown`; the new
  snapshot changes the recost fingerprint, so cached rows are repriced once
  on the next launch with no manual step (#543, #544)
- `doctor` reports the cache's time span and flags an implausible oldest row
  (anything before 2020, which catches both Go's zero time and the Unix
  epoch) with `ccpulse index --rebuild` as the fix. The `parse-errors.log`
  line now reports a record count as ℹ instead of grading the file size ✓
  (#527, #530)

### Changed
- The usage line chart (`u`) renders only the visible window instead of the
  full history canvas. A refresh on a 20,000-column history drops from
  ~625 ms and ~740 MiB to ~5 ms and ~5.5 MiB, and stays flat as history
  grows. A line-mode scroll keypress is now a windowed re-render (~3 ms)
  rather than a pure offset, the same trade the bar views made in #255. The
  u-toggle, zoom and breakdown-slide line frames no longer let points just
  outside the window stretch the x-scale, so they stop popping by 1–3% when
  they settle into the steady frame (#528, #539)
- The chart's scrollable history is capped at 50,000 columns of canvas:
  ~520 days at the 15m zoom, ~5.7 years at 1h and ~11.4 years at 24h. Older
  history is clipped from the chart's left edge only; the cache and
  `status --json` are unaffected (#527, #530, #528, #539)
- The usage-API backoff window is persisted to
  `<cacheDir>/usage-backoff.json`, so short-lived processes (the statusline's
  `ccpulse status --json` every 5 s, Stop hooks) honour it alongside the TUI.
  Before, a statusline could hit a rate-limited endpoint every ~1.4 s and
  grow `ccpulse.log` by hundreds of MB. Consecutive 429s escalate
  6 → 12 → 24 → 30 minutes, `Retry-After` is honoured up to an hour, and any
  other failure backs off at the base cadence. The 429 warning is logged once
  per backoff window, without the response body. `status --json` output is
  unchanged (#529, #535)
- Counting 24h buckets is O(1) instead of a day-by-day walk that ran on every
  line-mode scroll keypress and breakdown-slide frame: ~53–132 µs down to
  ~84 ns at 1,666–4,166 days of history (#542, #548)

### Fixed
- A single transcript line with a missing or year-1 `timestamp` no longer
  bricks the TUI (~100% CPU, >10 GB resident, no first frame). Such lines are
  refused at parse time and recorded in `parse-errors.log`. The chart's left
  edge is also clamped to the column ceiling, so one bogus old row can no
  longer size the canvas across two millennia. `index --rebuild` no longer
  re-adds the poisoned row (#527, #530)
- A `usage.json` whose `updated_at` lies in the future, e.g. after a backward
  clock step, is treated as stale. Before, it was served as `cache_fresh`
  with zero API calls until the wall clock caught up (#534, #536)

### Internal
- CI: `govulncheck` pinned to v1.7.0 in both CI and `make vulncheck`, the
  last release that resolves under Go 1.25. The job had been failing on
  `@latest` without scanning anything (#531, #533)
- The line chart's label row and plot window derive their canvas width from
  one helper (#540, #546), and `buildLineChart` no longer shadows its `to`
  parameter with the dot-aligned range end (#541, #545)
- pricing-drift: a temporary diagnostic run traced the scheduled job's
  failures to a revoked OAuth token, then was reverted (#522, #523, #524)
- Bump `modernc.org/sqlite` 1.57.0 → 1.59.0 (#520, #537) and
  `anthropics/claude-code-action` 1.0.210 → 1.0.228 (#521, #525, #538)

## [0.11.0] — 2026-09-02

### Added
- Pricing snapshot `2026-09-02` with Claude Fable 5.1 and Claude Mythos 5.1
  at $10 / $50 / $0.25 / $12.50 / $20 per MTok. Cache hits and refreshes on
  these two models are 0.025× base input (an explicit footnote on the
  pricing page), four times cheaper than Fable 5; the other four rates match.
  The bare `fable` / `mythos` aliases stay era-frozen at Fable 5 rates, the
  same way `opus` was never re-pointed past Opus 4.1 (#511, #513)

### Changed
- Sonnet 5's $2 / $10 per MTok introductory rates are now the standard price:
  the `2026-09-01` snapshot no longer carries the cancelled $3 / $15
  increase, so Sonnet 5 messages dated September 1 or later are priced
  correctly instead of ~50% too high. Sonnet 4.x and the bare `sonnet` alias
  are unchanged (#496, #498)
- The startup recost fingerprint now covers snapshot *contents*, not just
  the set of snapshot versions: an in-place edit to an existing pricing
  snapshot (an added model, a corrected rate) triggers exactly one
  `AutoRecost` on the next launch instead of waiting for a manual
  `ccpulse recost`. Because the stored fingerprint format changed, the first
  launch after upgrading runs that one-time recost for every cache — bounded
  by the existing 5 s timeout, and only rows whose cost, version or
  unknown flag actually differ are rewritten (#512, #517)
- Pricing snapshots are validated when loaded: a missing or empty `models`
  object, an empty model name, or any rate that is missing, zero, negative
  or non-finite is rejected up front instead of silently pricing that
  dimension at $0 with `pricing_unknown = false`. The carry-forward test now
  compares every rate between consecutive snapshots and requires intentional
  changes to be declared explicitly (#514, #518)

### Fixed
- A quota poll landing mid-animation no longer desyncs the viewport from the
  chart: spring, unit-toggle and zoom frames re-sync the viewport height on
  every frame, so the x-labels no longer float one row up and the header's
  top border is no longer pushed off-screen until the animation settles
  (#499, #500)

### Internal
- Go toolchain 1.25.12 → 1.25.13, clearing four reachable standard-library
  vulnerabilities flagged by govulncheck (#508, #509)
- The pricing-drift checker treats every bare alias (any `models` key
  without a `claude-` prefix) as informational, so the era-frozen `fable` /
  `mythos` aliases cannot raise a false drift report (#515, #516)
- Tests: two breakdown tests now assert the layout constants they silently
  depended on (#482, #502); the full-lifecycle `runTUI` tests bound their
  wait so a dropped `q` fails one test instead of the whole package (#492,
  #503)
- Bump `modernc.org/sqlite` 1.55.0 → 1.57.0, `charmbracelet/x/ansi`
  0.11.7 → 0.11.8, `lucasb-eyer/go-colorful` 1.4.0 → 1.4.1 (#493, #504,
  #506) and `anthropics/claude-code-action` 1.0.183 → 1.0.210 (#494, #505,
  #507, #510)

## [0.10.0] — 2026-08-10

### Added
- Models breakdown panel: `m` slides in a per-model breakdown — cost, tokens
  and share over the chart's visible window — in the same box as the projects
  panel, and `p`/`m` swap panels with a sequential down-then-up slide. Model
  ids render as derived display names (`claude-opus-4-7` → `Opus 4.7`), dated
  and undated variants folding into one row; ids that aren't unambiguously
  modern Claude ids show verbatim. Zero-contribution rows (e.g. `<synthetic>`)
  are hidden, and unpriced models are kept at $0 so the panel's token total
  reconciles with the projects panel (#475, #476, #484, #485)
- Zoom level and active view persist across restarts: `z`/`u` immediately
  write `<cacheDir>/ui-state.toml` (0600, written atomically), and the next
  launch opens where you left off. A missing or corrupt file falls back
  silently to the defaults (15m / cost) (#490, #491)

### Changed
- Billed `usage.iterations` entries served by a different model than the
  turn's — refused fallback attempts, cross-model advisor calls — now expand
  at parse time into per-model attempt rows (`message_id` keyed
  `<id>:it:<idx>`), so the models panel, projects panel, chart buckets and
  recost all attribute those tokens and their cost to the model that actually
  consumed them. Cache schema bumped v11 → v12 (no schema-text change): the
  first launch after upgrading wipes and re-indexes the message cache from
  JSONL to backfill attempt rows, preserving Anthropic quota history;
  per-model totals shift accordingly (#456, #487)
- The breakdown slide settles the moment its integer height arrives and skips
  re-renders while the painted state is unchanged: a projects↔models swap
  drops from 134 to ~74 ticks, eliminating ~660 ms of CPU and ~640 MB of
  allocation churn per swap, and the dead pause at height 0 between swap legs
  is gone. Mid-slide ←/→ scrolls and quota-driven header growth still repaint
  immediately (#477, #489)

### Fixed
- A bare dated model id (e.g. `-20250101`) no longer folds to the empty
  string — the cache's reserved unknown-model sentinel — so it renders as its
  own row in the models panel instead of being reclassified as
  "(unknown model)" and force-sorted last (#479, #488)

### Internal
- Bump `modernc.org/sqlite` 1.54.0 → 1.55.0 (#486) and the gha-deps group:
  `actions/checkout` 7.0.0 → 7.0.1, `anthropics/claude-code-action`
  1.0.178 → 1.0.183 (#474)

## [0.9.0] — 2026-07-25

### Added
- Pricing snapshot for 2026-07-24 with Claude Opus 5 rates ($5 / $25 per Mtok
  in/out, $0.50 cache-read, $6.25 / $10 cache-write 5m / 1h). The same rates are
  propagated into the future-dated 2026-09-01 snapshot, so Opus 5 stays costed
  past the Sonnet 5 introductory window. Opus 5 usage previously priced at $0
  and was stamped `pricing_unknown`; because the new snapshot changes the recost
  fingerprint, cached messages are re-stamped once on next launch and historical
  totals rise by the accumulated Opus 5 spend — no other model's cost moves
  (#470, #471)

### Internal
- Pricing snapshots are now asserted by full `ModelRate` equality
  (`TestOpus5Snapshots`, plus `2026-07-24` added to `TestSonnet5Snapshots`)
  rather than resolution alone, which had left four of five rates per model
  unpinned. The pricing-drift checker's generated fix instruction also covers
  corrected rates as well as new models, names the resolved effective snapshot,
  and warns that inserting a snapshot shifts date-pinned test expectations
  (#471)

## [0.8.0] — 2026-07-22

### Added
- Scoped per-model weekly limits in the quota header: for accounts whose usage
  API reports `weekly_scoped` ceilings, the header renders one gradient bar per
  model below the 5h and 7d bars, each with its own reset countdown; the cache
  parses and persists the usage-API `limits` array into a new `usage_limits`
  table. `status --json` gains an additive `scoped_limits` array. Accounts
  without scoped limits render the same header as before (#458, #463, #467)
- The parser now persists two more fields of the Claude Code JSONL envelope per
  turn — the top-level `effort` field and, when informative, the verbatim
  `message.usage.iterations` blob (e.g. multi-model fallback attempts). Storage
  only; groundwork for multi-model cost attribution (#464)

### Changed
- Cache schema bumped v8 → v11 across this release (the new `usage_limits` table
  and its per-model dedupe key, plus the stored `effort` / `iterations_json`
  columns). Existing caches rebuild automatically on first launch, preserving
  Anthropic quota history (#458, #462, #464)

### Fixed
- The quota poller now logs `RecordUsageSample` / `PruneUsageSamples` errors
  instead of silently discarding them — a dropped usage sample or a persistently
  failing prune (unbounded table growth) is now visible in the log rather than
  surfacing only as an unexplained gap in usage history (#461)

### Internal
- pricing-drift CI now compares the currently-effective pricing snapshot rather
  than the lexically-largest one, so a future-dated snapshot no longer trips the
  drift check (396a94c)
- Bump `actions/setup-go` 6.5.0 → 7.0.0 (#454), `anthropics/claude-code-action`
  (#451, #453), and `modernc.org/sqlite` (#452)

## [0.7.0] — 2026-07-08

### Changed
- The quota poller now honors `Retry-After` and backs off on sustained 429s:
  consecutive rate-limits stretch the poll interval 6 → 12 → 24 → 30-min cap
  (a server `Retry-After` is honored past the cap, clamped to 1 h), and any
  non-429 outcome resets to the 3-minute base. One-shot callers
  (`ccpulse status`, first paint) are unchanged and never sleep (#447, #448)

### Internal
- Bump the gha-deps group with 3 updates (#446)

## [0.6.0] — 2026-07-02

### Added
- Animated projects-box toggle: `p` now slides the box open and closed with a
  spring, the chart re-flowing to the freed or reclaimed rows every frame. A
  second `p` mid-slide reverses from the current height; zoom/unit switches
  and data refreshes cut straight to the steady view. All frames render
  within the 60 fps budget, in bar and line modes alike (#416, #436)
- Pricing snapshots for 2026-07-01 (intro) and 2026-09-01 (standard) with
  Claude Sonnet 5 rates, so usage on the new model is costed correctly
  (#443, #444)

### Internal
- Shared bootstrap for `cmd/ccpulse` subcommands: the five divergent "cache
  locked" messages collapse to one canonical hint, and `status` now creates
  the cache directory if missing (#421, #438)
- Bump `modernc.org/sqlite` to 1.53.0 (#439) and the GitHub Actions
  dependency groups (#437, #440, #441, #442)

## [0.5.0] — 2026-06-10

### Added
- Per-project cost & token breakdown in the TUI: a table below the chart,
  aggregated over the chart's currently-visible time window, with each
  repo's worktrees and subdirectories rolled up to the parent repo. Hidden
  by default — press `p` to toggle. Compact token counts, right-aligned
  columns; the box sizes to its content and the chart reclaims the spare
  rows (#408, #409, #410, #411, #413, #414, #415, #420, #429)
- Pricing snapshot for 2026-06-09 with Claude Fable 5 and Mythos 5 rates
  ($10 / $50 per Mtok in/out), so usage on the new models is costed
  correctly (#418, #419)

### Changed
- Cache schema bumped to v8 (new `repo_root` column). Existing caches rebuild
  automatically on first launch to backfill it (#408)

### Fixed
- Projects box no longer shows "no activity in this window" (or data for the
  wrong range) on the usage-line view after zooming or scrolling — its query
  window now follows the chart's visible time range (#430, #431)
- Ingest writes message rows and the file cursor in one transaction, closing
  a crash window that left rows persisted without the cursor advancing
  (forcing a redundant re-parse); a real `GetFile` DB error now logs and
  skips the file instead of silently re-parsing from offset 0 (#401, #405)

### Internal
- Regenerate the demo GIF — smaller file, same tape (#399)
- Bump `modernc.org/sqlite` in the go-deps group (#406)
- Bump the gha-deps group with 2 updates (#407)

## [0.4.0] — 2026-06-02

### Added
- Animated `z` zoom transitions across chart modes: right-anchored width
  squeeze in remaining mode (#375), cross-faded x-axis labels in line mode
  (#383), and a skyline morph in cost/output bar mode (#394)
- `status --json`: today / 7d / 30d token + cost rollups with per-model
  breakdowns (#386)
- `status --json`: live throughput rate (tokens/hr + $/hr) (#388)
- `status --index` flag to backfill new JSONL before reporting (#391)

### Fixed
- Dedupe usage by `message.id` so each assistant turn is counted once — fixes
  an up-to-~100× token/cost over-count on Opus 4.8 turns with interleaved
  thinking and parallel tool use. First launch after upgrade does a one-time
  cache rebuild that preserves Anthropic quota history (#374, #376)
- 7d `slope_pct_per_hour` now uses recency-weighted regression, so dip-recover
  usage series no longer report a flat-zero slope (#395, #397)
- Incremental tail defers an unterminated final line so it never drops the
  last turn (#380)
- Pricing falls forward to a model's earliest-known rate, so usage on a model
  that predates its first pricing snapshot is still costed (#368, #372)

### Internal
- Memoize the immutable chart-bucket tail to cut per-frame rebuild cost
  (#378, #390)
- Bump `modernc.org/sqlite` in the go-deps group (#384)
- Correct the `backfillBeforeStatus` count comment (#392)

## [0.3.0] — 2026-05-29

### Added
- Pricing snapshot for 2026-05-28 with Claude Opus 4.8 rates ($5 / $25 per
  Mtok in/out); Opus 4.8 usage on or after that date is now costed correctly
  (#367)

### Internal
- Wrap the previously-dropped `tx.Commit` error in `cache.InsertMessages` (#365)
- Thread `context.Context` through `pkg/cache` and enable the `noctx` linter
  (#355)
- Enable `gosec` with tuned excludes (#354)
- Enable the `bodyclose`, `misspell`, and `errorlint` linters (#353)

## [0.2.0] — 2026-05-26

### Added
- "Terminal too small" notice when the window is below 80×24 (#357)
- Exact per-bucket numbers on 24h chart bars (#310, #325)
- Chart auto-advances so the right edge tracks "now" (#317)
- 7d reset timer formatted as `5d 12h` / `18h 34m` (#316)
- Underfilling chart data is glued to the right edge (#312)
- Cleaner Y-axis labels on the token chart (#348)
- Status-bar integration cookbook for tmux + starship (#326)

### Fixed
- Quota header no longer wraps on narrow terminals (#319, #322)
- 24h chart stays flush-right while scrolling (#307)

## [0.1.0] — 2026-05-22

Initial public release.

### Added
- Live TUI: 5h + 7d quota bars and a zoomable token/cost histogram
- Anthropic usage-API integration for accurate quota numbers
- `ccpulse status --json` with burn-rate projection
- `ccpulse index` cold-walk indexer
- Distribution: Homebrew tap, .deb / .rpm packages, cross-platform
  binaries (macOS + Linux, amd64 + arm64) with shell completions
