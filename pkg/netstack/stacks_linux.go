//go:build linux

package netstack

import (
	"context"
	"github.com/ghjm/connectopus/pkg/proto"
)

func NewStackDefault(ctx context.Context, addr proto.IP, mtu uint16) (NetStack, error) {
	return NewStackFdbased(ctx, addr, mtu)
}

var stackBuilders = []NewStackFunc{
	NewStackChannel,
	NewStackFdbased,
}
