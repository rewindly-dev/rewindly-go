//go:build !darwin && !linux

package rewindly

import (
	"os"
	"os/exec"
)

func configureDaemonProcess(cmd *exec.Cmd) (func(), error) { return func() {}, nil }

func signalDaemonProcess(cmd *exec.Cmd, signal os.Signal) error {
	return cmd.Process.Signal(signal)
}
