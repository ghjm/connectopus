// Package proxies pairs labeled endpoints over an isolated mesh stack.
package proxies

import (
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"fmt"
	"math"
	"net"
	"net/netip"
	"slices"
	"sync"
	"time"

	"github.com/ghjm/connectopus/pkg/config"
	"github.com/ghjm/connectopus/pkg/netstack"
	"github.com/ghjm/connectopus/pkg/proto"
	"github.com/ghjm/golib/pkg/acceptloop"
	log "github.com/sirupsen/logrus"
)

const (
	proxyPort   = 7769
	version     = 1
	dialTimeout = 5 * time.Second
)

type Node interface {
	netstack.UserStack
	IP() proto.IP
	RoutingCosts() proto.RoutingCosts
	NewProxyStack(context.Context) (netstack.UserStack, error)
}

type Manager struct {
	ctx       context.Context
	node      Node
	config    func() *config.Config
	mu        sync.Mutex
	endpoints map[*endpoint]struct{}
	transport *transport
}

type transport struct {
	netstack.UserStack
	ctx    context.Context
	cancel context.CancelFunc
}

type endpoint struct {
	config.Proxy
	transport *transport
	active    int
	draining  bool
}

type Status struct {
	config.Proxy
	SelectedDialer string
	Active         int
	Draining       bool
}

func New(ctx context.Context, node Node, current func() *config.Config) *Manager {
	return &Manager{ctx: ctx, node: node, config: current, endpoints: make(map[*endpoint]struct{})}
}

type candidate struct {
	name  string
	addr  proto.IP
	cost  float32
	score uint64
}

func (m *Manager) candidates(p config.Proxy) []candidate {
	var result []candidate
	cfg := m.config()
	if cfg == nil {
		return nil
	}
	costs := m.node.RoutingCosts()
	for name, node := range cfg.Nodes {
		cost, ok := costs[node.IP]
		if node.IP == m.node.IP() {
			cost = 0
		} else if !ok || cost >= math.MaxFloat32 {
			continue
		}
		for _, peer := range node.Proxies {
			if peer.Role != "dial" || peer.Label != p.Label || peer.Datagram() != p.Datagram() {
				continue
			}
			// Rendezvous hashing keeps ties stable across config order changes.
			hash := sha256.Sum256([]byte(string(m.node.IP()) + p.Label + string(node.IP)))
			result = append(result, candidate{name, node.IP, cost, binary.BigEndian.Uint64(hash[:])})
		}
	}
	slices.SortFunc(result, func(a, b candidate) int {
		return cmp.Or(cmp.Compare(a.cost, b.cost), cmp.Compare(b.score, a.score), cmp.Compare(a.name, b.name))
	})
	return result
}

func (m *Manager) Status() []Status {
	m.mu.Lock()
	result := make([]Status, 0, len(m.endpoints))
	for e := range m.endpoints {
		result = append(result, Status{Proxy: e.Proxy, Active: e.active, Draining: e.draining})
	}
	m.mu.Unlock()
	for i, s := range result {
		if s.Role == "listen" && !s.Draining {
			if c := m.candidates(s.Proxy); len(c) > 0 {
				result[i].SelectedDialer = c[0].name
			}
		}
	}
	slices.SortFunc(result, func(a, b Status) int {
		return cmp.Or(cmp.Compare(a.Label, b.Label), cmp.Compare(a.Role, b.Role), cmp.Compare(a.Address, b.Address))
	})
	return result
}

func (m *Manager) startTransport() (*transport, error) {
	ctx, cancel := context.WithCancel(m.ctx)
	stack, err := m.node.NewProxyStack(ctx)
	if err != nil {
		cancel()
		return nil, err
	}
	t := &transport{stack, ctx, cancel}
	li, err := stack.ListenTCP(proxyPort)
	if err != nil {
		cancel()
		return nil, err
	}
	udp, err := stack.DialUDP(proxyPort, "", 0)
	if err != nil {
		_ = li.Close()
		cancel()
		return nil, err
	}
	go func() {
		if err := acceptloop.Run(ctx, li, func(_ context.Context, c net.Conn) { m.acceptStream(t, c) }); err != nil {
			log.Errorf("proxy transport: %v", err)
		}
	}()
	go func() {
		if err := m.serveUDP(ctx, t, nil, udp); err != nil {
			log.Errorf("proxy datagrams: %v", err)
		}
	}()
	return t, nil
}

func (m *Manager) register(p config.Proxy) (*endpoint, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.transport == nil {
		t, err := m.startTransport()
		if err != nil {
			return nil, err
		}
		m.transport = t
	}
	e := &endpoint{Proxy: p, transport: m.transport}
	m.endpoints[e] = struct{}{}
	return e, nil
}

// Keep retired endpoints alive until their last flow releases the stack.
func (m *Manager) removeIdleLocked(e *endpoint) {
	if e.draining && e.active == 0 {
		delete(m.endpoints, e)
		if len(m.endpoints) == 0 {
			m.transport.cancel()
			m.transport = nil
		}
	}
}

func (m *Manager) retire(e *endpoint) {
	m.mu.Lock()
	defer m.mu.Unlock()
	e.draining = true
	m.removeIdleLocked(e)
}

func (m *Manager) release(e *endpoint) {
	m.mu.Lock()
	defer m.mu.Unlock()
	e.active--
	m.removeIdleLocked(e)
}

func (m *Manager) acquire(e *endpoint) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	if e.draining {
		return false
	}
	e.active++
	return true
}

func (m *Manager) hasListener(source proto.IP, label string, udp bool) bool {
	cfg := m.config()
	if cfg == nil {
		return false
	}
	for _, node := range cfg.Nodes {
		if node.IP != source {
			continue
		}
		for _, p := range node.Proxies {
			if p.Role == "listen" && p.Label == label && p.Datagram() == udp {
				return true
			}
		}
	}
	return false
}

func (m *Manager) dialer(t *transport, source proto.IP, label string, udp bool) *endpoint {
	if !m.hasListener(source, label, udp) {
		return nil
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	for e := range m.endpoints {
		if !e.draining && e.transport == t && e.Role == "dial" && e.Label == label && e.Datagram() == udp {
			e.active++
			return e
		}
	}
	return nil
}

// Start binds synchronously so the reconciler can retry failures.
func (m *Manager) Start(ctx context.Context, p config.Proxy, done func(), failed func(error)) error {
	e, err := m.register(p)
	if err != nil {
		return err
	}
	run, err := m.bind(ctx, e)
	if err != nil {
		m.retire(e)
		return err
	}
	go func() {
		err := run()
		m.retire(e)
		if err != nil && ctx.Err() == nil {
			failed(err)
		}
		done()
	}()
	return nil
}

func (m *Manager) bind(ctx context.Context, e *endpoint) (func() error, error) {
	if e.Role == "dial" {
		return func() error { <-ctx.Done(); return nil }, nil
	}
	if e.Datagram() {
		var conn net.PacketConn
		var err error
		if e.Network == "mesh-udp" {
			a, parseErr := netip.ParseAddrPort(e.Address)
			if parseErr != nil {
				return nil, parseErr
			}
			conn, err = m.node.DialUDP(a.Port(), "", 0)
		} else {
			conn, err = (&net.ListenConfig{}).ListenPacket(ctx, "udp", e.Address)
		}
		if err != nil {
			return nil, err
		}
		return func() error { return m.serveUDP(ctx, e.transport, e, conn) }, nil
	}
	var li net.Listener
	var err error
	if e.Network == "mesh-tcp" {
		a, parseErr := netip.ParseAddrPort(e.Address)
		if parseErr != nil {
			return nil, parseErr
		}
		li, err = m.node.ListenTCP(a.Port())
	} else {
		li, err = (&net.ListenConfig{}).Listen(ctx, e.Network, e.Address)
	}
	if err != nil {
		return nil, err
	}
	return func() error {
		return acceptloop.Run(ctx, li, func(_ context.Context, c net.Conn) { m.forwardStream(e, c) })
	}, nil
}

func (m *Manager) dial(ctx context.Context, p config.Proxy) (net.Conn, error) {
	switch p.Network {
	case "tcp", "udp", "unix":
		return (&net.Dialer{}).DialContext(ctx, p.Network, p.Address)
	case "mesh-tcp", "mesh-udp":
		addr, err := netip.ParseAddrPort(p.Address)
		if err != nil {
			return nil, err
		}
		if p.Datagram() {
			return m.node.DialUDP(0, proto.IP(addr.Addr().AsSlice()), addr.Port())
		}
		return m.node.DialContextTCP(ctx, proto.IP(addr.Addr().AsSlice()), addr.Port())
	}
	return nil, fmt.Errorf("unsupported proxy network %q", p.Network)
}
