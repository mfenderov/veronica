package mcpapp

import (
	"fmt"
	"time"

	"github.com/mfenderov/veronica/internal/config"
	"github.com/mfenderov/veronica/internal/supervisor"
)

func runSupervisor(cfgPath string) error {
	if cfgPath == "" {
		cfgPath, _ = defaultPaths()
	}
	cfg, err := config.Load(cfgPath)
	if err != nil {
		return fmt.Errorf("failed to load config: %w", err)
	}
	pidPath, err := supervisor.PidFilePath(cfgPath, "veronica.pid")
	if err != nil {
		return err
	}
	execPath, err := supervisor.ResolveWorkerExecPath()
	if err != nil {
		return err
	}
	return supervisor.Run(supervisor.Config{
		ListenAddr:   cfg.Server.Addr,
		PidPath:      pidPath,
		ExecPath:     execPath,
		WorkerArgs:   []string{"serve", "--worker", "--config", cfgPath},
		ReadyTimeout: 60 * time.Second,
		DrainTimeout: 15 * time.Second,
		RestartDelay: time.Second,
	})
}
