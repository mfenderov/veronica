package main

import (
	"fmt"
	"io"
	"os"
	"syscall"

	"github.com/spf13/cobra"
)

func newUpgradeCmd() *cobra.Command {
	var cfgPath string
	cmd := &cobra.Command{
		Use:   "upgrade",
		Short: "Hand off the running gateway to the current binary without downtime",
		RunE: func(cmd *cobra.Command, args []string) error {
			return runUpgrade(cfgPath, signalProcess, cmd.OutOrStdout())
		},
	}
	cmd.Flags().StringVarP(&cfgPath, "config", "c", "", "path to config file (default: ~/.config/veronica/config.yaml)")
	return cmd
}

func signalProcess(pid int, sig os.Signal) error {
	proc, err := os.FindProcess(pid)
	if err != nil {
		return err
	}
	return proc.Signal(sig)
}

func runUpgrade(cfgPath string, send func(pid int, sig os.Signal) error, out io.Writer) error {
	pidPath, err := pidFilePath(cfgPath)
	if err != nil {
		return err
	}
	pid, err := readPidFile(pidPath)
	if err != nil {
		return fmt.Errorf("no running supervisor found (%s): %w", pidPath, err)
	}
	if err := send(pid, syscall.SIGUSR2); err != nil {
		return fmt.Errorf("failed to signal supervisor pid %d: %w", pid, err)
	}
	fmt.Fprintf(out, "upgrade signal sent to supervisor pid %d\n", pid)
	return nil
}
