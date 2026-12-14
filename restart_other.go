//go:build !unix

package pepeunit

import "errors"

func restartExec() error {
	return errors.New("exec restart is unavailable on this platform; configure a restart callback or use RestartModeRestartPopen")
}
