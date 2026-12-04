//go:build !linux

package dbhealer

func mountSupportsLinksOrSymlinks(string) bool {
	return true
}
