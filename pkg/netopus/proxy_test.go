package netopus

import (
	"bytes"
	"context"
	"io"
	"net"
	"testing"
	"time"

	"github.com/ghjm/connectopus/pkg/config"
	"github.com/ghjm/connectopus/pkg/proto"
	"github.com/ghjm/connectopus/pkg/proxies"
	"go.uber.org/goleak"
)

func TestProxyTransit(t *testing.T) {
	defer goleak.VerifyNone(t, goleak.IgnoreCurrent())
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	mesh, err := MakeMesh(ctx, map[string]NodeSpec{
		"a": {proto.ParseIP("fd00::1"), []string{"b"}},
		"b": {proto.ParseIP("fd00::2"), []string{"a", "c"}},
		"c": {proto.ParseIP("fd00::3"), []string{"b"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	a, b, c := mesh["a"], mesh["b"], mesh["c"]
	target, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = target.Close() }()
	go func() {
		conn, err := target.Accept()
		if err != nil {
			return
		}
		defer func() { _ = conn.Close() }()
		request, err := io.ReadAll(conn)
		if err == nil {
			_, _ = conn.Write(append([]byte("reply:"), request...))
		}
	}()
	udp, err := net.ListenPacket("udp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = udp.Close() }()
	go func() {
		buf := make([]byte, 2048)
		for {
			n, peer, err := udp.ReadFrom(buf)
			if err != nil {
				return
			}
			_, _ = udp.WriteTo(buf[:n], peer)
		}
	}()
	// A local dialer wins on cost but cannot connect. Fall back across b.
	cfg := &config.Config{Nodes: map[string]config.Node{
		"a": {Address: a.addr, Proxies: []config.Proxy{
			{Label: "stream", Role: "listen", Network: "mesh-tcp", Address: "[fd00::1]:7769"},
			{Label: "stream", Role: "dial", Network: "mesh-tcp", Address: "[fd00::1]:7788"},
			{Label: "packet", Role: "listen", Network: "mesh-udp", Address: "[fd00::1]:7769"},
		}},
		"c": {Address: c.addr, Proxies: []config.Proxy{
			{Label: "stream", Role: "dial", Network: "tcp", Address: target.Addr().String()},
			{Label: "packet", Role: "dial", Network: "udp", Address: udp.LocalAddr().String()},
		}},
	}}
	managers := map[string]*proxies.Manager{}
	for _, name := range []string{"c", "a"} {
		m := proxies.New(ctx, mesh[name], func() *config.Config { return cfg })
		managers[name] = m
		for _, p := range cfg.Nodes[name].Proxies {
			if err := m.Start(ctx, p, func() {}, func(err error) { t.Errorf("listener: %v", err) }); err != nil {
				t.Fatal(err)
			}
		}
	}
	if b.proxyStack.Get() != nil {
		t.Fatal("transit node started a proxy stack")
	}
	timeout, stop := context.WithTimeout(ctx, time.Second)
	defer stop()
	if conn, err := b.DialContextTCP(timeout, net.IP(c.addr), 7769); err == nil {
		_ = conn.Close()
		t.Fatal("private port reachable on ordinary network")
	}
	conn, err := b.DialContextTCP(ctx, net.IP(a.addr), 7769)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = conn.Close() }()
	_ = conn.SetDeadline(time.Now().Add(4 * time.Second))
	request := bytes.Repeat([]byte("request"), 4096)
	if _, err = conn.Write(request); err != nil {
		t.Fatal(err)
	}
	if err = conn.(interface{ CloseWrite() error }).CloseWrite(); err != nil {
		t.Fatal(err)
	}
	reply, err := io.ReadAll(conn)
	if err != nil || !bytes.Equal(reply, append([]byte("reply:"), request...)) {
		t.Fatalf("stream reply length %d: %v", len(reply), err)
	}
	client, err := b.DialUDP(0, net.IP(a.addr), 7769)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = client.Close() }()
	_ = client.SetDeadline(time.Now().Add(3 * time.Second))
	for _, data := range []string{"first", "second"} {
		if _, err = client.Write([]byte(data)); err != nil {
			t.Fatal(err)
		}
		buf := make([]byte, 128)
		n, err := client.Read(buf)
		if err != nil || string(buf[:n]) != data {
			t.Fatalf("UDP reply %q: %v", buf[:n], err)
		}
	}
	if s := managers["a"].Status()[0]; s.SelectedDialer != "c" || s.Active != 1 {
		t.Fatalf("status %+v", s)
	}
}
