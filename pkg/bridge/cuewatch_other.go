//go:build !linux

package bridge

import "context"

// WatchMountChanges returns a nil wake channel and no-op stop function on non-Linux hosts.
func WatchMountChanges(ctx context.Context) (<-chan struct{}, func()) {
	return watchMountChanges(ctx)
}

func watchMountChanges(context.Context) (<-chan struct{}, func()) {
	return nil, func() {}
}
