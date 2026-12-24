package backend_dtls

import (
	"context"
	"github.com/ghjm/connectopus/pkg/backends/channel_runner"
	"github.com/ghjm/connectopus/pkg/proto"
	"github.com/ghjm/golib/pkg/makecert"
	"github.com/pion/dtls/v3"
	"go.uber.org/goleak"
	"net"
	"strconv"
	"sync/atomic"
	"testing"
	"time"
)

type stallingPacketConn struct {
	*net.UDPConn
	writes atomic.Int32
}

func (c *stallingPacketConn) WriteTo(b []byte, addr net.Addr) (int, error) {
	if c.writes.Add(1) > 1 {
		return len(b), nil
	}
	return c.UDPConn.WriteTo(b, addr)
}

func TestBackendDtlsPSK(t *testing.T) {
	defer goleak.VerifyNone(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	n1 := channel_runner.NewChannelRunner()
	n2 := channel_runner.NewChannelRunner()
	l := Listener{
		PSK: "test-psk",
	}
	addr, err := l.Run(ctx, n1)
	if err != nil {
		t.Fatalf("listener backend error %s", err)
	}
	var portStr string
	_, portStr, err = net.SplitHostPort(addr.String())
	if err != nil {
		t.Fatalf("error splitting host:port: %s", err)
	}
	var port int
	port, err = strconv.Atoi(portStr)
	if err != nil {
		t.Fatalf("error converting port to integer: %s", err)
	}
	d := Dialer{
		DestAddr: proto.ParseIP("127.0.0.1"),
		// #nosec G115
		DestPort: uint16(port),
		PSK:      "test-psk",
	}
	err = d.Run(ctx, n2)
	if err != nil {
		t.Fatalf("dialer backend error %s", err)
	}
	go func() {
		select {
		case <-ctx.Done():
		case n1.WriteChan() <- []byte("hello"):
		}
	}()
	var data []byte
	select {
	case <-ctx.Done():
	case data = <-n2.ReadChan():
	}
	if string(data) != "hello" && ctx.Err() == nil {
		t.Fatalf("incorrect data received")
	}
}

func TestBackendDtlsStalledHandshakeDoesNotBlockOthers(t *testing.T) {
	defer goleak.VerifyNone(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	n1 := channel_runner.NewChannelRunner()
	n2 := channel_runner.NewChannelRunner()
	l := Listener{
		ListenAddr: proto.ParseIP("127.0.0.1"),
		PSK:        "test-psk",
	}
	addr, err := l.Run(ctx, n1)
	if err != nil {
		t.Fatal(err)
	}
	stallUDP, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.ParseIP("127.0.0.1"), Port: 0})
	if err != nil {
		t.Fatal(err)
	}
	stallPC := &stallingPacketConn{UDPConn: stallUDP}
	d := Dialer{PSK: "test-psk"}
	stallConn, err := dtls.ClientWithOptions(stallPC, addr, d.options()...)
	if err != nil {
		t.Fatal(err)
	}
	stallDone := make(chan struct{})
	go func() {
		defer close(stallDone)
		hctx, hcancel := context.WithTimeout(ctx, 5*time.Second)
		defer hcancel()
		_ = stallConn.HandshakeContext(hctx)
	}()
	defer func() {
		_ = stallConn.Close()
		_ = stallPC.Close()
		<-stallDone
	}()
	time.Sleep(200 * time.Millisecond)

	var portStr string
	_, portStr, err = net.SplitHostPort(addr.String())
	if err != nil {
		t.Fatal(err)
	}
	var port int
	port, err = strconv.Atoi(portStr)
	if err != nil {
		t.Fatal(err)
	}
	validDialer := Dialer{
		DestAddr: proto.ParseIP("127.0.0.1"),
		DestPort: uint16(port),
		PSK:      "test-psk",
	}
	if err = validDialer.Run(ctx, n2); err != nil {
		t.Fatal(err)
	}
	go func() {
		select {
		case <-ctx.Done():
		case n1.WriteChan() <- []byte("hello"):
		}
	}()
	select {
	case data := <-n2.ReadChan():
		if string(data) != "hello" {
			t.Fatalf("incorrect data received: %q", data)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("valid peer blocked behind stalled DTLS handshake")
	}
}

func TestBackendDtlsCerts(t *testing.T) {
	defer goleak.VerifyNone(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer func() {
		cancel()
		time.Sleep(250 * time.Millisecond)
	}()

	ca, err := makecert.MakeCA("Test", 1024, 1)
	if err != nil {
		t.Fatal(err)
	}
	var cert *makecert.Cert
	cert, err = ca.MakeCert("Test", 1024, 1, []net.IP{net.ParseIP("127.0.0.1")}, nil)
	if err != nil {
		t.Fatal(err)
	}

	n1 := channel_runner.NewChannelRunner()
	n2 := channel_runner.NewChannelRunner()
	l := Listener{
		RequireClientCert: true,
		ClientCAs:         ca.Pool,
		Certificate:       cert.TLSCert,
	}
	addr, err := l.Run(ctx, n1)
	if err != nil {
		t.Fatalf("listener backend error %s", err)
	}
	var portStr string
	_, portStr, err = net.SplitHostPort(addr.String())
	if err != nil {
		t.Fatalf("error splitting host:port: %s", err)
	}
	var port int
	port, err = strconv.Atoi(portStr)
	if err != nil {
		t.Fatalf("error converting port to integer: %s", err)
	}
	d := Dialer{
		DestAddr: proto.ParseIP("127.0.0.1"),
		// #nosec G115
		DestPort:   uint16(port),
		RootCAs:    ca.Pool,
		ClientCert: &cert.TLSCert,
	}
	err = d.Run(ctx, n2)
	if err != nil {
		t.Fatalf("dialer backend error %s", err)
	}
	go func() {
		select {
		case <-ctx.Done():
		case n1.WriteChan() <- []byte("hello"):
		}
	}()
	var data []byte
	select {
	case <-ctx.Done():
	case data = <-n2.ReadChan():
	}
	if string(data) != "hello" && ctx.Err() == nil {
		t.Fatalf("incorrect data received")
	}
}
