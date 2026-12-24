package supervisor

import (
	"net"
	"os"
	"strconv"
	"strings"
	"syscall"
	"testing"

	"github.com/mfenderov/veronica/internal/httpkit"
)

func TestMarkInheritedFDsCloseOnExecMarksReadyAndListenerFDs(t *testing.T) {
	readyR, readyW, err := os.Pipe()
	if err != nil {
		t.Fatalf("Pipe failed: %v", err)
	}
	defer func() { _ = readyR.Close() }()
	defer func() { _ = readyW.Close() }()
	listenerR, listenerW, err := os.Pipe()
	if err != nil {
		t.Fatalf("Pipe failed: %v", err)
	}
	defer func() { _ = listenerR.Close() }()
	defer func() { _ = listenerW.Close() }()
	readyFD := int(readyW.Fd())
	listenerFD := int(listenerW.Fd())
	t.Setenv(ReadyFDEnv, strconv.Itoa(readyFD))
	t.Setenv(ListenerFDEnv, strconv.Itoa(listenerFD))
	clearFDCloseOnExec(t, readyFD)
	clearFDCloseOnExec(t, listenerFD)

	MarkInheritedFDsCloseOnExec()

	if !hasFDCloseOnExec(t, readyFD) {
		t.Fatalf("ready fd %d does not have FD_CLOEXEC set", readyFD)
	}
	if !hasFDCloseOnExec(t, listenerFD) {
		t.Fatalf("listener fd %d does not have FD_CLOEXEC set", listenerFD)
	}
	if _, err := readyW.WriteString("ready\n"); err != nil {
		t.Fatalf("write ready after close-on-exec: %v", err)
	}
	if _, err := listenerW.WriteString("listener\n"); err != nil {
		t.Fatalf("write listener after close-on-exec: %v", err)
	}
	readyBuf := make([]byte, 16)
	n, err := readyR.Read(readyBuf)
	if err != nil {
		t.Fatalf("Read failed: %v", err)
	}
	if string(readyBuf[:n]) != "ready\n" {
		t.Fatalf("ready payload = %q, want %q", readyBuf[:n], "ready\n")
	}
	listenerBuf := make([]byte, 16)
	n, err = listenerR.Read(listenerBuf)
	if err != nil {
		t.Fatalf("Read listener marker failed: %v", err)
	}
	if string(listenerBuf[:n]) != "listener\n" {
		t.Fatalf("listener payload = %q, want %q", listenerBuf[:n], "listener\n")
	}
}

func TestMarkInheritedFDsCloseOnExecIgnoresInvalidEnv(t *testing.T) {
	for _, env := range []string{ReadyFDEnv, ListenerFDEnv} {
		for _, raw := range []string{"", "not-a-number", "2"} {
			t.Setenv(ReadyFDEnv, "")
			t.Setenv(ListenerFDEnv, "")
			t.Setenv(env, raw)
			MarkInheritedFDsCloseOnExec()
		}
	}
}

func TestWorkerListenerFallsBackToReusePort(t *testing.T) {
	t.Setenv(ListenerFDEnv, "")
	ln, err := WorkerListener("127.0.0.1:0")
	if err != nil {
		t.Fatalf("WorkerListener fallback failed: %v", err)
	}
	t.Cleanup(func() { _ = ln.Close() })
	if ln.Addr() == nil {
		t.Fatal("fallback listener has nil address")
	}
}

func TestWorkerListenerRejectsInvalidFDEnv(t *testing.T) {
	for _, raw := range []string{"not-a-number", "0", "2"} {
		t.Setenv(ListenerFDEnv, raw)
		_, err := WorkerListener("127.0.0.1:0")
		if err == nil || !strings.Contains(err.Error(), ListenerFDEnv) {
			t.Fatalf("WorkerListener with %s=%q error = %v, want error mentioning %s", ListenerFDEnv, raw, err, ListenerFDEnv)
		}
	}
}

func TestWorkerListenerUsesInheritedFD(t *testing.T) {
	original, err := httpkit.ListenReusePort("127.0.0.1:0")
	if err != nil {
		t.Fatalf("ListenReusePort failed: %v", err)
	}
	t.Cleanup(func() { _ = original.Close() })
	tcpLn, ok := original.(*net.TCPListener)
	if !ok {
		t.Fatalf("listener type = %T, want *net.TCPListener", original)
	}
	file, err := tcpLn.File()
	if err != nil {
		t.Fatalf("listener File failed: %v", err)
	}
	fd, err := syscall.Dup(int(file.Fd()))
	_ = file.Close()
	if err != nil {
		t.Fatalf("dup listener fd: %v", err)
	}
	t.Setenv(ListenerFDEnv, strconv.Itoa(fd))

	ln, err := WorkerListener("127.0.0.1:1")
	if err != nil {
		t.Fatalf("WorkerListener with inherited fd failed: %v", err)
	}
	t.Cleanup(func() { _ = ln.Close() })
	if ln.Addr().String() != original.Addr().String() {
		t.Fatalf("inherited listener addr = %s, want %s", ln.Addr(), original.Addr())
	}
}

func clearFDCloseOnExec(t *testing.T, fd int) {
	t.Helper()
	flags, _, errno := syscall.Syscall(syscall.SYS_FCNTL, uintptr(fd), syscall.F_GETFD, 0)
	if errno != 0 {
		t.Fatalf("fcntl F_GETFD fd %d: %v", fd, errno)
	}
	if _, _, errno := syscall.Syscall(syscall.SYS_FCNTL, uintptr(fd), syscall.F_SETFD, flags&^syscall.FD_CLOEXEC); errno != 0 {
		t.Fatalf("fcntl F_SETFD fd %d: %v", fd, errno)
	}
}

func hasFDCloseOnExec(t *testing.T, fd int) bool {
	t.Helper()
	flags, _, errno := syscall.Syscall(syscall.SYS_FCNTL, uintptr(fd), syscall.F_GETFD, 0)
	if errno != 0 {
		t.Fatalf("fcntl F_GETFD fd %d: %v", fd, errno)
	}
	return flags&syscall.FD_CLOEXEC != 0
}

func TestNotifyReadyWritesToPipe(t *testing.T) {
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatalf("Pipe failed: %v", err)
	}
	defer func() { _ = r.Close() }()
	defer func() { _ = w.Close() }()
	t.Setenv("VERONICA_READY_FD", strconv.Itoa(int(w.Fd())))

	if err := NotifyReady(); err != nil {
		t.Fatalf("NotifyReady failed: %v", err)
	}
	buf := make([]byte, 16)
	n, err := r.Read(buf)
	if err != nil {
		t.Fatalf("Read failed: %v", err)
	}
	if string(buf[:n]) != "ready\n" {
		t.Fatalf("ready payload = %q, want %q", buf[:n], "ready\n")
	}
}

func TestNotifyReadyNoOpsWithoutEnv(t *testing.T) {
	t.Setenv("VERONICA_READY_FD", "")
	if err := NotifyReady(); err != nil {
		t.Fatalf("NotifyReady without env failed: %v", err)
	}
}

func TestNotifyReadyRejectsInvalidFD(t *testing.T) {
	for _, raw := range []string{"not-a-number", "0", "2"} {
		t.Run(raw, func(t *testing.T) {
			t.Setenv("VERONICA_READY_FD", raw)
			if err := NotifyReady(); err == nil {
				t.Fatalf("expected error for ready fd %q", raw)
			}
		})
	}
}

func TestWatchParentLossNoopsWithoutReadyEnv(t *testing.T) {
	t.Setenv(ReadyFDEnv, "")
	if ch := WatchParentLoss(); ch != nil {
		t.Fatal("expected nil parent-loss channel without ready fd env")
	}
}
