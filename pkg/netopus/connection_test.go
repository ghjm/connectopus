package netopus

import (
	"bytes"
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

type rejectWriteConn struct {
	backends.BackendConnection
	reject []byte
}

func (c *rejectWriteConn) WriteMessage(data []byte) error {
	if bytes.Equal(data, c.reject) {
		return backends.ErrExceedsMTU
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

func TestRoutingOOBStaysOnOwningSession(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), time.Second)
	defer cancel()
	n := &netopus{}
	peer := proto.ParseIP("fd00::2")
	owner := &protoSession{n: n, ctx: ctx, writeChan: make(chan writeRequest)}
	replacement := &protoSession{n: n, ctx: ctx, writeChan: make(chan writeRequest)}
	n.sessionInfo.Set(sessInfo{peer: replacement})

	done := make(chan error, 1)
	go func() {
		done <- owner.sendRoutingOOB(&proto.OOBMessage{DestAddr: peer})
	}()
	select {
	case req := <-owner.writeChan:
		req.result <- nil
	case <-replacement.writeChan:
		t.Fatal("routing OOB packet went to the replacement session")
	case err := <-done:
		t.Fatalf("send returned before writing: %v", err)
	}
	if err := <-done; err != nil {
		t.Fatal(err)
	}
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

func TestMTUErrorDoesNotCancelSession(t *testing.T) {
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
	reject := []byte("too-large")
	wrapped := &rejectWriteConn{BackendConnection: c1, reject: reject}
	go n1.RunProtocol(ctx, 1.0, wrapped)
	go n2.RunProtocol(ctx, 1.0, c2)
	var sess *protoSession
	waitForCondition(t, 4*time.Second, "session to connect", func() bool {
		var ok bool
		sess, ok = sessionConnected(n1, proto.ParseIP("FD00::2"))
		return ok
	})
	if err = sess.sendSync(ctx, reject); !errors.Is(err, backends.ErrExceedsMTU) {
		t.Fatalf("expected MTU error, got %v", err)
	}
	time.Sleep(100 * time.Millisecond)
	connectedSess, connected := sessionConnected(n1, proto.ParseIP("FD00::2"))
	if !connected || connectedSess != sess {
		t.Fatal("session was canceled after MTU error")
	}
	if err = sess.sendSync(ctx, []byte("still-alive")); err != nil {
		t.Fatalf("write after MTU error failed: %v", err)
	}
}

func TestSupersededActivationRejected(t *testing.T) {
	n := &netopus{
		peers:       syncro.NewVar(make(map[proto.IP]*peerInfo)),
		sessionInfo: syncro.NewVar(make(sessInfo)),
	}
	remote := proto.ParseIP("FD00::2")
	lowPriority := sessionPriority{epochLow: 1, nonceLow: "a"}
	highPriority := sessionPriority{epochLow: 2, nonceLow: "b"}
	newFake := func(priority sessionPriority) *protoSession {
		p := &protoSession{n: n, priority: priority, identified: true}
		p.remoteAddr.Set(remote)
		return p
	}
	pLow := newFake(lowPriority)
	pHigh := newFake(highPriority)
	n.registerSession(pLow)
	n.registerSession(pHigh)
	if old, changed := n.activateSession(pLow); changed || old != nil {
		t.Fatal("lower-priority activation should have been rejected")
	}
	if active, _ := activeSessionOf(n, remote); active != pHigh {
		t.Fatal("higher-priority session is not active")
	}
	if promoted := n.unregisterSession(pHigh); promoted != pLow {
		t.Fatal("lower-priority session was not promoted after active removal")
	}
}

func TestStartupDeadlines(t *testing.T) {
	n := &netopus{addr: proto.ParseIP("FD00::1")}
	ctx1, cancel1 := context.WithCancel(context.Background())
	p1 := &protoSession{
		n: n, ctx: ctx1, cancel: cancel1, identified: false,
		startTime: time.Now().Add(-initDeadline - time.Second),
	}
	p1.onTick()
	select {
	case <-ctx1.Done():
	default:
		t.Fatal("init deadline did not cancel session")
	}

	ctx2, cancel2 := context.WithCancel(context.Background())
	p2 := &protoSession{
		n: n, ctx: ctx2, cancel: cancel2, identified: true, active: true,
		startTime:    time.Now().Add(-initDeadline - time.Second),
		activeStart:  time.Now().Add(-oobStartupDeadline - time.Second),
		lastActivity: time.Now(),
	}
	p2.remoteAddr.Set(proto.ParseIP("FD00::2"))
	p2.connectionState.Set(connectionStateInit)
	p2.onTick()
	select {
	case <-ctx2.Done():
	default:
		t.Fatal("OOB startup deadline did not cancel session")
	}
}

func TestOOBPacketConnPublicationGeneration(t *testing.T) {
	ctx := context.Background()
	p := &protoSession{
		activeGen: 2,
		activeCtx: ctx,
	}
	pcOld := &OOBPacketConn{}
	reply := make(chan bool, 1)
	p.handleEvent(sessionEvent{kind: evtSetOOBPacketConn, gen: 1, pc: pcOld, reply: reply})
	if <-reply {
		t.Fatal("old generation packet conn was published")
	}
	if p.oobRoutePacketConn.Get() != nil {
		t.Fatal("old generation changed packet conn")
	}
	pcNew := &OOBPacketConn{}
	reply = make(chan bool, 1)
	p.handleEvent(sessionEvent{kind: evtSetOOBPacketConn, gen: 2, pc: pcNew, reply: reply})
	if !<-reply || p.oobRoutePacketConn.Get() != pcNew {
		t.Fatal("current generation packet conn was not published")
	}
	reply = make(chan bool, 1)
	p.handleEvent(sessionEvent{kind: evtClearOOBPacketConn, gen: 1, pc: pcNew, reply: reply})
	<-reply
	if p.oobRoutePacketConn.Get() != pcNew {
		t.Fatal("old generation cleared current packet conn")
	}
	reply = make(chan bool, 1)
	p.handleEvent(sessionEvent{kind: evtClearOOBPacketConn, gen: 2, pc: pcNew, reply: reply})
	<-reply
	if p.oobRoutePacketConn.Get() != nil {
		t.Fatal("current generation packet conn was not cleared")
	}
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
