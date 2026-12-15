package winsandbox

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"sync"
	"unsafe"

	"golang.org/x/sys/windows"
)

// Microsoft MXC SDK 1.2.0, V1 JSON ABI. Load only the runtime installed
// alongside puddingd, never a DLL selected by cwd, PATH, or the caller.
type runtimeAPI struct {
	probe, spawn, wait, free, freeString, freeError *windows.Proc
}

type errorDetail struct{ message, operation, code, remediation, details *byte }

var runtimeMXC = sync.OnceValue(func() *runtimeAPI {
	exe, err := os.Executable()
	if err != nil {
		return nil
	}
	h, err := windows.LoadLibraryEx(filepath.Join(filepath.Dir(exe), "mxc_ffi.dll"), 0, windows.LOAD_LIBRARY_SEARCH_SYSTEM32)
	if err != nil {
		return nil
	}
	dll := &windows.DLL{Handle: h, Name: "mxc_ffi.dll"}
	var api runtimeAPI
	for name, dest := range map[string]**windows.Proc{
		"mxc_probe_request_json_with_error": &api.probe, "mxc_spawn_extended_json": &api.spawn,
		"mxc_sandbox_wait_with_error": &api.wait, "mxc_sandbox_free": &api.free,
		"mxc_string_free": &api.freeString, "mxc_error_detail_free": &api.freeError,
	} {
		if *dest, err = dll.FindProc(name); err != nil {
			dll.Release()
			return nil
		}
	}
	var result *byte
	var detail errorDetail
	status, _, _ := api.probe.Call(0, uintptr(unsafe.Pointer(&result)), uintptr(unsafe.Pointer(&detail)))
	if status != 0 || result == nil {
		api.freeError.Call(uintptr(unsafe.Pointer(&detail)))
		dll.Release()
		return nil
	}
	var support struct {
		Tier                  string
		Error                 *string
		NeedsDaclAugmentation bool
		Probes                struct{ BaseContainerApiPresent bool }
	}
	err = json.Unmarshal([]byte(windows.BytePtrToString(result)), &support)
	api.freeString.Call(uintptr(unsafe.Pointer(result)))
	if err != nil || support.Error != nil || !support.Probes.BaseContainerApiPresent || support.Tier != "base-container" || support.NeedsDaclAugmentation {
		dll.Release()
		return nil
	}
	return &api
})

func available() bool { return runtimeMXC() != nil }

const helperArg = "--pudding-mxc-stdio"

// A separate copy of the executable gives MXC the command's stdin/stdout/
// stderr, including a live background stdin. The daemon never replaces its
// own standard streams. Only the parent constructs the request.
func init() {
	if len(os.Args) == 4 && os.Args[1] == helperArg {
		os.Exit(runHelper(os.Args[2], os.Args[3]))
	}
}

func inheritedPipe(name string) *os.File {
	h, err := strconv.ParseUint(name, 10, 64)
	if err != nil || h == 0 {
		return nil
	}
	if err := windows.SetHandleInformation(windows.Handle(h), windows.HANDLE_FLAG_INHERIT, 0); err != nil {
		return nil
	}
	return os.NewFile(uintptr(h), "mxc-control")
}

func runHelper(req, ready string) int {
	in, out := inheritedPipe(req), inheritedPipe(ready)
	if in == nil || out == nil {
		return 1
	}
	data, err := io.ReadAll(in)
	in.Close()
	if err != nil || len(data) == 0 {
		return 1
	}
	api := runtimeMXC()
	if api == nil {
		fmt.Fprint(out, "MXC unavailable")
		return 1
	}
	// Stable contract, experimental=false, MXC_SPAWN_STDIO_INHERIT=1.
	var box uintptr
	var detail errorDetail
	data = append(data, 0)
	status, _, _ := api.spawn.Call(uintptr(unsafe.Pointer(&data[0])), 0, 1, uintptr(unsafe.Pointer(&box)), uintptr(unsafe.Pointer(&detail)))
	if status != 0 {
		// Avoid logging the request or diagnostics that can contain env values.
		fmt.Fprintf(out, "MXC launch failed (status %d, %s)", status, windows.BytePtrToString(detail.code))
		api.freeError.Call(uintptr(unsafe.Pointer(&detail)))
		return 1
	}
	defer api.free.Call(box)
	if _, err = out.WriteString("ready"); err != nil {
		return 1
	}
	out.Close()
	var code, timedOut int32
	status, _, _ = api.wait.Call(box, uintptr(unsafe.Pointer(&code)), uintptr(unsafe.Pointer(&timedOut)), uintptr(unsafe.Pointer(&detail)))
	if status != 0 {
		api.freeError.Call(uintptr(unsafe.Pointer(&detail)))
		fmt.Fprintln(os.Stderr, "MXC wait failed", status)
		return 1
	}
	if timedOut != 0 {
		return 124
	}
	return int(code)
}

// The helper starts inside the existing Windows job before it receives the
// request. Explicit readiness distinguishes launch failure from child exit.
func Handshake(start func(args []string, handles []windows.Handle) error, data []byte) error {
	in, send, err := os.Pipe()
	if err != nil {
		return err
	}
	defer in.Close()
	defer send.Close()
	receive, out, err := os.Pipe()
	if err != nil {
		return err
	}
	defer receive.Close()
	defer out.Close()
	handles := []windows.Handle{windows.Handle(in.Fd()), windows.Handle(out.Fd())}
	args := []string{helperArg}
	for _, h := range handles {
		if err = windows.SetHandleInformation(h, windows.HANDLE_FLAG_INHERIT, windows.HANDLE_FLAG_INHERIT); err != nil {
			return err
		}
		args = append(args, strconv.FormatUint(uint64(h), 10))
	}
	if err = start(args, handles); err != nil {
		return err
	}
	in.Close()
	out.Close()
	if _, err = send.Write(data); err != nil {
		return err
	}
	send.Close()
	response, err := io.ReadAll(receive)
	if err != nil {
		return err
	}
	if string(response) != "ready" {
		if len(response) == 0 {
			return errors.New("MXC helper exited during launch")
		}
		return errors.New(string(response))
	}
	return nil
}
