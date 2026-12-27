//go:build !linux

package netns

import (
	"context"
	"errors"
	"github.com/ghjm/connectopus/pkg/proto"
	"github.com/ghjm/golib/pkg/chanreader"
	"os/exec"
)

type Link struct {
	publisher *chanreader.Publisher
}

func New(ctx context.Context, addr proto.IP, domain string, dnsServer string, params Options) (*Link, error) {
	return nil, errors.ErrUnsupported
}

func (ns *Link) SendPacket(packet []byte) error {
	return errors.ErrUnsupported
}

func (ns *Link) PID() int {
	return 0
}

func (ns *Link) MTU() uint16 {
	return 0
}

func (ns *Link) RunInNamespace(ctx context.Context, command string, prep func(*exec.Cmd) error) (*exec.Cmd, error) {
	return nil, errors.ErrUnsupported
}

func RunShim(fd int, tunif string, mtu uint16, addr string, domain string, dnsServer string) error {
	return errors.ErrUnsupported
}
func (ns *Link) Done() <-chan struct{} { return nil }
