//go:build !linux

package containers

import (
	"context"
	"os/exec"
)

func podmanCommand(ctx context.Context, args ...string) *exec.Cmd {
	return exec.CommandContext(ctx, "podman", args...)
}
