//go:build !linux

package cli

import "context"

func watchFileDirs(ctx context.Context, paths []string, onChange func()) {
	<-ctx.Done()
}
