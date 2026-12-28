package mcpapp

import (
	"fmt"
	"time"

	"github.com/mfenderov/veronica/internal/config"
	"github.com/mfenderov/veronica/internal/supervisor"
)

const (
	supervisorReadyTimeout = 75 * time.Second
	// supervisorDrainTimeout must exceed the worker drain budget:
	// 30s LLM drain + 2s engine abort wait + 10s MCP drain + 2s checkpoint = 44s.
	supervisorDrainTimeout = 45 * time.Second
	supervisorRestartDelay = time.Second
)

func runSupervisor(cfgPath string) error {
	return runSupervisorWithHooks(cfgPath, LLMOptions{}, nil)
}

func runSupervisorWithHooks(cfgPath string, llmOpts LLMOptions, _ LLMHooks) error {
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
	return supervisor.Run(supervisorConfig(cfg, cfgPath, execPath, pidPath, llmOpts))
}

func supervisorConfig(cfg *config.Config, cfgPath, execPath, pidPath string, llmOpts LLMOptions) supervisor.Config {
	return supervisor.Config{
		ListenAddr:   cfg.Server.Addr,
		PidPath:      pidPath,
		ExecPath:     execPath,
		WorkerArgs:   buildWorkerArgs(cfgPath, llmOpts),
		ReadyTimeout: supervisorReadyTimeout,
		DrainTimeout: supervisorDrainTimeout,
		RestartDelay: supervisorRestartDelay,
	}
}

func buildWorkerArgs(cfgPath string, llmOpts LLMOptions) []string {
	args := []string{"serve", "--worker", "--config", cfgPath}
	if llmOpts.Keystore != "" {
		args = append(args, "--keystore", llmOpts.Keystore)
	}
	if llmOpts.KeyFile != "" {
		args = append(args, "--key-file", llmOpts.KeyFile)
	}
	return args
}
