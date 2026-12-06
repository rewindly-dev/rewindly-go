//go:build !windows

package rewindly

import (
	"bufio"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestDaemonConfigDefaults(t *testing.T) {
	t.Setenv("REWINDLYD_PATH", "/tmp/custom-rewindlyd")

	config := DaemonConfig{}
	config.setDefaults()

	if config.BinaryPath != "/tmp/custom-rewindlyd" {
		t.Errorf("BinaryPath = %q", config.BinaryPath)
	}
	if config.HTTPAddr != "127.0.0.1:13000" {
		t.Errorf("HTTPAddr = %q", config.HTTPAddr)
	}
	if config.LogLevel != "info" {
		t.Errorf("LogLevel = %q", config.LogLevel)
	}
	if config.DBType != "mysql" {
		t.Errorf("DBType = %q", config.DBType)
	}
	if config.WaitTimeout != 10*time.Second {
		t.Errorf("WaitTimeout = %v", config.WaitTimeout)
	}
}

func TestBinaryPathDefault(t *testing.T) {
	t.Setenv("REWINDLYD_PATH", "")
	if got := BinaryPath(); got != DefaultBinary {
		t.Errorf("BinaryPath() = %q, want %q", got, DefaultBinary)
	}
}

func TestDaemonLifecycle(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/healthz" {
			http.NotFound(w, r)
			return
		}
		_, _ = w.Write([]byte("ok"))
	}))
	t.Cleanup(server.Close)

	daemon := NewDaemon(DaemonConfig{
		BinaryPath:  daemonTestScript(t),
		HTTPAddr:    strings.TrimPrefix(server.URL, "http://"),
		DBType:      "postgres",
		LogLevel:    "debug",
		WaitTimeout: time.Second,
	})

	if daemon.Running() {
		t.Fatal("new daemon should not be running")
	}
	if daemon.ControlPlaneURL() != server.URL {
		t.Errorf("ControlPlaneURL() = %q, want %q", daemon.ControlPlaneURL(), server.URL)
	}
	if err := daemon.Start(); err != nil {
		t.Fatalf("Start() error = %v", err)
	}
	if !daemon.Running() {
		t.Fatal("daemon should be running")
	}
	if err := daemon.Start(); err != nil {
		t.Fatalf("second Start() error = %v", err)
	}
	if err := daemon.Stop(); err != nil {
		t.Fatalf("Stop() error = %v", err)
	}
	if daemon.Running() {
		t.Fatal("daemon should be stopped")
	}
	if err := daemon.Stop(); err != nil {
		t.Fatalf("second Stop() error = %v", err)
	}
}

func TestDaemonStartErrors(t *testing.T) {
	t.Run("missing binary", func(t *testing.T) {
		daemon := NewDaemon(DaemonConfig{BinaryPath: filepath.Join(t.TempDir(), "missing")})
		if err := daemon.Start(); err == nil || !strings.Contains(err.Error(), "failed to start daemon") {
			t.Fatalf("Start() error = %v", err)
		}
	})

	t.Run("process exits before readiness", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "exiting-rewindlyd")
		if err := os.WriteFile(path, []byte("#!/bin/sh\nexit 7\n"), 0o700); err != nil {
			t.Fatal(err)
		}
		daemon := NewDaemon(DaemonConfig{
			BinaryPath:  path,
			HTTPAddr:    "127.0.0.1:1",
			WaitTimeout: time.Second,
		})
		if err := daemon.Start(); err == nil || !strings.Contains(err.Error(), "exit status 7") {
			t.Fatalf("Start() error = %v", err)
		}
		if daemon.Running() {
			t.Fatal("daemon should be stopped after process exit")
		}
	})

	t.Run("readiness timeout", func(t *testing.T) {
		daemon := NewDaemon(DaemonConfig{
			BinaryPath:  daemonTestScript(t),
			HTTPAddr:    "127.0.0.1:1",
			WaitTimeout: time.Millisecond,
		})
		if err := daemon.Start(); err == nil || !strings.Contains(err.Error(), "failed to start within") {
			t.Fatalf("Start() error = %v", err)
		}
		if daemon.Running() {
			t.Fatal("daemon should be stopped after readiness failure")
		}
	})
}

func TestDaemonKillsProcessAfterGracePeriod(t *testing.T) {
	cmd := exec.Command("sh", "-c", "trap '' INT; echo ready; exec sleep 60")
	ready, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = cmd.Process.Kill() })
	if line, err := bufio.NewReader(ready).ReadString('\n'); err != nil || line != "ready\n" {
		t.Fatalf("child readiness = %q, %v", line, err)
	}
	d := &Daemon{cmd: cmd, done: make(chan struct{})}
	go func() {
		d.waitErr = cmd.Wait()
		close(d.done)
	}()

	if err := d.stop(10 * time.Millisecond); err != nil {
		t.Fatal(err)
	}
	if d.Running() || d.waitErr == nil || !strings.Contains(d.waitErr.Error(), "killed") {
		t.Fatalf("daemon process was not killed and reaped: %v", d.waitErr)
	}
}

func daemonTestScript(t *testing.T) string {
	t.Helper()

	path := filepath.Join(t.TempDir(), "fake-rewindlyd")
	content := "#!/bin/sh\ntrap 'exit 0' INT TERM\nwhile :; do sleep 1; done\n"
	if err := os.WriteFile(path, []byte(content), 0o700); err != nil {
		t.Fatalf("write daemon script: %v", err)
	}
	return path
}
