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
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"
)

const initializePayload = `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-03-26","capabilities":{},"clientInfo":{"name":"zero-downtime-e2e","version":"1.0.0"}}}`

type supervisorProcess struct {
	t        *testing.T
	cmd      *exec.Cmd
	lines    chan string
	scanDone chan struct{}
	scanStop chan struct{}
	waitCh   chan error
	waited   bool
}

func startSupervisor(t *testing.T, binPath, cfgPath string) *supervisorProcess {
	t.Helper()
	cmd := exec.Command(binPath, "serve", "--config", cfgPath)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Stderr = os.Stderr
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
		select {
		case p.lines <- scanner.Text():
		case <-p.scanStop:
			return
		}
	}
}

func (p *supervisorProcess) waitForLine(want string, timeout time.Duration) {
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
				return
			}
		case <-timer.C:
			p.t.Fatalf("timed out after %s waiting for supervisor line %q", timeout, want)
		}
	}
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
		case <-ch:
		case <-timer.C:
		}
		timer.Stop()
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

func buildVeronicaBinary(t *testing.T) string {
	t.Helper()
	wd, err := os.Getwd()
	if err != nil {
		t.Fatalf("get working directory: %v", err)
	}
	binPath := filepath.Join(t.TempDir(), "veronica")
	cmd := exec.Command("go", "build", "-o", binPath, "../cmd/veronica")
	cmd.Dir = wd
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("failed to build veronica binary: %v, out: %s", err, out)
	}
	return binPath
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

func TestZeroDowntimeUpgradeE2E(t *testing.T) {
	// Build before isolating HOME so go build keeps the caller's module and build caches.
	binPath := buildVeronicaBinary(t)
	t.Setenv("HOME", t.TempDir())
	cfgPath, addr := writeSupervisorConfig(t, t.TempDir())
	pidPath := filepath.Join(filepath.Dir(cfgPath), "veronica.pid")

	proc := startSupervisor(t, binPath, cfgPath)
	proc.waitForLine("worker ready", 15*time.Second)
	if _, err := os.Stat(pidPath); err != nil {
		t.Fatalf("expected pidfile %s after worker ready: %v", pidPath, err)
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
	proc.waitForLine("upgrade complete", 30*time.Second)
	handoffDuration := time.Since(upgradeStart)
	hammer.stop()

	if err := hammer.err(); err != nil {
		t.Fatalf("request failed during upgrade handoff: %v", err)
	}
	n := hammer.count.Load()
	if n == 0 {
		t.Fatal("expected at least one successful request across the handoff")
	}
	t.Logf("handoff completed in %s with %d successful requests", handoffDuration.Round(time.Millisecond), n)

	if err := proc.cmd.Process.Signal(syscall.SIGTERM); err != nil {
		t.Fatalf("signal supervisor SIGTERM: %v", err)
	}
	if err := proc.waitExit(15 * time.Second); err != nil {
		t.Fatalf("supervisor exited with error: %v", err)
	}
	assertPidfileRemoved(t, pidPath)
}
