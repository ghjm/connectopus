package netopus

import (
	"context"
	"errors"
	"github.com/ghjm/connectopus/pkg/backends/backend_pair"
	"github.com/ghjm/connectopus/pkg/proto"
	"go.uber.org/goleak"
	"io"
	"net"
	"os"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"
)

func TestDirect(t *testing.T) {
	defer goleak.VerifyNone(t)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	var pc1, pc2 *oobPacketConn
	ip1 := func(_ context.Context, msg *proto.OOBMessage) error {
		if pc1 != nil {
			return pc1.deliverOOBMessage(msg)
		}
		return nil
	}
	ip2 := func(_ context.Context, msg *proto.OOBMessage) error {
		if pc2 != nil {
			return pc2.deliverOOBMessage(msg)
		}
		return nil
	}
	pc1 = newPacketConn(ctx, ip2, proto.ParseIP("FD00::1"), 1234)
	pc2 = newPacketConn(ctx, ip1, proto.ParseIP("FD00::2"), 1234)
	message := []byte("Hello, world!")
	wg := sync.WaitGroup{}
	wg.Add(4)
	writePacket := func(pc net.PacketConn, addr proto.IP) {
		defer wg.Done()
		n, err := pc.WriteTo(message, proto.OOBAddr{IP: addr, Port: 1234})
		if err != nil {
			t.Errorf("write error: %s", err)
			return
		}
		if n != len(message) {
			t.Errorf("whole message not sent")
			return
		}
	}
	go writePacket(pc1, proto.ParseIP("FD00::2"))
	go writePacket(pc2, proto.ParseIP("FD00::1"))
	readPacket := func(pc net.PacketConn, addr proto.IP) {
		defer wg.Done()
		buf := make([]byte, 256)
		n, raddr, err := pc.ReadFrom(buf)
		if err != nil {
			t.Errorf("read error: %s", err)
			return
		}
		if string(buf[:n]) != string(message) {
			t.Errorf("incorrect message received")
			return
		}
		if raddr.String() != net.JoinHostPort(addr.String(), "1234") {
			t.Errorf("message from wrong address")
			return
		}
	}
	go readPacket(pc1, proto.ParseIP("FD00::2"))
	go readPacket(pc2, proto.ParseIP("FD00::1"))
	wg.Wait()
}

func TestOOB(t *testing.T) {
	defer goleak.VerifyNone(t)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	n1, err := New(ctx, proto.ParseIP("FD00::1"), "test1", Options{MTU: 1400})
	if err != nil {
		t.Fatal(err)
	}
	var n2 *Node
	n2, err = New(ctx, proto.ParseIP("FD00::2"), "test2", Options{MTU: 1400})
	if err != nil {
		t.Fatal(err)
	}
	err = backend_pair.RunPair(ctx, n1, n2, 1500)
	if err != nil {
		t.Fatal(err)
	}
	wg := sync.WaitGroup{}
	wg.Add(2)
	for _, n := range []*Node{n1, n2} {
		go func(n *Node) {
			defer wg.Done()
			var remoteIP proto.Subnet
			if n.addr == proto.ParseIP("FD00::1") {
				remoteIP = proto.NewHostOnlySubnet(proto.ParseIP("FD00::2"))
			} else {
				remoteIP = proto.NewHostOnlySubnet(proto.ParseIP("FD00::1"))
			}
			updCh := n.SubscribeUpdates()
			defer n.UnsubscribeUpdates(updCh)
			for {
				select {
				case <-ctx.Done():
					return
				case upd := <-updCh:
					_, ok := upd[remoteIP]
					if ok {
						return
					}
				}
			}
		}(n)
	}
	wg.Wait()
	if ctx.Err() != nil {
		t.Errorf("context cancelled")
		return
	}

	message := []byte("Hello, world!")
	recvChan := make(chan struct{})

	// Test oobPacketConn
	oobPacketConnCtx, oobPacketConnCancel := context.WithCancel(ctx)
	defer oobPacketConnCancel()

	for _, ns := range [][]*Node{{n1, n2}, {n2, n1}} {
		nLocal := ns[0]
		nRemote := ns[1]

		// Test oobPacketConn
		var pcSender net.PacketConn
		pcSender, err = nLocal.NewOOBPacketConn(oobPacketConnCtx, 0)
		if err != nil {
			t.Fatal(err)
		}
		var pcReceiver net.PacketConn
		pcReceiver, err = nRemote.NewOOBPacketConn(oobPacketConnCtx, 1234)
		if err != nil {
			t.Fatal(err)
		}
		go func() {
			buf := make([]byte, 256)
			n, addr, err := pcReceiver.ReadFrom(buf)
			if err != nil {
				t.Error(err.Error())
				return
			}
			if addr != pcSender.LocalAddr() {
				t.Error("received message from wrong address")
				return
			}
			buf = buf[:n]
			if string(buf) != string(message) {
				t.Error("incorrect message received")
				return
			}
			recvChan <- struct{}{}
		}()
		go func() {
			for {
				n, err := pcSender.WriteTo(message, pcReceiver.LocalAddr())
				if oobPacketConnCtx.Err() != nil {
					return
				}
				if err != nil {
					t.Error(err.Error())
					return
				}
				if n != len(message) {
					t.Error("whole message not sent")
					return
				}
				t := time.NewTimer(100 * time.Millisecond)
				select {
				case <-oobPacketConnCtx.Done():
					t.Stop()
					return
				case <-t.C:
				}
			}
		}()
	}

	completed := 0
	for completed < 2 {
		select {
		case <-oobPacketConnCtx.Done():
			t.Error(oobPacketConnCtx.Err().Error())
			return
		case <-recvChan:
			completed++
		}
	}
	oobPacketConnCancel()

	// Test oobConn
	longMessage := []byte(strings.Repeat("Hello, world!\n", 1000))
	for _, ns := range [][]*Node{{n1, n2}, {n2, n1}} {
		nLocal := ns[0]
		nRemote := ns[1]
		// Test oobConn
		var li net.Listener
		li, err = nLocal.ListenOOB(ctx, 2345)
		if err != nil {
			t.Fatal(err)
		}
		go func() {
			c, err := li.Accept()
			if ctx.Err() != nil {
				return
			}
			if err != nil {
				t.Errorf("accept error: %s", err)
				return
			}
			var recvMessage []byte
			for {
				buf := make([]byte, 32768)
				n, err := c.Read(buf)
				if ctx.Err() != nil {
					return
				}
				if err != nil {
					t.Errorf("error reading message: %s", err)
					return
				}
				buf = buf[:n]
				recvMessage = append(recvMessage, buf...)
				if len(recvMessage) >= len(longMessage) {
					break
				}
			}
			if string(recvMessage) != string(longMessage) {
				t.Errorf("incorrect message received")
				return
			}
			err = c.Close()
			if ctx.Err() != nil {
				return
			}
			if err != nil {
				t.Errorf("error closing conn: %s", err)
				return
			}
			err = li.Close()
			if ctx.Err() != nil {
				return
			}
			if err != nil {
				t.Errorf("error closing listener: %s", err)
				return
			}
			recvChan <- struct{}{}
		}()
		go func() {
			c, err := nRemote.DialOOB(ctx, proto.OOBAddr{IP: nLocal.addr, Port: 2345})
			if err != nil {
				t.Error(err.Error())
				return
			}
			defer func() {
				time.Sleep(50 * time.Millisecond) // allow ACK to arrive
				err := c.Close()
				if ctx.Err() != nil {
					return
				}
				if err != nil {
					t.Error(err.Error())
					return
				}
			}()
			n, err := c.Write(longMessage)
			if ctx.Err() != nil {
				return
			}
			if err != nil {
				t.Errorf("error writing to conn: %s", err)
				return
			}
			if n != len(longMessage) {
				t.Error("whole message not sent")
				return
			}
		}()
	}

	completed = 0
	for completed < 2 {
		select {
		case <-ctx.Done():
			t.Error(ctx.Err().Error())
			return
		case <-recvChan:
			completed++
		}
	}
}

func TestPacketDeadlines(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx := t.Context()
		session := &protoSession{ctx: ctx, controlWrites: make(chan writeRequest)}
		pc := newPacketConn(ctx, session.sendRoutingOOB, proto.ParseIP("fd00::1"), 1)
		read, write := make(chan error, 1), make(chan error, 1)
		start := func() {
			go func() { _, _, err := pc.ReadFrom(make([]byte, 1)); read <- err }()
			go func() { _, err := pc.WriteTo([]byte{1}, pc.LocalAddr()); write <- err }()
			synctest.Wait()
		}
		timeout := func(err error) {
			t.Helper()
			var ne net.Error
			if !errors.Is(err, os.ErrDeadlineExceeded) || !errors.As(err, &ne) || !ne.Timeout() {
				t.Fatalf("expected timeout, got %v", err)
			}
		}
		start()
		if err := pc.SetDeadline(time.Now().Add(time.Second)); err != nil {
			t.Fatal(err)
		}
		if err := pc.SetReadDeadline(time.Now().Add(3 * time.Second)); err != nil {
			t.Fatal(err)
		}
		timeout(<-write)
		if err := pc.SetReadDeadline(time.Time{}); err != nil {
			t.Fatal(err)
		}
		time.Sleep(4 * time.Second)
		if len(read) != 0 {
			t.Fatal("cleared deadline fired")
		}
		if err := pc.SetDeadline(time.Now()); err != nil {
			t.Fatal(err)
		}
		timeout(<-read)
		_, err := pc.WriteTo(nil, pc.LocalAddr())
		timeout(err)
		if err := pc.SetDeadline(time.Time{}); err != nil {
			t.Fatal(err)
		}
		start()
		if err := pc.Close(); err != nil {
			t.Fatal(err)
		}
		for _, err := range []error{<-read, <-write} {
			if !errors.Is(err, net.ErrClosed) {
				t.Fatalf("expected closed, got %v", err)
			}
		}
	})
}

func TestPacketWriteCopiesData(t *testing.T) {
	n := &Node{addr: proto.ParseIP("fd00::1")}
	pc, err := n.NewOOBPacketConn(t.Context(), 1000)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = pc.Close() }()
	data := []byte("abc")
	if _, err := pc.WriteTo(data, pc.LocalAddr()); err != nil {
		t.Fatal(err)
	}
	data[0] = 'x'
	if _, _, err := pc.ReadFrom(data); err != nil || string(data) != "abc" {
		t.Fatalf("ReadFrom returned %q, %v", data, err)
	}
}

func TestOOBListenerDrain(t *testing.T) {
	defer goleak.VerifyNone(t)
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	n := &Node{addr: proto.ParseIP("fd00::1")}
	li, err := n.ListenOOB(ctx, 1234)
	if err != nil {
		t.Fatal(err)
	}
	client, err := n.DialOOB(ctx, proto.OOBAddr{IP: n.IP(), Port: 1234})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := client.Write([]byte("a")); err != nil {
		t.Fatal(err)
	}
	server, err := li.Accept()
	if err != nil {
		t.Fatal(err)
	}
	read := func(c net.Conn, want byte) {
		t.Helper()
		var buf [1]byte
		if _, err := io.ReadFull(c, buf[:]); err != nil || buf[0] != want {
			t.Fatalf("read %q, %v, want %q", buf, err, want)
		}
	}
	read(server, 'a')
	stopped := make(chan error, 1)
	go func() { _, err := li.Accept(); stopped <- err }()
	if err := li.Close(); err != nil {
		t.Fatal(err)
	}
	if err := <-stopped; !errors.Is(err, net.ErrClosed) {
		t.Fatalf("Accept after close: %v", err)
	}
	if _, err := client.Write([]byte("b")); err != nil {
		t.Fatal(err)
	}
	read(server, 'b')
	if _, err := server.Write([]byte("c")); err != nil {
		t.Fatal(err)
	}
	read(client, 'c')
	if err := server.Close(); err != nil {
		t.Fatal(err)
	}
	if _, ok := n.oobPorts.Get(1234); ok {
		t.Fatal("listener port still bound after drain")
	}
}
