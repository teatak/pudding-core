package tool

import (
	"runtime"
	"strconv"
	"strings"
)

// Auto can inspect a single process without giving a shell access to the
// host. Only the pinned system binary and the parsed operands reach exec.
func hostProcessQuery(args commandRunArgs) []string {
	if runtime.GOOS != "darwin" || args.Execution != CommandExecutionHost || args.Background || args.TTY ||
		len(args.Env) != 0 || len(args.MutationPaths) != 0 {
		return nil
	}
	argv, assignments := literalGrantCommand(args.Command)
	if len(assignments) != 0 || len(argv) != 5 || (argv[0] != "ps" && argv[0] != "/bin/ps") || argv[1] != "-p" || argv[3] != "-o" {
		return nil
	}
	pid, err := strconv.ParseUint(argv[2], 10, 31)
	if err != nil || pid == 0 || strconv.FormatUint(pid, 10) != argv[2] {
		return nil
	}
	// command/args and environment can expose credentials. ucomm is the
	// short process name. Do not accept aliases, custom headings or lists of PIDs.
	for _, field := range strings.Split(argv[4], ",") {
		switch strings.TrimSuffix(field, "=") {
		case "pid", "ppid", "lstart", "etime", "stat", "ucomm":
		default:
			return nil
		}
	}
	return argv[1:]
}
