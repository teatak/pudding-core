// Package winsandbox runs Windows commands using Microsoft Execution Containers.
package winsandbox

import (
	"os"
	"runtime"
)

// Only the daemon's environment can opt out. Support is determined by
// probing the bundled runtime, never by a command's environment or OS build.
func Enabled() bool {
	return runtime.GOOS == "windows" && (runtime.GOARCH == "amd64" || runtime.GOARCH == "arm64") &&
		os.Getenv("PUDDING_WINDOWS_COMMAND_SANDBOX") != "0" && available()
}
