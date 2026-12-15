//go:build windows

package tool

import (
	"strings"

	"golang.org/x/sys/windows"
	"golang.org/x/sys/windows/registry"
)

// persistedWindowsPATH returns the machine and user PATH from the registry, in
// the order Windows composes them for a new logon process.
func persistedWindowsPATH() string {
	var parts []string
	for _, source := range []struct {
		root registry.Key
		path string
	}{
		{registry.LOCAL_MACHINE, `SYSTEM\CurrentControlSet\Control\Session Manager\Environment`},
		{registry.CURRENT_USER, `Environment`},
	} {
		key, err := registry.OpenKey(source.root, source.path, registry.QUERY_VALUE)
		if err != nil {
			continue
		}
		value, valueType, err := key.GetStringValue("Path")
		key.Close()
		if err != nil || value == "" {
			continue
		}
		if valueType == registry.EXPAND_SZ {
			if expanded, err := registry.ExpandString(value); err == nil {
				value = expanded
			}
		}
		parts = append(parts, value)
	}
	return strings.Join(parts, ";")
}

// Inspect the entry itself. A hard link can give an unrelated file a
// harmless source name, and a junction can leave the checked directory.
func powerShellReadEntry(path string) (isDir, ok bool) {
	p, err := windows.UTF16PtrFromString(path)
	if err != nil {
		return false, false
	}
	h, err := windows.CreateFile(p, windows.FILE_READ_ATTRIBUTES,
		windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE|windows.FILE_SHARE_DELETE, nil, windows.OPEN_EXISTING,
		windows.FILE_FLAG_BACKUP_SEMANTICS|windows.FILE_FLAG_OPEN_REPARSE_POINT, 0)
	if err != nil {
		return false, false
	}
	defer windows.CloseHandle(h)
	var info windows.ByHandleFileInformation
	if windows.GetFileInformationByHandle(h, &info) != nil ||
		info.FileAttributes&(windows.FILE_ATTRIBUTE_REPARSE_POINT|windows.FILE_ATTRIBUTE_HIDDEN|windows.FILE_ATTRIBUTE_SYSTEM) != 0 {
		return false, false
	}
	isDir = info.FileAttributes&windows.FILE_ATTRIBUTE_DIRECTORY != 0
	return isDir, isDir || info.NumberOfLinks == 1
}
