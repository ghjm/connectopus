package netopus

import (
	"context"
	"fmt"
	"net"

	"github.com/ghjm/connectopus/pkg/netstack"
	"github.com/ghjm/connectopus/pkg/proto"
	"gvisor.dev/gvisor/pkg/tcpip/header"
)

func (n *netopus) RoutingCosts() proto.RoutingCosts { return n.router.Costs() }

// Proxy traffic shares routes, but never enters the ordinary stack or external routes.
func (n *netopus) NewProxyStack(ctx context.Context) (netstack.UserStack, error) {
	if n.mtu <= header.IPv6MinimumMTU {
		return nil, fmt.Errorf("MTU too small for proxy packets")
	}
	// A transit link may have a smaller MTU than either endpoint.
	stack, err := netstack.NewStackChannel(ctx, net.IP(n.addr), header.IPv6MinimumMTU)
	if err != nil {
		return nil, err
	}
	packets := stack.SubscribePackets()
	n.proxyStack.Set(stack)
	go func() {
		defer n.proxyStack.WorkWith(func(current *netstack.NetStack) {
			if *current == stack {
				*current = nil
			}
		})
		for {
			select {
			case <-ctx.Done():
				return
			case packet, ok := <-packets:
				if !ok {
					return
				}
				_ = n.sendProxyPacket(packet)
			}
		}
	}()
	return stack, nil
}

func (n *netopus) sendProxyPacket(packet []byte) error {
	if len(packet) < header.IPv6MinimumSize || packet[0]>>4 != 6 {
		return fmt.Errorf("invalid proxy packet")
	}
	ip := header.IPv6(packet)
	addr := ip.DestinationAddress()
	dest := proto.IP(addr.AsSlice())
	if dest == n.addr {
		if s := n.proxyStack.Get(); s != nil {
			return s.SendPacket(packet)
		}
		return nil
	}
	if ip.HopLimit() <= 1 {
		return fmt.Errorf("proxy hop limit exceeded")
	}
	hop, err := n.router.NextHop(dest)
	if err != nil {
		return err
	}
	var session *protoSession
	n.sessionInfo.WorkWithReadOnly(func(s sessInfo) { session = s[hop] })
	if session == nil {
		return fmt.Errorf("no proxy route to %s", dest)
	}
	wire := make([]byte, 1+len(packet))
	wire[0] = byte(proto.MsgTypeProxy)
	copy(wire[1:], packet)
	header.IPv6(wire[1:]).SetHopLimit(ip.HopLimit() - 1)
	return session.sendAsync(wire)
}
