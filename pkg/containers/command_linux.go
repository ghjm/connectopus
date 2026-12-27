package containers

import (
	"context"
	"os/exec"
	"syscall"
)

func podmanCommand(ctx context.Context, args ...string) *exec.Cmd {
	cmd := exec.CommandContext(ctx, "podman", args...)
	// Only the node should receive terminal interrupts, including during cleanup.
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	return cmd
}
