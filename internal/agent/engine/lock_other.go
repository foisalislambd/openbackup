//go:build !unix && !windows

package engine

import "os"

func acquireInstanceLock(stateDir string) (*os.File, error) {
	return nil, os.MkdirAll(stateDir, 0o700)
}

func releaseInstanceLock(*os.File) {}
