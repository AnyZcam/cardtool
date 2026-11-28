//go:build !windows

package cardreader

// RunHelper reports false: only Windows starts the app again as a helper
// (see reader_windows.go).
func RunHelper(args []string) (code int, ran bool) { return 0, false }
