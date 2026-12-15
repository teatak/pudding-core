//go:build !windows

package tool

import "os"

func persistedWindowsPATH() string { return "" }

// Used only by portable PowerShell policy tests.
func powerShellReadEntry(path string) (isDir, ok bool) {
	info, err := os.Lstat(path)
	if err != nil {
		return false, false
	}
	return info.IsDir(), info.IsDir() || info.Mode().IsRegular()
}
