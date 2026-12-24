//go:build !windows

package connectopus

import (
	"context"
	"io"
	"net"
	"path/filepath"
	"testing"
	"time"

	"github.com/ghjm/connectopus/pkg/config"
	"github.com/ghjm/connectopus/pkg/netopus"
	"github.com/ghjm/connectopus/pkg/proto"
	"github.com/ghjm/connectopus/pkg/proxies"
	"github.com/ghjm/golib/pkg/reconciler"
	"go.uber.org/goleak"
)

func TestProxyReconcile(t *testing.T) {
	defer goleak.VerifyNone(t, goleak.IgnoreCurrent())
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	addr := proto.ParseIP("fd01::1")
	n, err := netopus.New(ctx, addr, "local", netopus.Options{})
	if err != nil {
		t.Fatal(err)
	}
	root := reconciler.NewRootRunningItem(ctx, "local")
	manager := proxies.New(ctx, n, func() *config.Config { nc, _ := getNodeConfig(root.Config()); return nc.Config })
	apply := func(entries ...config.Proxy) {
		t.Helper()
		nc := nodeConfig{nodeName: "local", Config: &config.Config{Nodes: map[string]config.Node{"local": {IP: addr, Proxies: entries}}}}
		component := nodeComponent(nc)
		component.StartFn = func(ctx context.Context, _ *reconciler.RunningItem, done func()) (*nodeInstance, error) {
			context.AfterFunc(ctx, done)
			return &nodeInstance{n: n, proxies: manager}, nil
		}
		children := component.ChildrenFn
		component.ChildrenFn = func(c nodeConfig) map[string]reconciler.ConfigItem {
			result := children(c)
			delete(result, "cpctl")
			delete(result, "dns")
			return result
		}
		root.Reconcile(component)
		if err := root.Status(); err != nil {
			t.Fatal(err)
		}
	}
	listen := config.Proxy{Label: "echo", Role: "listen", Network: "unix", Address: filepath.Join(t.TempDir(), "echo.sock")}
	dial := config.Proxy{Label: "echo", Role: "dial", Network: "tcp"}
	apply(listen)
	if s := manager.Status(); len(s) != 1 || s[0].SelectedDialer != "" {
		t.Fatalf("expected unpaired listener: %+v", s)
	}
	connect := func() net.Conn {
		t.Helper()
		target, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = target.Close() }()
		dial.Address = target.Addr().String()
		apply(dial, listen)
		client, err := net.Dial("unix", listen.Address)
		if err != nil {
			t.Fatal(err)
		}
		_ = target.(*net.TCPListener).SetDeadline(time.Now().Add(3 * time.Second))
		server, err := target.Accept()
		if err != nil {
			t.Fatal(err)
		}
		go func() { _, _ = io.Copy(server, server); _ = server.Close() }()
		return client
	}
	echo := func(c net.Conn) {
		t.Helper()
		_ = c.SetDeadline(time.Now().Add(2 * time.Second))
		if _, err := c.Write([]byte("ping")); err != nil {
			t.Fatal(err)
		}
		var buf [4]byte
		if _, err := io.ReadFull(c, buf[:]); err != nil || string(buf[:]) != "ping" {
			t.Fatalf("echo: %q %v", buf, err)
		}
	}
	first := connect()
	echo(first)
	second := connect()
	echo(second)
	apply()
	echo(first)
	echo(second)
	for _, s := range manager.Status() {
		if !s.Draining {
			t.Fatalf("endpoint still registered: %+v", s)
		}
	}
	_ = first.Close()
	_ = second.Close()
	deadline := time.Now().Add(3 * time.Second)
	for len(manager.Status()) > 0 {
		if time.Now().After(deadline) {
			t.Fatalf("did not drain: %+v", manager.Status())
		}
		time.Sleep(time.Millisecond)
	}
}
