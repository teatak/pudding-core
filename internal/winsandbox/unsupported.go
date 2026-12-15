//go:build !windows

package winsandbox

func available() bool { return false }
