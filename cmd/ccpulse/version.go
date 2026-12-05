package main

import (
	"fmt"

	"github.com/spf13/cobra"

	"github.com/martinciu/ccpulse/pkg/channel"
)

func versionString() string {
	if commit == "none" && date == "unknown" {
		return fmt.Sprintf("ccpulse %s (channel %s)", version, channel.Channel())
	}
	return fmt.Sprintf("ccpulse %s (commit %s, built %s, channel %s)",
		version, commit, date, channel.Channel())
}

func newVersionCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "version",
		Short: "Print version",
		Args:  cobra.NoArgs,
		Run: func(cmd *cobra.Command, args []string) {
			fmt.Fprintln(cmd.OutOrStdout(), versionString())
		},
	}
}
