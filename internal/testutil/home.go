// Package testutil isolates process state for tests that touch user settings.
package testutil

import "testing"

// UserConfigDir isolates os.UserConfigDir on macOS, Linux and Windows.
func UserConfigDir(t *testing.T) string {
	t.Helper()

	dir := t.TempDir()
	t.Setenv("HOME", dir)
	t.Setenv("XDG_CONFIG_HOME", dir)
	// Windows uses %AppData%; HOME is not consulted there.
	t.Setenv("AppData", dir)
	return dir
}
