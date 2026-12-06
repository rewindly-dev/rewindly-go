//go:build !windows

package rewindly

import (
	"net/http"
	"net/http/httptest"
	"os"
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

func daemonTestScript(t *testing.T) string {
	t.Helper()

	path := filepath.Join(t.TempDir(), "fake-rewindlyd")
	content := "#!/bin/sh\ntrap 'exit 0' INT TERM\nwhile :; do sleep 1; done\n"
	if err := os.WriteFile(path, []byte(content), 0o700); err != nil {
		t.Fatalf("write daemon script: %v", err)
	}
	return path
}
