package proxies

import (
	"math"
	"net"
	"testing"
	"testing/synctest"
	"time"

	"github.com/ghjm/connectopus/pkg/config"
	"github.com/ghjm/connectopus/pkg/proto"
)

type testNode struct {
	proto.Netopus
	costs proto.RoutingCosts
}

func (n testNode) Addr() proto.IP                   { return proto.ParseIP("fd00::1") }
func (n testNode) RoutingCosts() proto.RoutingCosts { return n.costs }

func TestCandidates(t *testing.T) {
	n := testNode{costs: proto.RoutingCosts{}}
	cfg := &config.Config{Nodes: make(map[string]config.Node)}
	m := New(t.Context(), n, func() *config.Config { return cfg })
	listen := config.Proxy{Label: "echo", Role: "listen", Network: "tcp"}
	node := func(addr, network string) config.Node {
		return config.Node{Address: proto.ParseIP(addr), Proxies: []config.Proxy{{Label: "echo", Role: "dial", Network: network}}}
	}
	cfg.Nodes["one"] = node("fd00::2", "unix")
	cfg.Nodes["two"] = node("fd00::3", "mesh-tcp")
	cfg.Nodes["udp"] = node("fd00::1", "udp")
	a, b := cfg.Nodes["one"].Address, cfg.Nodes["two"].Address
	n.costs[a] = math.MaxFloat32
	if c := m.candidates(listen); len(c) != 0 {
		t.Fatalf("unreachable: %v", c)
	}
	n.costs[a], n.costs[b] = 1, 1
	peers := m.candidates(listen)
	if len(peers) != 2 {
		t.Fatal(peers)
	}
	for range 50 {
		if m.candidates(listen)[0] != peers[0] {
			t.Fatal("unstable tie break")
		}
	}
	n.costs[peers[0].addr] = 2
	if m.candidates(listen)[0] != peers[1] {
		t.Fatal("did not follow new costs")
	}
	delete(n.costs, peers[1].addr)
	if c := m.candidates(listen); len(c) != 1 || c[0].addr != peers[0].addr {
		t.Fatal(c)
	}
	cfg.Nodes["local"] = node("fd00::1", "tcp")
	if m.candidates(listen)[0].name != "local" {
		t.Fatal("local dialer should win")
	}
}

func TestUDPExpiry(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		a, b := net.Pipe()
		defer func() { _ = b.Close() }()
		e := &endpoint{active: 1}
		f := &udpFlow{endpoint: e, conn: a}
		key := flowKey{id: 1}
		table := &flowTable{flows: map[flowKey]*udpFlow{key: f}}
		m := &Manager{endpoints: map[*endpoint]struct{}{e: {}}}
		go m.relayReplies(table, key, f, nil, nil)
		synctest.Wait()
		time.Sleep(59 * time.Second)
		if m.Status()[0].Active != 1 {
			t.Fatal("expired early")
		}
		time.Sleep(time.Second)
		synctest.Wait()
		if m.Status()[0].Active != 0 || len(table.flows) != 0 {
			t.Fatal("idle flow retained")
		}
	})
}
