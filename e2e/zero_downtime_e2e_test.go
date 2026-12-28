package e2e_test

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"
)

const initializePayload = `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-03-26","capabilities":{},"clientInfo":{"name":"zero-downtime-e2e","version":"1.0.0"}}}`

type supervisorProcess struct {
	t          *testing.T
	cmd        *exec.Cmd
	lines      chan string
	scanDone   chan struct{}
	scanStop   chan struct{}
	waitCh     chan error
	waited     bool
	mu         sync.Mutex
	workerPIDs []int
}

func startSupervisor(t *testing.T, binPath, cfgPath string) *supervisorProcess {
	t.Helper()
	return startSupervisorWithOptions(t, binPath, cfgPath, nil, nil, nil)
}

func startSupervisorWithOptions(t *testing.T, binPath, cfgPath string, extraArgs, extraEnv []string, stderr io.Writer) *supervisorProcess {
	t.Helper()
	args := append([]string{"serve", "--config", cfgPath}, extraArgs...)
	cmd := exec.Command(binPath, args...)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if stderr != nil {
		cmd.Stderr = stderr
	} else {
		cmd.Stderr = os.Stderr
	}
	cmd.Env = append(os.Environ(), extraEnv...)
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatalf("create supervisor stdout pipe: %v", err)
	}
	if err := cmd.Start(); err != nil {
		_ = stdout.Close()
		t.Fatalf("start supervisor: %v", err)
	}
	p := &supervisorProcess{
		t:        t,
		cmd:      cmd,
		lines:    make(chan string, 256),
		scanDone: make(chan struct{}),
		scanStop: make(chan struct{}),
	}
	go p.scan(stdout)
	t.Cleanup(p.cleanup)
	return p
}

func (p *supervisorProcess) scan(r io.Reader) {
	defer close(p.scanDone)
	defer close(p.lines)
	scanner := bufio.NewScanner(r)
	for scanner.Scan() {
		line := scanner.Text()
		if pid, ok := parsePidAfter(line, "worker ready (pid "); ok {
			p.mu.Lock()
			p.workerPIDs = append(p.workerPIDs, pid)
			p.mu.Unlock()
		}
		select {
		case p.lines <- line:
		case <-p.scanStop:
			return
		}
	}
}

func parsePidAfter(line, marker string) (int, bool) {
	i := strings.Index(line, marker)
	if i < 0 {
		return 0, false
	}
	rest := line[i+len(marker):]
	end := strings.IndexByte(rest, ')')
	if end < 0 {
		return 0, false
	}
	pid, err := strconv.Atoi(rest[:end])
	if err != nil || pid <= 0 {
		return 0, false
	}
	return pid, true
}

func (p *supervisorProcess) waitForLine(want string, timeout time.Duration) string {
	p.t.Helper()
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	for {
		select {
		case line, ok := <-p.lines:
			if !ok {
				p.t.Fatalf("supervisor output closed before %q", want)
			}
			if strings.Contains(line, want) {
				return line
			}
		case <-timer.C:
			p.t.Fatalf("timed out after %s waiting for supervisor line %q", timeout, want)
			return ""
		}
	}
}

func (p *supervisorProcess) workerReadyCount() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return len(p.workerPIDs)
}

func (p *supervisorProcess) waitExit(timeout time.Duration) error {
	p.t.Helper()
	ch := p.startWaiting()
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	select {
	case err := <-ch:
		p.waited = true
		return err
	case <-timer.C:
		p.t.Fatalf("timed out after %s waiting for supervisor exit", timeout)
		return nil
	}
}

func (p *supervisorProcess) startWaiting() <-chan error {
	if p.waitCh == nil {
		ch := make(chan error, 1)
		p.waitCh = ch
		go func() {
			ch <- p.cmd.Wait()
		}()
	}
	return p.waitCh
}

func (p *supervisorProcess) cleanup() {
	if !p.waited {
		_ = syscall.Kill(-p.cmd.Process.Pid, syscall.SIGKILL)
		_ = p.cmd.Process.Kill()
		ch := p.startWaiting()
		timer := time.NewTimer(5 * time.Second)
		select {
		case err := <-ch:
			if err == nil {
				p.t.Log("supervisor exited cleanly during cleanup")
			}
		case <-timer.C:
		}
		timer.Stop()
	}
	p.mu.Lock()
	workerPIDs := append([]int(nil), p.workerPIDs...)
	p.mu.Unlock()
	for _, pid := range workerPIDs {
		_ = syscall.Kill(-pid, syscall.SIGKILL)
		_ = syscall.Kill(pid, syscall.SIGKILL)
	}
	close(p.scanStop)
	timer := time.NewTimer(5 * time.Second)
	defer timer.Stop()
	select {
	case <-p.scanDone:
	case <-timer.C:
	}
}

type requestHammer struct {
	count  atomic.Int64
	errCh  chan error
	stopCh chan struct{}
	done   chan struct{}
	once   sync.Once
}

func startRequestHammer(ctx context.Context, client *http.Client, url string) *requestHammer {
	h := &requestHammer{
		errCh:  make(chan error, 1),
		stopCh: make(chan struct{}),
		done:   make(chan struct{}),
	}
	go h.run(ctx, client, url)
	return h
}

func (h *requestHammer) run(ctx context.Context, client *http.Client, url string) {
	defer close(h.done)
	for {
		if !h.running() {
			return
		}
		if err := postInitialize(ctx, client, url); err != nil {
			select {
			case h.errCh <- err:
			default:
			}
			return
		}
		h.count.Add(1)
	}
}

func (h *requestHammer) running() bool {
	select {
	case <-h.stopCh:
		return false
	default:
		return true
	}
}

func (h *requestHammer) stop() {
	h.once.Do(func() {
		close(h.stopCh)
		<-h.done
	})
}

func (h *requestHammer) err() error {
	select {
	case err := <-h.errCh:
		return err
	default:
		return nil
	}
}

func postInitialize(ctx context.Context, client *http.Client, url string) error {
	reqCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(reqCtx, http.MethodPost, url, strings.NewReader(initializePayload))
	if err != nil {
		return fmt.Errorf("build initialize request: %w", err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/event-stream")
	resp, err := client.Do(req)
	if err != nil {
		return fmt.Errorf("post initialize: %w", err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("post initialize: unexpected status %d", resp.StatusCode)
	}
	return nil
}

func buildVersionedBinary(t *testing.T, version, outPath string) {
	t.Helper()
	buildVersionedBinaryWithTags(t, version, outPath, "")
}

func buildVersionedBinaryWithTags(t *testing.T, version, outPath, tags string) {
	t.Helper()
	wd, err := os.Getwd()
	if err != nil {
		t.Fatalf("get working directory: %v", err)
	}
	args := []string{"build"}
	if tags != "" {
		args = append(args, "-tags", tags)
	}
	args = append(args, "-ldflags", "-X main.Version="+version, "-o", outPath, "../cmd/veronica")
	cmd := exec.Command("go", args...)
	cmd.Dir = wd
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("failed to build veronica %s binary: %v, out: %s", version, err, out)
	}
}

func freeLoopbackAddr(t *testing.T) string {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("reserve loopback port: %v", err)
	}
	addr := ln.Addr().String()
	if err := ln.Close(); err != nil {
		t.Fatalf("release loopback port: %v", err)
	}
	return addr
}

func writeSupervisorConfig(t *testing.T, dir string) (cfgPath, addr string) {
	t.Helper()
	addr = freeLoopbackAddr(t)
	callbackAddr := freeLoopbackAddr(t)
	cfgPath = filepath.Join(dir, "config.yaml")
	content := fmt.Sprintf("server:\n  addr: %s\n  oauth_callback_addr: %s\nmodules:\n  dummy:\n    name: dummy\n    transport: stdio\n    disabled: true\n", addr, callbackAddr)
	if err := os.WriteFile(cfgPath, []byte(content), 0o600); err != nil {
		t.Fatalf("write supervisor config: %v", err)
	}
	return cfgPath, addr
}

func runUpgradeCLI(t *testing.T, binPath, cfgPath string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	out, err := exec.CommandContext(ctx, binPath, "upgrade", "--config", cfgPath).CombinedOutput()
	if err != nil {
		t.Fatalf("veronica upgrade failed: %v, output: %s", err, out)
	}
	if !strings.Contains(string(out), "upgrade signal sent") {
		t.Fatalf("veronica upgrade output = %q, want confirmation containing %q", out, "upgrade signal sent")
	}
}

func assertPidfileRemoved(t *testing.T, pidPath string) {
	t.Helper()
	if _, err := os.Stat(pidPath); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("expected pidfile %s to be removed, stat err: %v", pidPath, err)
	}
}

func assertProcessGone(t *testing.T, pid int) {
	t.Helper()
	if err := syscall.Kill(pid, 0); !errors.Is(err, syscall.ESRCH) {
		t.Fatalf("expected process pid %d to be gone, kill(0) err: %v", pid, err)
	}
}

func TestZeroDowntimeUpgradeE2E(t *testing.T) {
	// Build before isolating HOME so go build keeps the caller's module and build caches.
	binDir := t.TempDir()
	binPath := filepath.Join(binDir, "veronica")
	buildVersionedBinary(t, "v1", binPath)
	v2Path := filepath.Join(binDir, "veronica.v2")
	buildVersionedBinary(t, "v2", v2Path)
	t.Setenv("HOME", t.TempDir())
	cfgPath, addr := writeSupervisorConfig(t, t.TempDir())
	pidPath := filepath.Join(filepath.Dir(cfgPath), "veronica.pid")

	proc := startSupervisor(t, binPath, cfgPath)
	proc.waitForLine("worker starting (version v1)", 15*time.Second)
	readyLine := proc.waitForLine("worker ready (pid ", 15*time.Second)
	oldWorkerPID, ok := parsePidAfter(readyLine, "worker ready (pid ")
	if !ok {
		t.Fatalf("could not parse initial worker pid from %q", readyLine)
	}
	if _, err := os.Stat(pidPath); err != nil {
		t.Fatalf("expected pidfile %s after worker ready: %v", pidPath, err)
	}

	// Install a new binary at the supervisor's invocation path.
	if err := os.Rename(v2Path, binPath); err != nil {
		t.Fatalf("install v2 binary at invocation path: %v", err)
	}

	client := &http.Client{
		Transport: &http.Transport{DisableKeepAlives: true},
		Timeout:   2 * time.Second,
	}
	t.Cleanup(client.CloseIdleConnections)

	hammer := startRequestHammer(t.Context(), client, "http://"+addr+"/mcp")
	t.Cleanup(hammer.stop)

	upgradeStart := time.Now()
	runUpgradeCLI(t, binPath, cfgPath)
	proc.waitForLine("worker starting (version v2)", 30*time.Second)
	completeLine := proc.waitForLine("upgrade complete (worker pid ", 30*time.Second)
	newWorkerPID, ok := parsePidAfter(completeLine, "upgrade complete (worker pid ")
	if !ok {
		t.Fatalf("could not parse new worker pid from %q", completeLine)
	}
	if newWorkerPID == oldWorkerPID {
		t.Fatalf("worker pid did not change across upgrade: %d", newWorkerPID)
	}
	assertProcessGone(t, oldWorkerPID)
	handoffDuration := time.Since(upgradeStart)
	hammer.stop()

	if err := hammer.err(); err != nil {
		t.Fatalf("request failed during upgrade handoff: %v", err)
	}
	n := hammer.count.Load()
	if n == 0 {
		t.Fatal("expected at least one successful request across the handoff")
	}
	t.Logf("handoff completed in %s with %d successful requests (worker pid %d -> %d, version v1 -> v2)",
		handoffDuration.Round(time.Millisecond), n, oldWorkerPID, newWorkerPID)

	if err := proc.cmd.Process.Signal(syscall.SIGTERM); err != nil {
		t.Fatalf("signal supervisor SIGTERM: %v", err)
	}
	if err := proc.waitExit(15 * time.Second); err != nil {
		t.Fatalf("supervisor exited with error: %v", err)
	}
	assertPidfileRemoved(t, pidPath)
	assertProcessGone(t, newWorkerPID)
	assertLLMStateAbsent(t, filepath.Dir(cfgPath))
}
