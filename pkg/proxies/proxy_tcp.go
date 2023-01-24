package proxies

import (
	"context"
	"fmt"
	"io"
	"net"
	"time"

	"github.com/ghjm/connectopus/pkg/proto"
	log "github.com/sirupsen/logrus"
)

const (
	accepted byte = iota
	unknownLabel
	dialFailed
)

func (m *Manager) forwardStream(e *endpoint, c net.Conn) {
	defer func() { _ = c.Close() }()
	if !m.acquire(e) {
		return
	}
	defer m.release(e)
	for _, peer := range m.candidates(e.Proxy) {
		remote, err := openStream(e.transport, peer.addr, e.Label)
		if err != nil {
			log.Debugf("proxy %s via %s: %v", e.Label, peer.name, err)
			continue
		}
		bridge(m.ctx, c, remote)
		return
	}
}

// The handshake is version, label length, label bytes, then a one-byte reply.
func openStream(t *transport, addr proto.IP, label string) (net.Conn, error) {
	ctx, cancel := context.WithTimeout(t.ctx, dialTimeout)
	defer cancel()
	c, err := t.DialContextTCP(ctx, net.IP(addr), proxyPort)
	if err != nil {
		return nil, err
	}
	deadline, _ := ctx.Deadline()
	err = c.SetDeadline(deadline)
	if err == nil {
		_, err = c.Write(append([]byte{version, byte(len(label))}, label...))
	}
	var reply [1]byte
	if err == nil {
		_, err = io.ReadFull(c, reply[:])
	}
	if err == nil && reply[0] != accepted {
		err = fmt.Errorf("proxy refused connection (code %d)", reply[0])
	}
	if err == nil {
		err = c.SetDeadline(time.Time{})
	}
	if err != nil {
		_ = c.Close()
		return nil, err
	}
	return c, nil
}

func (m *Manager) acceptStream(t *transport, c net.Conn) {
	defer func() { _ = c.Close() }()
	if err := c.SetDeadline(time.Now().Add(dialTimeout)); err != nil {
		return
	}
	var header [2]byte
	if _, err := io.ReadFull(c, header[:]); err != nil || header[0] != version {
		return
	}
	label := make([]byte, header[1])
	if _, err := io.ReadFull(c, label); err != nil {
		return
	}
	peer, ok := c.RemoteAddr().(*net.TCPAddr)
	if !ok {
		return
	}
	e := m.dialer(t, proto.IP(peer.IP), string(label), false)
	if e == nil {
		_, _ = c.Write([]byte{unknownLabel})
		return
	}
	defer m.release(e)
	ctx, cancel := context.WithTimeout(t.ctx, dialTimeout)
	dest, err := m.dial(ctx, e.Proxy)
	cancel()
	if err != nil {
		_, _ = c.Write([]byte{dialFailed})
		return
	}
	if _, err = c.Write([]byte{accepted}); err != nil || c.SetDeadline(time.Time{}) != nil {
		_ = dest.Close()
		return
	}
	bridge(m.ctx, c, dest)
}

// Propagate EOF independently so a peer can still send its response.
func bridge(ctx context.Context, a, b net.Conn) {
	closeBoth := func() { _ = a.Close(); _ = b.Close() }
	stop := context.AfterFunc(ctx, closeBoth)
	defer stop()
	defer closeBoth()
	copyHalf := func(dst, src net.Conn) {
		if _, err := io.Copy(dst, src); err == nil {
			if w, ok := dst.(interface{ CloseWrite() error }); ok && w.CloseWrite() == nil {
				return
			}
		}
		closeBoth()
	}
	done := make(chan struct{})
	go func() { copyHalf(a, b); close(done) }()
	copyHalf(b, a)
	<-done
}
