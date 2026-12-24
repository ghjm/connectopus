package netstack

import (
	"context"
	"fmt"
	"github.com/ghjm/connectopus/pkg/proto"
	"net"
)

// NetUserStack provides a UserStack that is a thin wrapper around the Go net library.  Used for testing.
type NetUserStack struct{}

func (nus *NetUserStack) DialTCP(addr proto.IP, port uint16) (net.Conn, error) {
	return nus.DialContextTCP(context.Background(), addr, port)
}

func (nus *NetUserStack) DialContextTCP(ctx context.Context, addr proto.IP, port uint16) (net.Conn, error) {
	var d net.Dialer
	return d.DialContext(ctx, "tcp", net.JoinHostPort(addr.String(), fmt.Sprint(port)))
}

func (nus *NetUserStack) ListenTCP(port uint16) (net.Listener, error) {
	return net.Listen("tcp", fmt.Sprintf(":%d", port))
}

func (nus *NetUserStack) DialUDP(lport uint16, addr proto.IP, rport uint16) (UDPConn, error) {
	var laddr *net.UDPAddr
	if lport != 0 {
		laddr = &net.UDPAddr{
			IP:   nil,
			Port: int(lport),
		}
	}
	if addr == "" {
		return net.ListenUDP("udp", laddr)
	}
	raddr := &net.UDPAddr{
		IP:   net.IP(addr),
		Port: int(rport),
	}
	return net.DialUDP("udp", laddr, raddr)
}
