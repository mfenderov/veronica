package mcpapp

import (
	"fmt"
	"io"
	"os"
	"syscall"

	"github.com/mfenderov/veronica/internal/supervisor"
	"github.com/spf13/cobra"
)

const upgradeMigrationHint = "no running supervisor found; if you upgraded from an older single-process version, restart the service once to migrate"

// NewUpgradeCmd builds the "upgrade" command that signals a running supervisor.
func NewUpgradeCmd() *cobra.Command {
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
	pidPath, err := supervisor.PidFilePath(cfgPath, "veronica.pid")
	if err != nil {
		return err
	}
	held, err := supervisor.PidLockHeld(pidPath)
	if err != nil {
		return fmt.Errorf("%s (%s): %w", upgradeMigrationHint, pidPath, err)
	}
	if !held {
		return fmt.Errorf("%s (%s)", upgradeMigrationHint, pidPath)
	}
	pid, err := supervisor.ReadPID(pidPath)
	if err != nil {
		return fmt.Errorf("supervisor lock is held but pidfile %s is invalid: %w", pidPath, err)
	}
	if err := send(pid, syscall.SIGUSR2); err != nil {
		return fmt.Errorf("failed to signal supervisor pid %d: %w", pid, err)
	}
	fmt.Fprintf(out, "upgrade signal sent to supervisor pid %d\n", pid)
	return nil
}
