//go:build !unix

package pipeline

import "os/exec"

func prepareDevCmd(cmd *exec.Cmd) {
	cmd.Cancel = func() error {
		if cmd.Process == nil {
			return nil
		}
		return cmd.Process.Kill()
	}
}

func killDevGroup(_ *exec.Cmd) {}
