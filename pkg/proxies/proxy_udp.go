package proxies

import (
	"bytes"
	"context"
	"encoding/binary"
	"net"
	"net/netip"
	"sync"
	"sync/atomic"
	"time"

	"github.com/ghjm/connectopus/pkg/proto"
)

const (
	udpIdle = 60 * time.Second
	// Version, label length and flow ID precede the label on every datagram.
	udpHeaderSize = 10
)

type flowKey struct {
	peer  netip.AddrPort
	label string
	id    uint64
}

type udpFlow struct {
	endpoint *endpoint
	conn     net.Conn
	header   []byte
}

type flowTable struct {
	sync.Mutex
	flows map[flowKey]*udpFlow
}

var nextFlow atomic.Uint64

// A nil listener denotes the private stack's well-known UDP port.
func (m *Manager) serveUDP(ctx context.Context, t *transport, listener *endpoint, socket net.PacketConn) error {
	table := &flowTable{flows: make(map[flowKey]*udpFlow)}
	stop := context.AfterFunc(ctx, func() { _ = socket.Close() })
	defer stop()
	defer func() {
		_ = socket.Close()
		table.Lock()
		defer table.Unlock()
		for _, f := range table.flows {
			_ = f.conn.Close()
		}
	}()
	buf := make([]byte, 65536)
	for {
		n, peer, err := socket.ReadFrom(buf)
		if err != nil {
			if ctx.Err() != nil {
				return nil
			}
			return err
		}
		key := flowKey{peer: peer.(*net.UDPAddr).AddrPort()}
		payload := buf[:n]
		var header []byte
		if listener == nil {
			if n < udpHeaderSize || buf[0] != version || n < udpHeaderSize+int(buf[1]) {
				continue
			}
			header = payload[:udpHeaderSize+int(buf[1])]
			key.id = binary.BigEndian.Uint64(header[2:udpHeaderSize])
			key.label = string(header[udpHeaderSize:])
			payload = payload[len(header):]
		}
		table.Lock()
		f := table.flows[key]
		table.Unlock()
		if f == nil {
			f = m.newFlow(ctx, t, listener, key, header)
			if f == nil {
				continue
			}
			table.Lock()
			table.flows[key] = f
			table.Unlock()
			go m.relayReplies(table, key, f, peer, socket)
		}
		if listener != nil {
			payload = append(bytes.Clone(f.header), payload...)
		}
		_ = f.conn.SetReadDeadline(time.Now().Add(udpIdle))
		if _, err := f.conn.Write(payload); err != nil {
			_ = f.conn.Close()
		}
	}
}

func (m *Manager) newFlow(ctx context.Context, t *transport, listener *endpoint, key flowKey, header []byte) *udpFlow {
	if listener == nil {
		e := m.dialer(t, proto.IP(key.peer.Addr().AsSlice()), key.label, true)
		if e == nil {
			return nil
		}
		ctx, cancel := context.WithTimeout(ctx, dialTimeout)
		defer cancel()
		c, err := m.dial(ctx, e.Proxy)
		if err != nil {
			m.release(e)
			return nil
		}
		return &udpFlow{e, c, bytes.Clone(header)}
	}
	if !m.acquire(listener) {
		return nil
	}
	for _, peer := range m.candidates(listener.Proxy) {
		c, err := t.DialUDP(0, net.IP(peer.addr), proxyPort)
		if err != nil {
			continue
		}
		h := binary.BigEndian.AppendUint64([]byte{version, byte(len(listener.Label))}, nextFlow.Add(1))
		return &udpFlow{listener, c, append(h, listener.Label...)}
	}
	m.release(listener)
	return nil
}

func (m *Manager) relayReplies(table *flowTable, key flowKey, f *udpFlow, peer net.Addr, socket net.PacketConn) {
	defer func() {
		table.Lock()
		delete(table.flows, key)
		table.Unlock()
		_ = f.conn.Close()
		m.release(f.endpoint)
	}()
	buf := make([]byte, 65536)
	for {
		_ = f.conn.SetReadDeadline(time.Now().Add(udpIdle))
		n, err := f.conn.Read(buf)
		if err != nil {
			return
		}
		payload := buf[:n]
		if f.endpoint.Role == "listen" {
			if !bytes.HasPrefix(payload, f.header) {
				continue
			}
			payload = payload[len(f.header):]
		} else {
			payload = append(bytes.Clone(f.header), payload...)
		}
		if _, err := socket.WriteTo(payload, peer); err != nil {
			return
		}
	}
}
