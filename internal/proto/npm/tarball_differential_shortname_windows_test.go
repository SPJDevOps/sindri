//go:build differential && windows

package npm

import (
	"fmt"
	"syscall"
	"unsafe"
)

var getShortPathName = syscall.NewLazyDLL("kernel32.dll").NewProc("GetShortPathNameW")

// shortPathName asks Windows for the 8.3 form of an existing path. A volume with
// 8.3 name creation off answers with the long path unchanged.
func shortPathName(path string) (string, error) {
	in, err := syscall.UTF16PtrFromString(path)
	if err != nil {
		return "", err
	}
	buf := make([]uint16, 4096)
	n, _, callErr := getShortPathName.Call( //nolint:gosec // G103: a documented Win32 call on a buffer this function owns
		uintptr(unsafe.Pointer(in)), uintptr(unsafe.Pointer(&buf[0])), uintptr(len(buf)))
	if n == 0 {
		return "", fmt.Errorf("GetShortPathNameW %s: %w", path, callErr)
	}
	if int(n) > len(buf) {
		return "", fmt.Errorf("GetShortPathNameW %s: result needs %d characters", path, n)
	}
	return syscall.UTF16ToString(buf[:n]), nil
}
