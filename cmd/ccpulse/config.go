package main

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"

	"github.com/BurntSushi/toml"
	"github.com/spf13/cobra"

	"github.com/martinciu/ccpulse/pkg/config"
	"github.com/martinciu/ccpulse/pkg/secfile"
)

func newConfigCmd() *cobra.Command {
	c := &cobra.Command{Use: "config", Short: "Inspect / edit config"}
	c.AddCommand(&cobra.Command{
		Use:  "path",
		Args: cobra.NoArgs,
		Run: func(cmd *cobra.Command, args []string) {
			fmt.Fprintln(cmd.OutOrStdout(), config.DefaultPath())
		},
	})
	c.AddCommand(&cobra.Command{
		Use:  "show",
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			path := config.DefaultPath()
			if _, err := os.Stat(path); os.IsNotExist(err) {
				path = ""
			}
			cfg, err := config.Load(path)
			if err != nil {
				return err
			}
			enc := toml.NewEncoder(cmd.OutOrStdout())
			return enc.Encode(cfg)
		},
	})
	c.AddCommand(&cobra.Command{
		Use:  "edit",
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			path := config.DefaultPath()
			if err := ensureConfigFile(path); err != nil {
				return err
			}
			editor := os.Getenv("EDITOR")
			if editor == "" {
				editor = "vim"
			}
			//nolint:gosec // G702: editor from $EDITOR/"vim", path is config.DefaultPath() — both user-owned
			ed := exec.CommandContext(cmd.Context(), editor, path)
			ed.Stdin, ed.Stdout, ed.Stderr = os.Stdin, os.Stdout, os.Stderr
			return ed.Run()
		},
	})
	return c
}

// defaultTOMLBytes — first-run scaffold; users edit, never overwritten by upgrades.
// Delegates to pkg/config so the scaffold stays in lockstep with resolved
// defaults (single source of truth for both in-code defaults and the
// live-value config the user edits in place).
func defaultTOMLBytes() []byte {
	return config.Scaffold()
}

// ensureConfigFile creates path with the default scaffold if missing,
// at FileMode under a DirMode parent. If the file exists already, only
// its mode is tightened.
func ensureConfigFile(path string) error {
	if err := secfile.MkdirAll(filepath.Dir(path)); err != nil {
		return err
	}
	if _, err := os.Stat(path); err == nil {
		return os.Chmod(path, secfile.FileMode)
	} else if !os.IsNotExist(err) {
		return err
	}
	return secfile.WriteFile(path, defaultTOMLBytes())
}
