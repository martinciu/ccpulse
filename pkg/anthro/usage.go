package anthro

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"syscall"
	"time"

	"github.com/martinciu/ccpulse/pkg/secfile"
)

// Bucket is one quota dimension (e.g. five_hour, seven_day_sonnet).
// Utilization is a 0-100 percent reported by Anthropic. ResetsAt is the
// server-side reset boundary in RFC3339Nano, or nil when the API reports
// `resets_at: null` (idle 5h window, glitched 7d sample, or
// never-populated bucket like seven_day_omelette).
type Bucket struct {
	Utilization float64    `json:"utilization"`
	ResetsAt    *time.Time `json:"resets_at"`
}

// ExtraUsage describes the pay-as-you-go credit pool. Fields can be zero/null
// when the feature is disabled; Utilization is *float64 because the API
// returns null when MonthlyLimit is 0.
type ExtraUsage struct {
	IsEnabled    bool     `json:"is_enabled"`
	MonthlyLimit float64  `json:"monthly_limit"`
	UsedCredits  float64  `json:"used_credits"`
	Utilization  *float64 `json:"utilization"`
	Currency     string   `json:"currency"`
}

// ScopeModel identifies the model a weekly_scoped limit applies to.
// ID is null in every observed probe; DisplayName carries the label
// (e.g. "Fable").
type ScopeModel struct {
	ID          *string `json:"id"`
	DisplayName *string `json:"display_name"`
}

// LimitScope narrows a limit to a model and/or surface. Surface is kept
// as raw JSON: it is null in every observed probe and guessing a concrete
// struct would turn a future shape change into a decode error that breaks
// the whole usage fetch. json.RawMessage round-trips any shape faithfully.
type LimitScope struct {
	Model   *ScopeModel     `json:"model"`
	Surface json.RawMessage `json:"surface"`
}

// Limit is one entry of the top-level limits array — the forward-looking
// canonical quota representation (issue #455). Kind/Group/Severity are
// free text: enum values beyond the observed ones must not break parsing.
// Non-pointer fields follow the Bucket.Utilization precedent; a JSON null
// into a non-pointer is a decode no-op, so unexpected nulls can't break
// the fetch.
type Limit struct {
	Kind     string      `json:"kind"`
	Group    string      `json:"group"`
	Percent  float64     `json:"percent"`
	Severity string      `json:"severity"`
	ResetsAt *time.Time  `json:"resets_at"`
	Scope    *LimitScope `json:"scope"`
	IsActive bool        `json:"is_active"`
}

// Usage mirrors the /api/oauth/usage response 1:1. Null buckets are
// represented as nil pointers so they round-trip faithfully.
type Usage struct {
	FiveHour            *Bucket     `json:"five_hour"`
	SevenDay            *Bucket     `json:"seven_day"`
	SevenDayOauthApps   *Bucket     `json:"seven_day_oauth_apps"`
	SevenDayOpus        *Bucket     `json:"seven_day_opus"`
	SevenDaySonnet      *Bucket     `json:"seven_day_sonnet"`
	SevenDayCowork      *Bucket     `json:"seven_day_cowork"`
	SevenDayOmelette    *Bucket     `json:"seven_day_omelette"`
	Tangelo             *Bucket     `json:"tangelo"`
	IguanaNecktie       *Bucket     `json:"iguana_necktie"`
	OmelettePromotional *Bucket     `json:"omelette_promotional"`
	ExtraUsage          *ExtraUsage `json:"extra_usage"`
	Limits              []Limit     `json:"limits"`
}

// cacheVersion bumps when the cache envelope shape changes. Old caches are
// treated as missing and overwritten on next fetch.
const cacheVersion = 1

type cacheEnvelope struct {
	V         int             `json:"v"`
	UpdatedAt time.Time       `json:"updated_at"`
	Data      json.RawMessage `json:"data"`
}

type cachedUsage struct {
	Usage     Usage
	UpdatedAt time.Time
}

func readCache(path string) (cachedUsage, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return cachedUsage{}, err
	}
	var env cacheEnvelope
	if err := json.Unmarshal(b, &env); err != nil {
		return cachedUsage{}, fmt.Errorf("parse cache: %w", err)
	}
	if env.V != cacheVersion {
		return cachedUsage{}, fmt.Errorf("cache version %d, want %d", env.V, cacheVersion)
	}
	var u Usage
	if err := json.Unmarshal(env.Data, &u); err != nil {
		return cachedUsage{}, fmt.Errorf("parse cache data: %w", err)
	}
	return cachedUsage{Usage: u, UpdatedAt: env.UpdatedAt}, nil
}

func writeCache(path string, u Usage, when time.Time) error {
	data, err := json.Marshal(u)
	if err != nil {
		return err
	}
	env := cacheEnvelope{V: cacheVersion, UpdatedAt: when.UTC(), Data: data}
	out, err := json.MarshalIndent(env, "", "  ")
	if err != nil {
		return err
	}
	if err := secfile.MkdirAll(filepath.Dir(path)); err != nil {
		return err
	}
	return secfile.WriteFileAtomic(path, out)
}

// Tunable knobs. Vars (not consts) so tests can override apiURL.
var (
	apiURL      = "https://api.anthropic.com/api/oauth/usage"
	cacheTTL    = 3 * time.Minute
	httpTimeout = 5 * time.Second

	// timeNow is the clock seam, same idiom as apiURL. Every freshness and
	// backoff-deadline decision in this package reads it, so a test can
	// step a window forward instead of sleeping through it. Elapsed-time
	// measurement (dur_ms) deliberately keeps using time.Now directly.
	timeNow = time.Now
)

// maxBodySnippet bounds the body bytes that fetchAPI surfaces in the
// non-2xx WARN log. Anthropic error bodies are tiny (~80 bytes) and
// CloudFlare 429 HTML is well under 512.
//
// The snippet is wrapped in strconv.Quote at log sites to keep raw ANSI
// escape sequences / CR / NUL bytes from a malicious or MitM'd response
// from executing in the user's terminal when they tail the debug log.
const maxBodySnippet = 512

// maxBodyRead caps the bytes fetchAPI will pull from the response body.
// Defensive: a misbehaving server shouldn't be able to blow memory. The
// real usage endpoint returns ~1 KB; 64 KiB leaves plenty of headroom.
const maxBodyRead = 64 * 1024

// SetAPIURLForTest overrides the usage endpoint URL and returns a restore
// function for the previous value. Intended for test packages outside
// pkg/anthro that need to redirect Fetch at an httptest.Server. Calling
// the returned function in t.Cleanup is the expected pattern.
func SetAPIURLForTest(url string) (restore func()) {
	prev := apiURL
	apiURL = url
	return func() { apiURL = prev }
}

// StatusError is a non-2xx response from the usage endpoint. RetryAfter
// carries the parsed Retry-After header when the server sent one; zero
// when the header is absent or unparseable. The error string is kept
// byte-identical to the pre-#447 untyped error ("api status %d").
type StatusError struct {
	Code       int
	RetryAfter time.Duration
}

func (e *StatusError) Error() string { return fmt.Sprintf("api status %d", e.Code) }

// FetchResult is what Fetch returns to the caller.
type FetchResult struct {
	Usage     Usage
	Source    string    // "api" | "cache_fresh" | "cache_stale"
	UpdatedAt time.Time // when the data was actually pulled from Anthropic
	// APIStatus carries the typed non-2xx error behind a cache_stale
	// fallback so callers can branch on rate limiting (#447). nil for
	// every other source and for non-status failures (transport, decode).
	APIStatus *StatusError
	// RetryAt is the deadline before which the caller must not call Fetch
	// again, zero when nothing is backing off. It is the persisted window
	// (#529), so it holds across processes: the TUI poller and every
	// short-lived `ccpulse status` observe the same one. Consecutive429 is
	// the escalation count behind it, carried for logging only.
	//
	// Source stays "cache_stale" while a window is open — a suppressed
	// attempt serves exactly the data an attempted-and-failed one would,
	// and a non-zero RetryAt already says which of the two happened.
	RetryAt        time.Time
	Consecutive429 int
}

// freshFromCache returns a cache_fresh result when the cached entry is valid and
// younger than ttl. ok is false when there is no usable fresh entry, telling
// the caller to fall through to the API path.
//
// A cache entry stamped in the future is treated as stale rather than
// clamped: UpdatedAt is an untrusted timestamp read off disk (clock stepped
// back after a fetch, a restored cache dir, a hand-edited file), and a
// negative age is always < ttl — without this check a future stamp
// would be served as fresh indefinitely, until the wall clock caught up.
func freshFromCache(cached cachedUsage, cacheErr error, now time.Time, ttl time.Duration) (FetchResult, bool) {
	age := now.Sub(cached.UpdatedAt)
	if cacheErr == nil && age >= 0 && age < ttl {
		return FetchResult{Usage: cached.Usage, Source: "cache_fresh", UpdatedAt: cached.UpdatedAt}, true
	}
	return FetchResult{}, false
}

// Fetch resolves the usage data per the spec's resolution tree:
//  1. cache exists & fresh           → cache_fresh
//  2. cache exists & stale + API ok  → api (cache rewritten)
//  3. cache exists & stale + API fail → cache_stale
//  4. no cache + API ok              → api (cache written)
//  5. no cache + API fail            → error
//
// On error, callers should fall back to the JSONL heuristic.
//
// Concurrent callers that observe a stale cache serialize behind an advisory
// flock on a sibling lock file: the first caller refreshes the cache, the
// rest re-read under the lock and find a fresh entry — eliminating the
// duplicate-API-hit race that survived the atomic-write fix in #75.
//
// A failed API call additionally records a retry deadline in a sibling state
// file, and a stale-cache attempt made before that deadline is suppressed
// rather than sent (#529). The flock already serialises the state file's
// readers and writers. This is what stops the 5-second statusline loop from
// hammering a rate-limited endpoint 2,600 times an hour: every one of those
// invocations is a fresh process, so an in-memory backoff — which the TUI
// poller used to keep — is invisible to all of them.
//
// The cache TTL is dynamic (#568): slowCacheTTL (30 min) while the
// statusline overlay is fresh, cacheTTL (3 min) otherwise. It lives here, not
// in the callers, so every reader — statusline-driven `status`, the Stop
// hook, the TUI poller — obeys the same cadence.
func Fetch(ctx context.Context, cred Credential, cacheDir string) (res FetchResult, err error) {
	if cred.AccessToken == "" {
		return FetchResult{}, errors.New("anthro: empty access token")
	}
	cachePath := filepath.Join(cacheDir, "usage.json")
	now := timeNow()
	ttl := apiCacheTTL(ReadOverlay(cacheDir, now), now)
	var lockAcquired bool

	cached, cacheErr := readCache(cachePath)
	defer func() {
		src := res.Source
		if src == "" && err != nil {
			src = "error"
		}
		attrs := []any{"source", src}
		if cacheErr == nil {
			attrs = append(attrs, "cache_age_s", int(now.Sub(cached.UpdatedAt).Seconds()))
		}
		attrs = append(attrs, "lock_acquired", lockAcquired, "cache_ttl_s", int(ttl/time.Second))
		if err != nil {
			attrs = append(attrs, "err", err)
		}
		slog.Debug("anthro.Fetch", attrs...)
	}()

	if res, ok := freshFromCache(cached, cacheErr, now, ttl); ok {
		return res, nil
	}

	if release, lockErr := acquireFetchLock(cacheDir); lockErr == nil {
		lockAcquired = true
		defer release()
		now = timeNow()
		cached, cacheErr = readCache(cachePath)
		if res, ok := freshFromCache(cached, cacheErr, now, ttl); ok {
			return res, nil
		}
	}

	bo := loadBackoff(cacheDir, now)
	if bo.Active(now) {
		return staleOrRetry(cached, cacheErr, bo, nil)
	}

	u, apiErr := fetchAPI(ctx, cred.AccessToken)
	if apiErr != nil {
		// A caller that walked away says nothing about the endpoint's
		// health. runTUI cancels the poller's context on quit and the
		// poller fires immediately on launch, so recording a window here
		// would gate the next launch — and reset a real 429 escalation to
		// zero on the way out. Deliberately Canceled only, and matched on
		// apiErr rather than ctx.Err(): `status` wraps Fetch in a 5 s
		// timeout equal to httpTimeout, so an offline or hung endpoint
		// surfaces as the parent's DeadlineExceeded, and that is exactly
		// the case the window exists for.
		if errors.Is(apiErr, context.Canceled) {
			return staleOrRetry(cached, cacheErr, BackoffState{}, apiErr)
		}
		return staleOrRetry(cached, cacheErr, recordBackoff(cacheDir, bo, apiErr, timeNow()), apiErr)
	}
	clearBackoff(cacheDir)
	if werr := writeCache(cachePath, u, now); werr != nil {
		slog.Warn("anthro.writeCache",
			"path", cachePath,
			"err", werr)
	}
	return FetchResult{Usage: u, Source: "api", UpdatedAt: now.UTC()}, nil
}

// loadBackoff reads the persisted window, failing open on anything it cannot
// use. The DEBUG line is the only trace a discarded state file leaves: it is
// rare, it repeats on every call while the bad file sits there, and the
// actionable report belongs in `ccpulse doctor`, which reads the same state.
func loadBackoff(cacheDir string, now time.Time) BackoffState {
	st, err := readBackoffState(backoffPath(cacheDir), now)
	if err != nil {
		slog.Debug("anthro.backoffState ignored", "err", err)
	}
	return st
}

// recordBackoff computes the window that follows an API failure and persists
// it so sibling processes see it too.
//
// A write failure is not fatal, but it is not harmless either: the returned
// window still throttles THIS process, and nothing else. Every ccpulse that
// matters here is short-lived, so a persistent write failure — ENOSPC, a
// directory squatting on the path — restores the pre-#529 behaviour in full
// for as long as it lasts, one WARN line per attempt included. Failing open
// is still the right call (a cache that cannot be written must not be able
// to stop quota data from loading), but the WARN is the only signal.
func recordBackoff(cacheDir string, prev BackoffState, apiErr error, now time.Time) BackoffState {
	var se *StatusError
	errors.As(apiErr, &se) // stays nil for transport/decode failures
	n, delay := nextBackoff(prev.Consecutive429, se)
	next := BackoffState{RetryAt: now.Add(delay), Consecutive429: n}
	if err := writeBackoffState(backoffPath(cacheDir), next); err != nil {
		slog.Warn("anthro.writeBackoffState",
			"path", backoffPath(cacheDir),
			"err", err)
	}
	return next
}

// clearBackoff drops the state file after a successful fetch — the reset is
// a deletion, so there is no "healthy" shape of this file to get wrong. A
// failed removal is benign (the deadline it holds is already in the past;
// only the escalation count survives, and that saturates), hence DEBUG.
func clearBackoff(cacheDir string) {
	if err := os.Remove(backoffPath(cacheDir)); err != nil && !errors.Is(err, os.ErrNotExist) {
		slog.Debug("anthro.clearBackoffState", "err", err)
	}
}

// staleOrRetry renders an attempt that produced no new data — either
// suppressed by an open window (cause nil) or failed outright (cause is the
// API error). The stale cache is served when there is one; otherwise the
// caller gets a *RetryError rather than a zero-value Usage, which would
// render as a perfectly plausible 0% utilisation.
func staleOrRetry(cached cachedUsage, cacheErr error, bo BackoffState, cause error) (FetchResult, error) {
	var se *StatusError
	if cause != nil {
		errors.As(cause, &se) // stays nil for transport/decode failures
	}
	if cacheErr == nil {
		return FetchResult{
			Usage:          cached.Usage,
			Source:         "cache_stale",
			UpdatedAt:      cached.UpdatedAt,
			APIStatus:      se,
			RetryAt:        bo.RetryAt,
			Consecutive429: bo.Consecutive429,
		}, nil
	}
	if cause == nil {
		cause = ErrBackoff
	}
	return FetchResult{}, &RetryError{
		RetryAt:        bo.RetryAt,
		Consecutive429: bo.Consecutive429,
		Err:            cause,
	}
}

// acquireFetchLock takes an exclusive advisory lock on cacheDir/usage.json.lock
// via flock(2). The returned closure releases the lock and closes the file;
// callers must invoke it (typically via defer). The lockfile is a sibling of
// usage.json so atomic-rename writes to the cache don't disturb the lock fd.
//
// On a system where flock fails (e.g. ENOLCK on a quirky filesystem), Fetch
// degrades to its pre-#76 behaviour rather than refusing to fetch.
func acquireFetchLock(cacheDir string) (release func(), err error) {
	return acquireFileLock(cacheDir, "usage.json.lock")
}

// acquireFileLock takes an exclusive advisory flock(2) on cacheDir/name,
// creating the directory (0700) and lock file (0600) as needed. The returned
// closure releases the lock and closes the file.
func acquireFileLock(cacheDir, name string) (release func(), err error) {
	if err := secfile.MkdirAll(cacheDir); err != nil {
		return nil, err
	}
	f, err := secfile.OpenFile(filepath.Join(cacheDir, name), os.O_RDWR|os.O_CREATE)
	if err != nil {
		return nil, err
	}
	//nolint:gosec // G115: f.Fd() returns uintptr; OS fds are small ints, no overflow
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX); err != nil {
		f.Close()
		return nil, err
	}
	return func() {
		//nolint:gosec // G115: f.Fd() returns uintptr; OS fds are small ints, no overflow
		_ = syscall.Flock(int(f.Fd()), syscall.LOCK_UN)
		_ = f.Close()
	}, nil
}

// ErrOverlayLockBusy reports that the statusline overlay lock stayed held by
// another process for longer than overlayLockWait. The caller skips the
// operation; the next statusline render re-sends the reading.
var ErrOverlayLockBusy = errors.New("statusline overlay lock busy")

// overlayLockWait bounds how long overlay writers wait for the overlay lock.
// ccstatusline kills custom commands at 1000 ms by default, while normal
// holds last milliseconds, so a longer wait only turns a stalled holder into
// a blank statusline. A var so tests can shorten it.
var overlayLockWait = 150 * time.Millisecond

// acquireFileLockWithin is acquireFileLock with a deadline: it polls a
// non-blocking flock(2) until it succeeds or wait elapses. A lock still held
// by someone else at the deadline yields ErrOverlayLockBusy; any other
// open/flock error is returned as-is.
func acquireFileLockWithin(cacheDir, name string, wait time.Duration) (release func(), err error) {
	if err := secfile.MkdirAll(cacheDir); err != nil {
		return nil, err
	}
	f, err := secfile.OpenFile(filepath.Join(cacheDir, name), os.O_RDWR|os.O_CREATE)
	if err != nil {
		return nil, err
	}
	deadline := time.Now().Add(wait)
	for {
		//nolint:gosec // G115: f.Fd() returns uintptr; OS fds are small ints, no overflow
		err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB)
		if err == nil {
			break
		}
		if !errors.Is(err, syscall.EWOULDBLOCK) && !errors.Is(err, syscall.EAGAIN) {
			_ = f.Close()
			return nil, err
		}
		if !time.Now().Before(deadline) {
			_ = f.Close()
			return nil, ErrOverlayLockBusy
		}
		time.Sleep(5 * time.Millisecond)
	}
	return func() {
		//nolint:gosec // G115: f.Fd() returns uintptr; OS fds are small ints, no overflow
		_ = syscall.Flock(int(f.Fd()), syscall.LOCK_UN)
		_ = f.Close()
	}, nil
}

// parseRetryAfter interprets an RFC 7231 Retry-After header value: either
// delta-seconds ("120") or an HTTP-date, evaluated against now. Returns 0
// for an absent, garbage, negative, overflowing, or already-past value.
func parseRetryAfter(header string, now time.Time) time.Duration {
	if header == "" {
		return 0
	}
	if secs, err := strconv.Atoi(header); err == nil {
		if secs <= 0 || secs > int(math.MaxInt64/int64(time.Second)) {
			return 0
		}
		return time.Duration(secs) * time.Second
	}
	if t, err := http.ParseTime(header); err == nil {
		if d := t.Sub(now); d > 0 {
			return d
		}
	}
	return 0
}

// fetchAPI emits exactly one slog record per call. The four message keys
// (anthro.fetchAPI, anthro.fetchAPI non-2xx, anthro.fetchAPI transport error,
// anthro.fetchAPI decode) are distinct because each variant carries a
// different attribute shape (status+body_snippet vs err vs status+body+err).
// Compare with runQuotaPoller in cmd/ccpulse/quotapoller.go, which uses one
// message ("ccpulse.quotaPoller") plus an "outcome" attribute because its
// branches share the same attribute shape. Rule of thumb: one msg per
// distinct attribute shape; vary outcome by attribute value when shapes match.
func fetchAPI(ctx context.Context, token string) (Usage, error) {
	ctx, cancel := context.WithTimeout(ctx, httpTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, apiURL, nil)
	if err != nil {
		return Usage{}, err
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("anthropic-beta", "oauth-2025-04-20")

	start := time.Now()
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		slog.Warn("anthro.fetchAPI transport error",
			"dur_ms", time.Since(start).Milliseconds(),
			"err", err)
		return Usage{}, err
	}
	defer resp.Body.Close()

	body, _ := io.ReadAll(io.LimitReader(resp.Body, maxBodyRead))
	snippet := body
	if len(snippet) > maxBodySnippet {
		snippet = snippet[:maxBodySnippet]
	}
	durMS := time.Since(start).Milliseconds()

	if resp.StatusCode != http.StatusOK {
		// fetchAPI is the only layer with HTTP detail; log here AND return
		// a typed error for caller branching. Not a duplicate-handling
		// violation — upstream layers log different content at different
		// severity.
		// strconv.Quote escapes ANSI/CR/control bytes in body_snippet so a
		// malicious or MitM'd response can't inject terminal-escape
		// sequences into the log file (which is plain bytes; `tail`/`cat`
		// would interpret). The "err" attribute is intentionally not
		// Quote'd: error strings here surface only Go-internal text
		// (status code, decode-offset, url.Error with host but no body
		// bytes), not attacker-controlled response payload.
		//
		// 429 is the exception: the status code is the whole message and
		// the body is a fixed rate_limit_error string, so the snippet only
		// adds bytes to a line that already repeats once per backoff
		// window (#529). It carries retry_after_s instead (#568): the
		// parsed Retry-After in whole seconds, 0 when absent or unparseable.
		retryAfter := parseRetryAfter(resp.Header.Get("Retry-After"), timeNow())
		attrs := []any{"status", resp.StatusCode, "dur_ms", durMS}
		if resp.StatusCode == http.StatusTooManyRequests {
			attrs = append(attrs, "retry_after_s", int(retryAfter/time.Second))
		} else {
			attrs = append(attrs, "body_snippet", strconv.Quote(string(snippet)))
		}
		slog.Warn("anthro.fetchAPI non-2xx", attrs...)
		return Usage{}, &StatusError{Code: resp.StatusCode, RetryAfter: retryAfter}
	}

	var u Usage
	if err := json.Unmarshal(body, &u); err != nil {
		slog.Warn("anthro.fetchAPI decode",
			"status", resp.StatusCode,
			"dur_ms", durMS,
			"body_snippet", strconv.Quote(string(snippet)),
			"err", err)
		return Usage{}, fmt.Errorf("decode response: %w", err)
	}
	slog.Debug("anthro.fetchAPI",
		"status", resp.StatusCode,
		"dur_ms", durMS)
	return u, nil
}
