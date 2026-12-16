//go:build differential && !windows

package npm

import "errors"

// shortPathName has no meaning off Windows: other platforms have no 8.3 names.
func shortPathName(string) (string, error) {
	return "", errors.New("8.3 names exist only on Windows")
}
