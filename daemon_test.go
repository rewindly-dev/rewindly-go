//go:build !windows

package rewindly

import (
	"bufio"
	"errors"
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

		writeTestResponse(t, w, "ok")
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

func TestDaemonHealthEngine(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Rewindly-DB-Type", "postgres")
		w.WriteHeader(http.StatusOK)
	}))
	defer server.Close()

	d := NewDaemon(DaemonConfig{DBType: "mysql"})
	if ready, err := d.checkReady(t.Context(), server.Client(), server.URL); ready || err == nil {
		t.Fatalf("accepted mismatched engine: ready=%v error=%v", ready, err)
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
			WaitTimeout: 200 * time.Millisecond,
		})

		if err := daemon.Start(); err == nil || !strings.Contains(err.Error(), "/healthz") {
			t.Fatalf("Start() error = %v", err)
		}
		if daemon.Running() {
			t.Fatal("daemon should be stopped after readiness failure")
		}
	})
}

func TestDaemonStopWithInheritedStdout(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	defer server.Close()

	path := filepath.Join(t.TempDir(), "wrapper")
	script := `#!/bin/sh
trap '' INT
sleep 4 &
echo "HTTP API listening on $2"
wait
`
	if err := os.WriteFile(path, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	d := NewDaemon(DaemonConfig{BinaryPath: path, HTTPAddr: server.Listener.Addr().String()})
	if err := d.Start(); err != nil {
		t.Fatal(err)
	}

	start := time.Now()
	if err := d.stop(10 * time.Millisecond); err != nil {
		t.Fatal(err)
	}
	if elapsed := time.Since(start); elapsed > 2*time.Second {
		t.Fatalf("waited for inherited stdout: %v", elapsed)
	}
}

func TestSQLiteLauncherIntegration(t *testing.T) {
	requireSQLiteIntegration(t)
	daemon := startSQLiteDaemon(t)
	if err := daemon.Stop(); err != nil {
		t.Fatal(err)
	}

	t.Setenv("REAL_DAEMON", daemon.cmd.Path)
	path := filepath.Join(t.TempDir(), "wrapper")
	for _, redirect := range []string{"", " >/dev/null"} {
		checkLauncher(t, path, daemon.config.HTTPAddr, redirect)
		if err := daemon.Start(); err != nil {
			t.Fatalf("launcher left port occupied: %v", err)
		}
		if err := daemon.Stop(); err != nil {
			t.Fatal(err)
		}
	}
}

func checkLauncher(t *testing.T, path, address, redirect string) {
	t.Helper()

	script := "#!/bin/sh\n\"$REAL_DAEMON\" \"$@\"" + redirect + "\nexit $?\n"
	if err := os.WriteFile(path, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}

	d := NewDaemon(DaemonConfig{BinaryPath: path, DBType: "sqlite", HTTPAddr: address, WaitTimeout: time.Second})
	err := d.Start()
	if stopErr := d.Stop(); stopErr != nil {
		t.Fatal(stopErr)
	}
	if redirect == "" && err != nil {
		t.Fatal(err)
	}
	if redirect != "" && (err == nil || !strings.Contains(err.Error(), "stdout")) {
		t.Fatalf("missing stdout diagnostic: %v", err)
	}
}

func TestDaemonMissingBindNotification(t *testing.T) {
	path := filepath.Join(t.TempDir(), "silent")
	if err := os.WriteFile(path, []byte("#!/bin/sh\nexec sleep 5\n"), 0o700); err != nil {
		t.Fatal(err)
	}

	d := NewDaemon(DaemonConfig{BinaryPath: path, WaitTimeout: 100 * time.Millisecond})
	err := d.Start()
	if err == nil || !strings.Contains(err.Error(), "HTTP API listening on 127.0.0.1:13000") || !strings.Contains(err.Error(), "stdout") {
		t.Fatalf("missing bind diagnostic: %v", err)
	}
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
	t.Cleanup(func() {
		if err := cmd.Process.Kill(); err != nil && !errors.Is(err, os.ErrProcessDone) {
			t.Errorf("kill daemon: %v", err)
		}
	})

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
	content := "#!/bin/sh\necho \"HTTP API listening on $2\"\ntrap 'exit 0' INT TERM\nwhile :; do sleep 1; done\n"
	if err := os.WriteFile(path, []byte(content), 0o700); err != nil {
		t.Fatalf("write daemon script: %v", err)
	}

	return path
}

func TestDaemonSplitBindNotification(t *testing.T) {
	const marker = "HTTP API listening on 127.0.0.1:13000\n"
	for split := 1; split < len(marker); split++ {
		n := bindNotification{marker: marker, ready: make(chan struct{})}
		if _, err := n.Write([]byte("INFO " + marker[:split])); err != nil {
			t.Fatal(err)
		}
		select {
		case <-n.ready:
			t.Fatalf("ready before byte %d", split)
		default:
		}
		if _, err := n.Write([]byte(marker[split:] + "next line\n")); err != nil {
			t.Fatal(err)
		}
		select {
		case <-n.ready:
		default:
			t.Fatalf("missed notification split at byte %d", split)
		}
	}
}
