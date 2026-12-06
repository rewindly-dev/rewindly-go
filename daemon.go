package rewindly

import (
	"context"
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"time"
)

// DefaultBinary is the default name of the rewindlyd binary.
const DefaultBinary = "rewindlyd"

// DaemonConfig holds configuration for starting the daemon.
type DaemonConfig struct {
	// BinaryPath is the path to the rewindlyd binary.
	// If empty, uses REWINDLYD_PATH env var or "rewindlyd".
	BinaryPath string

	// HTTPAddr is the address for the HTTP API.
	// Default: "127.0.0.1:13000"
	HTTPAddr string

	// LogLevel is the log level for the daemon.
	// Default: "info"
	LogLevel string

	// DBType is the database type.
	// Default: "mysql"
	DBType string

	// WaitTimeout is how long to wait for the daemon to be ready.
	// Default: 10 seconds
	WaitTimeout time.Duration
}

func (c *DaemonConfig) setDefaults() {
	if c.BinaryPath == "" {
		c.BinaryPath = BinaryPath()
	}
	if c.HTTPAddr == "" {
		c.HTTPAddr = "127.0.0.1:13000"
	}
	if c.LogLevel == "" {
		c.LogLevel = "info"
	}
	if c.DBType == "" {
		c.DBType = "mysql"
	}
	if c.WaitTimeout == 0 {
		c.WaitTimeout = 10 * time.Second
	}
}

// Daemon manages the rewindlyd daemon process.
type Daemon struct {
	config  DaemonConfig
	cmd     *exec.Cmd
	running bool
}

// BinaryPath returns the path to the rewindlyd binary.
// Uses REWINDLYD_PATH environment variable if set.
func BinaryPath() string {
	if path := os.Getenv("REWINDLYD_PATH"); path != "" {
		return path
	}
	return DefaultBinary
}

// NewDaemon creates a new Daemon with the given configuration.
func NewDaemon(config DaemonConfig) *Daemon {
	config.setDefaults()
	return &Daemon{config: config}
}

// Start starts the daemon process.
func (d *Daemon) Start() error {
	if d.running {
		return nil
	}

	d.cmd = exec.Command(
		d.config.BinaryPath,
		"--http-addr", d.config.HTTPAddr,
		"--log-level", d.config.LogLevel,
		"--db-type", d.config.DBType,
	)

	if err := d.cmd.Start(); err != nil {
		return fmt.Errorf("failed to start daemon: %w. Set REWINDLYD_PATH to specify the binary path", err)
	}

	d.running = true

	if err := d.waitForReady(); err != nil {
		_ = d.Stop()
		return err
	}

	return nil
}

// Stop stops the daemon process.
func (d *Daemon) Stop() error {
	if !d.running || d.cmd == nil || d.cmd.Process == nil {
		return nil
	}

	if err := d.cmd.Process.Signal(os.Interrupt); err != nil {
		// Try kill if interrupt fails
		if killErr := d.cmd.Process.Kill(); killErr != nil {
			return fmt.Errorf("failed to stop daemon: interrupt: %v; kill: %w", err, killErr)
		}
	}

	// A process stopped by a signal normally returns an ExitError.
	_ = d.cmd.Wait()
	d.running = false
	return nil
}

// Running returns true if the daemon is running.
func (d *Daemon) Running() bool {
	return d.running
}

// ControlPlaneURL returns the control plane URL.
func (d *Daemon) ControlPlaneURL() string {
	return "http://" + d.config.HTTPAddr
}

func (d *Daemon) waitForReady() error {
	ctx, cancel := context.WithTimeout(context.Background(), d.config.WaitTimeout)
	defer cancel()

	url := d.ControlPlaneURL() + "/healthz"

	for {
		select {
		case <-ctx.Done():
			return fmt.Errorf("daemon failed to start within %v", d.config.WaitTimeout)
		default:
			resp, err := http.Get(url)
			if err == nil {
				closeResponseBody(resp.Body)
				if resp.StatusCode == http.StatusOK {
					return nil
				}
			}
			time.Sleep(100 * time.Millisecond)
		}
	}
}
