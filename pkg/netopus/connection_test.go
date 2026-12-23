package netopus

import (
	"context"
	"errors"
	"fmt"
	"github.com/ghjm/connectopus/pkg/backends"
	"github.com/ghjm/connectopus/pkg/backends/backend_pair"
	"github.com/ghjm/connectopus/pkg/proto"
	"github.com/ghjm/golib/pkg/syncro"
	"go.uber.org/goleak"
	"sync"
	"testing"
	"time"
)

type testConnPair struct {
	done chan struct{}
	once sync.Once
}

func (p *testConnPair) close() {
	p.once.Do(func() {
		close(p.done)
	})
}

type testBackendConn struct {
	pair      *testConnPair
	readChan  chan []byte
	writeChan chan []byte
	isServer  bool
	readDL    syncro.Var[time.Time]
	writeDL   syncro.Var[time.Time]
}

func newTestBackendPair() (*testBackendConn, *testBackendConn) {
	pair := &testConnPair{done: make(chan struct{})}
	chan1to2 := make(chan []byte)
	chan2to1 := make(chan []byte)
	c1 := &testBackendConn{
		pair:      pair,
		readChan:  chan2to1,
		writeChan: chan1to2,
		isServer:  true,
	}
	c2 := &testBackendConn{
		pair:      pair,
		readChan:  chan1to2,
		writeChan: chan2to1,
		isServer:  false,
	}
	return c1, c2
}

func (c *testBackendConn) MTU() int {
	return 1500
}

func (c *testBackendConn) WriteMessage(data []byte) error {
	var timerChan <-chan time.Time
	if dl := c.writeDL.Get(); !dl.IsZero() {
		t := time.NewTimer(time.Until(dl))
		defer t.Stop()
		timerChan = t.C
	}
	select {
	case <-c.pair.done:
		return fmt.Errorf("connection closed")
	case <-timerChan:
		return errors.New("write deadline exceeded")
	case c.writeChan <- data:
		return nil
	}
}

func (c *testBackendConn) ReadMessage() ([]byte, error) {
	var timerChan <-chan time.Time
	if dl := c.readDL.Get(); !dl.IsZero() {
		t := time.NewTimer(time.Until(dl))
		defer t.Stop()
		timerChan = t.C
	}
	select {
	case <-c.pair.done:
		return nil, fmt.Errorf("connection closed")
	case <-timerChan:
		return nil, errors.New("read deadline exceeded")
	case data := <-c.readChan:
		return data, nil
	}
}

func (c *testBackendConn) Close() error {
	c.pair.close()
	return nil
}

func (c *testBackendConn) SetReadDeadline(t time.Time) error {
	c.readDL.Set(t)
	return nil
}

func (c *testBackendConn) SetWriteDeadline(t time.Time) error {
	c.writeDL.Set(t)
	return nil
}

func (c *testBackendConn) IsServer() bool {
	return c.isServer
}

type delayedWriteConn struct {
	backends.BackendConnection
	done    <-chan struct{}
	delay   time.Duration
	delayed bool
}

func (c *delayedWriteConn) WriteMessage(data []byte) error {
	if !c.delayed {
		c.delayed = true
		timer := time.NewTimer(c.delay)
		defer timer.Stop()
		select {
		case <-timer.C:
		case <-c.done:
			return context.Canceled
		}
	}
	return c.BackendConnection.WriteMessage(data)
}

type gatingReadConn struct {
	backends.BackendConnection
	gate chan struct{}
	done <-chan struct{}
}

func (c *gatingReadConn) ReadMessage() ([]byte, error) {
	data, err := c.BackendConnection.ReadMessage()
	if err != nil {
		return nil, err
	}
	if proto.Msg(data).Type() == proto.MsgTypeRouteOOB {
		select {
		case <-c.gate:
		case <-c.done:
			return nil, context.Canceled
		}
	}
	return data, nil
}

func waitForCondition(t *testing.T, timeout time.Duration, desc string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for %s", desc)
}

func activeSessionOf(n *netopus, peer proto.IP) (active *protoSession, count int) {
	n.peers.WorkWithReadOnly(func(peers map[proto.IP]*peerInfo) {
		pi := peers[peer]
		if pi != nil {
			active = pi.active
			count = len(pi.sessions)
		}
	})
	return
}

func sessionConnected(n *netopus, peer proto.IP) (*protoSession, bool) {
	var sess *protoSession
	n.sessionInfo.WorkWithReadOnly(func(si sessInfo) {
		sess = si[peer]
	})
	if sess == nil {
		return nil, false
	}
	return sess, sess.connectionState.Get() == connectionStateConnected
}

func TestDuplicateSessions(t *testing.T) {
	defer goleak.VerifyNone(t)
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	n1i, err := New(ctx, proto.ParseIP("FD00::1"), "n1", WithMTU(1400))
	if err != nil {
		t.Fatal(err)
	}
	n2i, err := New(ctx, proto.ParseIP("FD00::2"), "n2", WithMTU(1400))
	if err != nil {
		t.Fatal(err)
	}
	n1 := n1i.(*netopus)
	n2 := n2i.(*netopus)
	a1 := proto.ParseIP("FD00::1")
	a2 := proto.ParseIP("FD00::2")
	if err = backend_pair.RunPair(ctx, n1, n2, 1500); err != nil {
		t.Fatal(err)
	}
	if err = backend_pair.RunPair(ctx, n1, n2, 1500); err != nil {
		t.Fatal(err)
	}
	waitForCondition(t, 5*time.Second, "both nodes to have two candidates", func() bool {
		a, c1 := activeSessionOf(n1, a2)
		b, c2 := activeSessionOf(n2, a1)
		return a != nil && b != nil && c1 == 2 && c2 == 2 &&
			a.connectionState.Get() == connectionStateConnected &&
			b.connectionState.Get() == connectionStateConnected
	})
	s1, ok1 := sessionConnected(n1, a2)
	s2, ok2 := sessionConnected(n2, a1)
	if !ok1 || !ok2 {
		t.Fatal("active sessions are not connected")
	}
	if s1.priority != s2.priority {
		t.Fatalf("nodes selected different duplicate sessions: %v vs %v", s1.priority, s2.priority)
	}
	firstPriority := s1.priority
	time.Sleep(500 * time.Millisecond)
	s1b, _ := sessionConnected(n1, a2)
	s2b, _ := sessionConnected(n2, a1)
	if s1b == nil || s2b == nil || s1b.priority != firstPriority || s2b.priority != firstPriority {
		t.Fatal("active duplicate session flapped")
	}
	// Close the active backend connection and check that the parked session is promoted.
	if err = s1b.conn.Close(); err != nil {
		t.Fatal(err)
	}
	waitForCondition(t, 5*time.Second, "parked session to be promoted", func() bool {
		a, _ := activeSessionOf(n1, a2)
		b, _ := activeSessionOf(n2, a1)
		if a == nil || b == nil {
			return false
		}
		return a.priority != firstPriority && b.priority != firstPriority &&
			a.priority == b.priority &&
			a.connectionState.Get() == connectionStateConnected &&
			b.connectionState.Get() == connectionStateConnected
	})
}

func TestDelayedInitNotCancelledByKeepalive(t *testing.T) {
	defer goleak.VerifyNone(t)
	ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
	defer cancel()
	n1i, err := New(ctx, proto.ParseIP("FD00::1"), "n1", WithMTU(1400))
	if err != nil {
		t.Fatal(err)
	}
	n2i, err := New(ctx, proto.ParseIP("FD00::2"), "n2", WithMTU(1400))
	if err != nil {
		t.Fatal(err)
	}
	n1 := n1i.(*netopus)
	n2 := n2i.(*netopus)
	c1, c2 := newTestBackendPair()
	delayed := &delayedWriteConn{
		BackendConnection: c1,
		done:              ctx.Done(),
		delay:             1500 * time.Millisecond,
	}
	go n1.RunProtocol(ctx, 1.0, delayed)
	go n2.RunProtocol(ctx, 1.0, c2)
	waitForCondition(t, 5*time.Second, "delayed init session to connect", func() bool {
		_, ok1 := sessionConnected(n1, proto.ParseIP("FD00::2"))
		_, ok2 := sessionConnected(n2, proto.ParseIP("FD00::1"))
		return ok1 && ok2
	})
}

func TestOOBHandshakeRequiredBeforeConnected(t *testing.T) {
	defer goleak.VerifyNone(t)
	ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
	defer cancel()
	n1i, err := New(ctx, proto.ParseIP("FD00::1"), "n1", WithMTU(1400))
	if err != nil {
		t.Fatal(err)
	}
	n2i, err := New(ctx, proto.ParseIP("FD00::2"), "n2", WithMTU(1400))
	if err != nil {
		t.Fatal(err)
	}
	n1 := n1i.(*netopus)
	n2 := n2i.(*netopus)
	c1, c2 := newTestBackendPair()
	gate := make(chan struct{})
	gating := &gatingReadConn{
		BackendConnection: c1,
		gate:              gate,
		done:              ctx.Done(),
	}
	go n1.RunProtocol(ctx, 1.0, gating)
	go n2.RunProtocol(ctx, 1.0, c2)
	waitForCondition(t, 2*time.Second, "sessions to identify peers", func() bool {
		a, _ := activeSessionOf(n1, proto.ParseIP("FD00::2"))
		b, _ := activeSessionOf(n2, proto.ParseIP("FD00::1"))
		return a != nil && b != nil
	})
	time.Sleep(250 * time.Millisecond)
	if _, connected := sessionConnected(n1, proto.ParseIP("FD00::2")); connected {
		t.Fatal("session marked connected before OOB handshake completed")
	}
	if _, connected := sessionConnected(n2, proto.ParseIP("FD00::1")); connected {
		t.Fatal("session marked connected before OOB handshake completed")
	}
	close(gate)
	waitForCondition(t, 4*time.Second, "OOB handshake to complete after gate release", func() bool {
		_, ok1 := sessionConnected(n1, proto.ParseIP("FD00::2"))
		_, ok2 := sessionConnected(n2, proto.ParseIP("FD00::1"))
		return ok1 && ok2
	})
}

func TestOOBPacketConnClosePortIdentityAndIncomingNonblocking(t *testing.T) {
	defer goleak.VerifyNone(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	n, err := New(ctx, proto.ParseIP("FD00::1"), "n1", WithMTU(1400))
	if err != nil {
		t.Fatal(err)
	}
	pc1i, err := n.NewOOBPacketConn(ctx, 1234)
	if err != nil {
		t.Fatal(err)
	}
	pc1 := pc1i.(*OOBPacketConn)
	if err = pc1.Close(); err != nil {
		t.Fatal(err)
	}
	pc2i, err := n.NewOOBPacketConn(ctx, 1234)
	if err != nil {
		t.Fatal(err)
	}
	pc2 := pc2i.(*OOBPacketConn)
	if err = pc1.Close(); err != nil {
		t.Fatal(err)
	}
	portConn, ok := n.(*netopus).oobPorts.Get(1234)
	if !ok || portConn != pc2 {
		t.Fatal("old connection close removed reused port")
	}
	pc3, err := NewPacketConn(ctx, func(*proto.OOBMessage) error { return nil }, nil,
		proto.ParseIP("FD00::1"), 0)
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan struct{})
	go func() {
		for i := 0; i < inboundChanSize+10; i++ {
			err := pc3.IncomingPacket(&proto.OOBMessage{})
			if i >= inboundChanSize && !errors.Is(err, ErrBusy) {
				t.Errorf("expected ErrBusy after buffer fill, got %v", err)
			}
		}
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("IncomingPacket blocked")
	}
}
