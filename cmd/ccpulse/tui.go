package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"os"
	"strings"
	"sync"
	"time"

	tea "github.com/charmbracelet/bubbletea"
	"github.com/muesli/termenv"

	"github.com/martinciu/ccpulse/pkg/anthro"
	"github.com/martinciu/ccpulse/pkg/cache"
	"github.com/martinciu/ccpulse/pkg/channel"
	"github.com/martinciu/ccpulse/pkg/ingest"
	"github.com/martinciu/ccpulse/pkg/pricing"
	"github.com/martinciu/ccpulse/pkg/tui"
	"github.com/martinciu/ccpulse/pkg/uistate"
	"github.com/martinciu/ccpulse/pkg/watcher"
)

// newTeaProgram is the constructor for the TUI program. Tests
// override this to inject WithoutRenderer / WithInput / WithOutput
// options and exercise the full runTUI lifecycle without a real TTY.
var newTeaProgram = func(m tea.Model) *tea.Program {
	return tea.NewProgram(m, tea.WithAltScreen())
}

// watcherStartupError translates a watcher.New failure into a user-facing
// message at the CLI boundary. A missing projects root (fs.ErrNotExist) gets
// an actionable hint; every other error passes through unchanged — it has
// already been wrapped with the path by watcher.New.
func watcherStartupError(projectsRoot string, err error) error {
	if errors.Is(err, fs.ErrNotExist) {
		return fmt.Errorf("ccpulse: %s: no such file or directory — run Claude Code at least once, or set CCPULSE_PROJECTS_ROOT", projectsRoot)
	}
	return err
}

// backgroundQueryable reports whether the terminal can be reliably queried for
// its background color via an OSC escape. termenv's BackgroundColor falls back
// to ANSI black on any failure, so querying an unreliable context would
// reintroduce the fade-to-black smudge instead of leaving labelFadeStyle's
// muted-grey fallback in place. Reliable means a real character-device TTY that
// is not a multiplexer (tmux/screen can be attached to several terminals and
// can't be queried reliably) or a dumb terminal (no OSC support).
func backgroundQueryable(charDevice bool, term string) bool {
	if !charDevice {
		return false // piped, redirected, or a test harness
	}
	return term != "dumb" &&
		!strings.HasPrefix(term, "tmux") &&
		!strings.HasPrefix(term, "screen")
}

// detectTerminalBackground returns the terminal's background color as a
// "#rrggbb" hex string, or "" when it can't be queried reliably (see
// backgroundQueryable) — the empty string leaves labelFadeStyle's muted-grey
// fallback in place.
func detectTerminalBackground() string {
	fi, err := os.Stdout.Stat()
	charDevice := err == nil && fi.Mode()&os.ModeCharDevice != 0
	if !backgroundQueryable(charDevice, os.Getenv("TERM")) {
		return ""
	}
	return termenv.ConvertToRGB(termenv.NewOutput(os.Stdout).BackgroundColor()).Hex()
}

// runTUI launches the Bubble Tea program with the TUI model. The
// passed ctx is the signal-aware root context — used as the parent
// for the quota poller's context and for the startup backfill, so
// SIGINT/SIGTERM cancels in-flight work even before the user quits
// the TUI itself.
func runTUI(ctx context.Context, errOut io.Writer) error {
	env, logCloser, err := bootstrap(errOut)
	if err != nil {
		return err
	}
	if logCloser != nil {
		defer logCloser.Close()
	}
	c, err := openCacheWithRebuild(ctx, env.dbPath, errOut)
	if err != nil {
		return err
	}
	defer c.Close()

	hist, err := pricing.Load()
	if err != nil {
		return err
	}
	c.AutoRecost(ctx, hist)

	ing := newIngester(c, hist, env)

	w, err := watcher.New(env.projectsRoot)
	if err != nil {
		return watcherStartupError(env.projectsRoot, err)
	}

	qs := resolveQuotaStartup(errOut, time.Now())

	// Detect the terminal background once, before Bubble Tea owns the tty, so
	// the animation label fade can dissolve into the real background instead of
	// a fixed near-black. Unreliable contexts (non-TTY, tmux/screen) leave the
	// muted-grey fallback in place rather than the OSC query's default-black.
	if bg := detectTerminalBackground(); bg != "" {
		tui.SetLabelFadeBackground(bg)
		slog.Debug("tui.labelFadeBackground", "detected", bg)
	}

	m := tui.New(tui.Deps{
		Ctx:          ctx,
		Cache:        c,
		ProjectsRoot: env.projectsRoot,
		Credential:   qs.cred,
		HasOAuth:     qs.hasOAuth,
		CacheDir:     env.cacheDir,
		IsDev:        channel.IsDev(),
		ReduceMotion: env.cfg.UI.ReduceMotion,
		UIState:      uistate.Load(env.cacheDir),
	})
	p := newTeaProgram(m)

	// Shutdown discipline: every long-running background goroutine
	// spawned below joins this WaitGroup. Defers below are ordered
	// (registration is reverse of execution) so that on return:
	//
	//   1. bfCancel signals the backfill ctx.
	//   2. bfDone.Wait blocks until the backfill goroutine returns.
	//   3. cancel signals the poller ctx (in-flight HTTP aborts).
	//   4. w.Close closes fsnotify, signalling the watcher goroutine.
	//   5. bg.Wait blocks until the watcher, quota poller (API attempts +
	//      the 30 s statusline-overlay re-read, one goroutine — see
	//      runQuotaPoller), and initial-refresh goroutines all return —
	//      including any in-flight db.Exec from the poller's recordAPI.
	//   6. c.Close closes the cache (registered earlier; runs last among
	//      the cache-touching defers).
	//
	// The backfill keeps a separate WaitGroup (bfDone) because it has
	// a distinct lifecycle (one-shot). Both bfCtx and the poller ctx
	// derive from the signal-aware root, so SIGINT/SIGTERM cancels
	// in-flight work immediately, not only after p.Run returns.
	var bg sync.WaitGroup

	pollerCtx, cancel := context.WithCancel(ctx)

	switch {
	case qs.fakeQuota:
		// Push the synthetic quota once; no poller, no network, no
		// usage.json / usage_samples writes.
		bg.Go(func() {
			p.Send(tui.QuotaMsg{
				Usage:     qs.fakeUsage,
				Source:    "cache_fresh",
				UpdatedAt: time.Now().UTC(),
			})
		})
	default:
		// Always poll: without OAuth the poller still re-reads the
		// statusline overlay (#568), it just never calls the API.
		retention := time.Duration(env.cfg.History.RetentionDays) * 24 * time.Hour
		d := quotaPollerDeps{
			cacheDir: env.cacheDir,
			send:     func(m tui.QuotaMsg) { p.Send(m) },
			recordAPI: func(ctx context.Context, res anthro.FetchResult) {
				if err := c.RecordUsageSample(ctx, res.Usage, res.UpdatedAt); err != nil {
					slog.Warn("usage.recordFailed", "err", err)
				}
				if retention > 0 {
					if _, err := c.PruneUsageSamples(ctx, time.Now().Add(-retention)); err != nil {
						slog.Warn("usage.pruneFailed", "err", err)
					}
				}
			},
		}
		if qs.hasOAuth {
			d.cred = &qs.cred
		}
		bg.Go(func() { runQuotaPoller(pollerCtx, d) })
	}

	bg.Go(func() {
		w.Run(func(path string) {
			_, _ = ing.ProcessFile(ctx, path)
			p.Send(tui.RefreshMsg{})
		})
	})

	bfCancel, bfDone := startBackfill(ctx, p, ing)

	// Kick off an initial refresh so the TUI shows current data on launch.
	bg.Go(func() {
		p.Send(tui.RefreshMsg{})
	})

	// Defer registration order matters — see the block comment above.
	// Registered LAST → runs FIRST; registered FIRST (further up) → runs LAST.
	defer bg.Wait()
	defer w.Close()
	defer cancel()
	defer bfDone.Wait()
	defer bfCancel()

	_, err = p.Run()
	return err
}

// openCacheWithRebuild opens the cache at dbPath, rebuilding from JSONL if the
// integrity check fails. ErrLockHeld on either path prints an actionable hint to
// errOut. The caller owns the returned cache (defer Close). Ctx cancellation
// during the integrity check is bubbled up so a Ctrl-C between Open and tea.Run
// doesn't trigger a doomed LockedRebuild.
func openCacheWithRebuild(ctx context.Context, dbPath string, errOut io.Writer) (*cache.Cache, error) {
	c, err := openCacheOrHint(ctx, dbPath, errOut)
	if err != nil {
		return nil, err
	}
	// Integrity check; if the cache is corrupt, rebuild from scratch. JSONL is
	// the source of truth; SQLite is derived.
	ok, integrityErr := c.IntegrityOK(ctx)
	if integrityErr != nil {
		if errors.Is(integrityErr, context.Canceled) || errors.Is(integrityErr, context.DeadlineExceeded) {
			c.Close()
			return nil, integrityErr
		}
		// Any other error: treat as corrupt and fall through to rebuild.
	}
	if ok {
		return c, nil
	}
	c.Close()
	return lockedRebuildOrHint(ctx, dbPath, errOut)
}

// quotaStartup is the resolved credential + demo-seam state used to wire the
// quota source.
type quotaStartup struct {
	cred      anthro.Credential
	hasOAuth  bool
	fakeUsage *anthro.Usage
	fakeQuota bool
}

// resolveQuotaStartup loads the OAuth credential (best-effort) and applies the
// CCPULSE_FAKE_QUOTA demo seam (#265). Credential errors other than
// ErrNoCredential are surfaced to errOut.
func resolveQuotaStartup(errOut io.Writer, now time.Time) quotaStartup {
	cred, credErr := anthro.LoadCredential()
	if credErr != nil && !errors.Is(credErr, anthro.ErrNoCredential) {
		fmt.Fprintf(errOut, "ccpulse: %v\n", credErr)
	}
	s := quotaStartup{cred: cred, hasOAuth: credErr == nil}

	fakeUsage, fakeTier, fakeQuota := parseFakeQuota(
		os.Getenv("CCPULSE_FAKE_QUOTA"), os.Getenv("CCPULSE_FAKE_TIER"), now)
	if fakeQuota {
		s.cred = anthro.Credential{RateLimitTier: fakeTier}
		s.hasOAuth = true
		s.fakeUsage = fakeUsage
		s.fakeQuota = true
	}
	return s
}

// startBackfill launches the one-shot cold-walk backfill on its own context and
// WaitGroup. The returned cancel + wg MUST be wired into runTUI's deferred
// shutdown (cancel before wg.Wait) — see the defer-ordering block in runTUI.
func startBackfill(ctx context.Context, p *tea.Program, ing *ingest.Ingester) (context.CancelFunc, *sync.WaitGroup) {
	bfCtx, bfCancel := context.WithCancel(ctx)
	var bfDone sync.WaitGroup
	bfDone.Add(1)
	bf := &ingest.Backfill{Ingester: ing}
	go func() {
		defer bfDone.Done()
		_ = bf.Run(bfCtx, func(pr ingest.Progress) {
			p.Send(tui.IndexProgressMsg{Done: pr.Done, Total: pr.Total, Active: pr.Active})
			if !pr.Active {
				// Coalesce backfill-driven repaints into a single RefreshMsg at
				// completion. Watcher writes during backfill still drive their
				// own refreshes. See issue #94.
				p.Send(tui.RefreshMsg{})
			}
		})
	}()
	return bfCancel, &bfDone
}
