//go:build !linux

package tun

import (
	"context"
	"errors"
	"github.com/ghjm/connectopus/pkg/proto"
	"github.com/ghjm/golib/pkg/chanreader"
	"github.com/songgao/water"
)

type Link struct {
	publisher *chanreader.Publisher
}

func SetupLink(deviceName string, tunAddr proto.IP, subnet proto.Subnet, mtu uint16, linkOpts Options) (*water.Interface, error) {
	return nil, errors.ErrUnsupported
}

func New(ctx context.Context, deviceName string, tunAddr proto.IP, subnet proto.Subnet, mtu uint16) (*Link, error) {
	return nil, errors.ErrUnsupported
}

func (l *Link) SendPacket(packet []byte) error {
	return errors.ErrUnsupported
}

func (l *Link) MTU() uint16 {
	return 1500
}
