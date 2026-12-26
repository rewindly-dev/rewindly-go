//go:build darwin || linux

package rewindly

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"syscall"
)

// A separate group lets Stop signal a launcher and its children together.
// Its leader watches a pipe owned only by the caller. Even if Ctrl-C exits
// the caller without running Stop, EOF terminates the group. This leaves the
// application's signal handlers and the test runner's group untouched.
func configureDaemonProcess(cmd *exec.Cmd) (func(), error) {
	guard := exec.Command("/bin/sh", "-c", "trap '' INT; read -r line || kill -TERM 0")
	guard.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	pipe, err := guard.StdinPipe()
	if err != nil {
		return nil, err
	}
	if err := guard.Start(); err != nil {
		// Shell-free images can still run the binary directly. Inherit the
		// caller's group so that the terminal delivers Ctrl-C to both.
		if errors.Is(err, os.ErrNotExist) {
			return func() {}, nil
		}
		return nil, fmt.Errorf("start daemon process group: %w", err)
	}

	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true, Pgid: guard.Process.Pid}
	return func() {
		_ = pipe.Close() //nolint:errcheck // The guard may already have exited.
		_ = guard.Wait() //nolint:errcheck // The guard terminates its own group.
	}, nil
}

func signalDaemonProcess(cmd *exec.Cmd, signal os.Signal) error {
	if cmd.SysProcAttr == nil || cmd.SysProcAttr.Pgid == 0 {
		return cmd.Process.Signal(signal)
	}

	err := syscall.Kill(-cmd.SysProcAttr.Pgid, signal.(syscall.Signal))
	if errors.Is(err, syscall.ESRCH) {
		return os.ErrProcessDone
	}
	return err
}
