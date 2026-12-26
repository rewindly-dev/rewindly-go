package rewindly

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"strings"
	"time"
)

// DefaultBinary is the default name of the rewindlyd binary.
const DefaultBinary = "rewindlyd"

// DaemonConfig holds configuration for starting the daemon.
type DaemonConfig struct {
	// BinaryPath is the path to the rewindlyd binary.
	// If empty, try REWINDLYD_PATH, PATH, then the verified release cache.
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
		c.BinaryPath = os.Getenv("REWINDLYD_PATH")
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

// BinaryPath returns REWINDLYD_PATH or the default command name.
// Only Daemon.Start resolves the release cache and downloads missing binaries.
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

// Start starts the daemon process. If no local binary is configured or on
// PATH, it downloads and verifies the pinned release on first use.
func (d *Daemon) Start() error {
	if d.Running() {
		return nil
	}

	binary, err := d.resolveBinary()
	if err != nil {
		return fmt.Errorf("resolve rewindlyd: %w. Set REWINDLYD_PATH to use a local binary", err)
	}

	// The daemon reports a successful bind on stdout. Its health endpoint
	// alone cannot distinguish this child from an existing listener.
	bind := &bindNotification{
		marker: d.bindMessage() + "\n",
		ready:  make(chan struct{}),
	}
	d.cmd = exec.Command(
		binary,
		"--http-addr", d.config.HTTPAddr,
		"--log-level", d.startupLogFilter(),
		"--db-type", d.config.DBType,
	)

	finish, err := configureDaemonProcess(d.cmd)
	if err != nil {
		return err
	}

	// A launcher may exit while a descendant still holds the stdout pipe.
	d.cmd.WaitDelay = time.Second
	d.cmd.Stdout = bind
	if err := d.cmd.Start(); err != nil {
		finish()
		return fmt.Errorf("failed to start daemon: %w. Set REWINDLYD_PATH to specify the binary path", err)
	}

	d.done = make(chan struct{})
	go func(cmd *exec.Cmd, done chan struct{}) {
		d.waitErr = cmd.Wait()
		finish()
		close(done)
	}(d.cmd, d.done)

	if err := d.waitForReady(bind.ready); err != nil {
		return errors.Join(err, d.Stop())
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

	signalErr := signalDaemonProcess(d.cmd, os.Interrupt)
	if signalErr == nil {
		timer := time.NewTimer(gracePeriod)
		defer timer.Stop()

		select {
		case <-d.done:
			return nil
		case <-timer.C:
		}
	}

	if err := signalDaemonProcess(d.cmd, os.Kill); err != nil && !errors.Is(err, os.ErrProcessDone) {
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

func (d *Daemon) bindMessage() string {
	return "HTTP API listening on " + d.config.HTTPAddr
}

type bindNotification struct {
	marker string
	tail   string
	ready  chan struct{}
}

func (n *bindNotification) Write(p []byte) (int, error) {
	if n.marker == "" {
		return len(p), nil
	}

	// A log line can span multiple writes. Retain at most one partial marker.
	text := n.tail + string(p)
	if strings.Contains(text, n.marker) {
		close(n.ready)
		n.marker, n.tail = "", ""
	} else {
		n.tail = strings.Clone(text[max(0, len(text)-len(n.marker)+1):])
	}

	return len(p), nil
}

func (d *Daemon) startupLogFilter() string {
	switch d.config.LogLevel {
	case "info", "debug", "trace":
		return d.config.LogLevel
	default:
		return d.config.LogLevel + ",rewindlyd=info"
	}
}

func (d *Daemon) waitForReady(bound <-chan struct{}) error {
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

	select {
	case <-bound:
	case <-ctx.Done():
		return d.startupError(done, fmt.Sprintf("%q on stdout", d.bindMessage()))
	}

	url := d.ControlPlaneURL() + "/healthz"
	client := &http.Client{Transport: &http.Transport{
		DisableKeepAlives: true,
	}}

	delay := 5 * time.Millisecond
	timer := time.NewTimer(0)
	defer timer.Stop()

	for {
		select {
		case <-ctx.Done():
			return d.startupError(done, url)
		case <-timer.C:
			ready, err := d.checkReady(ctx, client, url)
			if err != nil {
				return err
			}
			if ready {
				return nil
			}

			timer.Reset(delay)
			delay = min(delay*2, 100*time.Millisecond)
		}
	}
}

func (d *Daemon) startupError(done <-chan struct{}, waitingFor string) error {
	select {
	case <-done:
		if d.waitErr != nil {
			return fmt.Errorf("daemon exited before becoming ready: %w", d.waitErr)
		}

		return errors.New("daemon exited before becoming ready")
	default:
		return fmt.Errorf("daemon failed to start within %v while waiting for %s", d.config.WaitTimeout, waitingFor)
	}
}

func (d *Daemon) checkReady(ctx context.Context, client *http.Client, url string) (bool, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return false, err
	}

	resp, err := client.Do(req)
	if err != nil {
		return false, nil
	}
	closeResponseBody(resp.Body)

	if engine := resp.Header.Get("Rewindly-DB-Type"); engine != "" && engine != d.config.DBType {
		return false, fmt.Errorf("daemon reports database type %q, expected %q", engine, d.config.DBType)
	}

	return resp.StatusCode == http.StatusOK && ctx.Err() == nil && d.Running(), nil
}
