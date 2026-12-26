//go:build darwin || linux

package rewindly

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"syscall"
	"testing"
	"time"
)

func TestDaemonReapsGuard(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	defer server.Close()

	d := NewDaemon(DaemonConfig{BinaryPath: daemonTestScript(t), HTTPAddr: server.Listener.Addr().String()})
	for range 10 {
		if err := d.Start(); err != nil {
			t.Fatal(err)
		}

		// The guard leads the group. Check its PID separately from the daemon.
		pgid, err := syscall.Getpgid(d.cmd.Process.Pid)
		if stopErr := d.Stop(); stopErr != nil {
			t.Fatal(stopErr)
		}
		if err != nil || pgid <= 0 || pgid == syscall.Getpgrp() || pgid == d.cmd.Process.Pid {
			t.Fatalf("expected a dedicated guard, pgid=%d err=%v", pgid, err)
		}
		if err := syscall.Kill(pgid, 0); !errors.Is(err, syscall.ESRCH) {
			t.Fatalf("guard %d was not reaped by Stop: %v", pgid, err)
		}
	}
}

func TestDaemonWithoutShell(t *testing.T) {
	if os.Getenv("REWINDLY_GO_TEST_NO_SHELL") == "" {
		t.Skip("set REWINDLY_GO_TEST_NO_SHELL=1 in a shell-free image")
	}
	if _, err := os.Stat("/bin/sh"); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("expected /bin/sh to be absent, stat error: %v", err)
	}

	d := startSQLiteDaemon(t)
	pgid, err := syscall.Getpgid(d.cmd.Process.Pid)
	if err != nil || pgid != syscall.Getpgrp() {
		t.Fatalf("daemon group=%d, want caller group %d, err=%v", pgid, syscall.Getpgrp(), err)
	}
}

func TestSQLiteDaemonInterruptIntegration(t *testing.T) {
	requireSQLiteIntegration(t)
	if os.Getenv("REWINDLY_INTERRUPT_HELPER") == "1" {
		runInterruptHelper(t)
		return
	}

	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestSQLiteDaemonInterruptIntegration$")
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Env = append(os.Environ(), "REWINDLY_INTERRUPT_HELPER=1")
	cmd.Stderr = os.Stderr
	output, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}

	var addr string
	var pid int
	_, scanErr := fmt.Fscan(bufio.NewReader(output), &addr, &pid)
	signalErr := syscall.Kill(-cmd.Process.Pid, syscall.SIGINT)
	waitErr := cmd.Wait()
	if scanErr != nil || signalErr != nil || waitErr == nil {
		t.Fatalf("helper: scan=%v signal=%v wait=%v", scanErr, signalErr, waitErr)
	}
	checkDaemonReleasedPort(t, addr, pid)
}

func runInterruptHelper(t *testing.T) {
	t.Helper()

	addr := freeDaemonAddress(t)
	d := NewDaemon(DaemonConfig{HTTPAddr: addr, DBType: "sqlite"})
	if err := d.Start(); err != nil {
		t.Fatal(err)
	}

	// The parent interrupts this entire group without letting us call Stop.
	fmt.Println(addr, d.cmd.Process.Pid)
	<-d.done
}

func checkDaemonReleasedPort(t *testing.T, addr string, pid int) {
	t.Helper()

	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		ln, err := net.Listen("tcp", addr)
		if err == nil {
			if err := ln.Close(); err != nil {
				t.Fatal(err)
			}
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	if err := syscall.Kill(pid, syscall.SIGKILL); err != nil && !errors.Is(err, syscall.ESRCH) {
		t.Error(err)
	}
	t.Fatalf("daemon still occupies %s after Ctrl-C", addr)
}

func TestDaemonWaitDelay(t *testing.T) {
	if os.Getenv("REWINDLY_PIPE_HELPER") == "1" {
		runPipeHelper(t)
		return
	}
	path := t.TempDir() + "/launcher"
	t.Setenv("REWINDLY_PIPE_HELPER", "1")
	t.Setenv("REWINDLY_TEST_BINARY", os.Args[0])
	script := "#!/bin/sh\nexec \"$REWINDLY_TEST_BINARY\" -test.run=^TestDaemonWaitDelay$\n"
	if err := os.WriteFile(path, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	d := NewDaemon(DaemonConfig{BinaryPath: path, WaitTimeout: 6 * time.Second})
	if err := d.Start(); !errors.Is(err, exec.ErrWaitDelay) {
		t.Fatalf("expected bounded pipe wait, got %v", err)
	}
}

func runPipeHelper(t *testing.T) {
	t.Helper()
	cmd := exec.Command("sleep", "4")
	cmd.Stdout = os.Stdout
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	if err := cmd.Process.Release(); err != nil {
		t.Fatal(err)
	}
}
