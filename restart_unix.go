//go:build unix

package pepeunit

import (
	"os"
	"syscall"
)

func restartExec() error {
	executable, err := os.Executable()
	if err != nil {
		return err
	}
	return syscall.Exec(executable, os.Args, os.Environ())
}
