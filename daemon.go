package rewindly

import (
	"context"
	"errors"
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
	done    chan struct{}
	waitErr error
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
	if d.Running() {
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

	d.done = make(chan struct{})
	go func(cmd *exec.Cmd, done chan struct{}) {
		d.waitErr = cmd.Wait()
		close(done)
	}(d.cmd, d.done)

	if err := d.waitForReady(); err != nil {
		_ = d.Stop()
		return err
	}

	return nil
}

// Stop stops the daemon process.
func (d *Daemon) Stop() error {
	return d.stop(5 * time.Second)
}

func (d *Daemon) stop(gracePeriod time.Duration) error {
	if !d.Running() {
		return nil
	}

	signalErr := d.cmd.Process.Signal(os.Interrupt)
	if signalErr == nil {
		timer := time.NewTimer(gracePeriod)
		defer timer.Stop()
		select {
		case <-d.done:
			return nil
		case <-timer.C:
		}
	}

	if err := d.cmd.Process.Kill(); err != nil && !errors.Is(err, os.ErrProcessDone) {
		return fmt.Errorf("failed to kill daemon after interrupt (%v): %w", signalErr, err)
	}
	<-d.done
	return nil
}

// Running returns true if the daemon is running.
func (d *Daemon) Running() bool {
	if d.done == nil {
		return false
	}
	select {
	case <-d.done:
		return false
	default:
		return true
	}
}

// ControlPlaneURL returns the control plane URL.
func (d *Daemon) ControlPlaneURL() string {
	return "http://" + d.config.HTTPAddr
}

func (d *Daemon) waitForReady() error {
	ctx, cancel := context.WithTimeout(context.Background(), d.config.WaitTimeout)
	defer cancel()

	done := d.done
	go func() {
		select {
		case <-done:
			cancel()
		case <-ctx.Done():
		}
	}()

	url := d.ControlPlaneURL() + "/healthz"
	client := &http.Client{Transport: &http.Transport{
		DisableKeepAlives: true,
		Proxy:             http.ProxyFromEnvironment,
	}}
	delay := 5 * time.Millisecond
	timer := time.NewTimer(0)
	defer timer.Stop()
	for {
		select {
		case <-ctx.Done():
			select {
			case <-done:
				if d.waitErr != nil {
					return fmt.Errorf("daemon exited before becoming ready: %w", d.waitErr)
				}
				return errors.New("daemon exited before becoming ready")
			default:
				return fmt.Errorf("daemon failed to start within %v", d.config.WaitTimeout)
			}
		case <-timer.C:
			req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
			if err != nil {
				return err
			}
			resp, err := client.Do(req)
			if err == nil {
				closeResponseBody(resp.Body)
				if resp.StatusCode == http.StatusOK && ctx.Err() == nil && d.Running() {
					return nil
				}
			}
			timer.Reset(delay)
			delay = min(delay*2, 100*time.Millisecond)
		}
	}
}
