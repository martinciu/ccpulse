package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/signal"
	"syscall"

	"github.com/spf13/cobra"

	"github.com/martinciu/ccpulse/pkg/cache"
	"github.com/martinciu/ccpulse/pkg/channel"
	"github.com/martinciu/ccpulse/pkg/devlog"
)

var (
	version      = "dev"
	commit       = "none"
	date         = "unknown"
	buildChannel = "dev"
)

// logLevelFlag is the raw value of --log-level after cobra parses.
// resolvedLogLevel is the slog.Level it parsed to; written by
// PersistentPreRunE on the root cmd, read by runTUI and doctor.
//
// Initialized to devlog.LevelOff so that if anything ever bypasses
// PersistentPreRunE (a direct runTUI call from a test, a future
// subcommand that replaces the root's PersistentPreRunE), the failure
// mode is "silent log handler, no file opened" rather than "wrong
// level + a file gets opened against the user's intent".
var (
	logLevelFlag     string
	resolvedLogLevel = devlog.LevelOff
)

// defaultLogLevelFlag returns the channel-aware default for --log-level.
// Read at flag-registration time; channel.Set(buildChannel) must have run
// before newRootCmd() is called (main() guarantees this).
func defaultLogLevelFlag() string {
	if channel.IsDev() {
		return "debug"
	}
	return "info"
}

func newRootCmd() *cobra.Command {
	root := &cobra.Command{
		Use:           "ccpulse",
		Short:         "Claude Code usage TUI dashboard",
		Args:          cobra.NoArgs,
		SilenceUsage:  true,
		SilenceErrors: true,
		PersistentPreRunE: func(cmd *cobra.Command, args []string) error {
			lvl, err := devlog.ParseLevel(logLevelFlag)
			if err != nil {
				return fmt.Errorf("--log-level: %w", err)
			}
			resolvedLogLevel = lvl
			return nil
		},
		RunE: func(cmd *cobra.Command, args []string) error {
			return runTUI(cmd.Context(), cmd.ErrOrStderr())
		},
	}
	root.PersistentFlags().StringVar(
		&logLevelFlag,
		"log-level",
		defaultLogLevelFlag(),
		"logging verbosity: off | error | warn | info | debug",
	)
	root.AddCommand(newStatusCmd())
	root.AddCommand(newIndexCmd())
	root.AddCommand(newConfigCmd())
	root.AddCommand(newDoctorCmd())
	root.AddCommand(newRecostCmd())
	root.AddCommand(newVersionCmd())
	return root
}

// exitCodeFor maps a top-level error to a Unix exit code. Defaults
// to 1 (general error); ErrLockHeld maps to 75 (BSD sysexits
// EX_TEMPFAIL — "temporary failure, retry possible").
func exitCodeFor(err error) int {
	if errors.Is(err, cache.ErrLockHeld) {
		return 75
	}
	return 1
}

func main() {
	channel.Set(buildChannel)
	ctx, stop := signal.NotifyContext(context.Background(),
		os.Interrupt, syscall.SIGTERM)
	// stop() unconditionally, not via defer: the error path calls os.Exit,
	// which would skip a deferred stop() (gocritic exitAfterDefer).
	err := newRootCmd().ExecuteContext(ctx)
	stop()
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(exitCodeFor(err))
	}
}
