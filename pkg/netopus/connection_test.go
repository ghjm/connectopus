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
	"testing/synctest"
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

func (c *testBackendConn) MTU() uint16 {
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
	if proto.Message(data).Type() == proto.MessageTypeRouteOOB {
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

func activeSessionOf(n *Node, peer proto.IP) (active *protoSession, count int) {
	n.peers.WorkWithReadOnly(func(peers map[proto.IP]*peerInfo) {
		pi := peers[peer]
		if pi != nil {
			active = pi.active
			count = len(pi.sessions)
		}
	})
	return
}

func sessionConnected(n *Node, peer proto.IP) (*protoSession, bool) {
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
	n := &Node{}
	peer := proto.ParseIP("fd00::2")
	owner := &protoSession{n: n, ctx: ctx, controlWrites: make(chan writeRequest)}
	replacement := &protoSession{n: n, ctx: ctx, controlWrites: make(chan writeRequest)}
	n.sessionInfo.Set(sessInfo{peer: replacement})

	done := make(chan error, 1)
	go func() {
		done <- owner.sendRoutingOOB(ctx, &proto.OOBMessage{DestAddr: peer})
	}()
	select {
	case req := <-owner.controlWrites:
		req.result <- nil
	case <-replacement.controlWrites:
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
	n1, err := New(ctx, proto.ParseIP("FD00::1"), "n1", Options{MTU: 1400})
	if err != nil {
		t.Fatal(err)
	}
	n2, err := New(ctx, proto.ParseIP("FD00::2"), "n2", Options{MTU: 1400})
	if err != nil {
		t.Fatal(err)
	}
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
	n1, err := New(ctx, proto.ParseIP("FD00::1"), "n1", Options{MTU: 1400})
	if err != nil {
		t.Fatal(err)
	}
	n2, err := New(ctx, proto.ParseIP("FD00::2"), "n2", Options{MTU: 1400})
	if err != nil {
		t.Fatal(err)
	}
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
	n1, err := New(ctx, proto.ParseIP("FD00::1"), "n1", Options{MTU: 1400})
	if err != nil {
		t.Fatal(err)
	}
	n2, err := New(ctx, proto.ParseIP("FD00::2"), "n2", Options{MTU: 1400})
	if err != nil {
		t.Fatal(err)
	}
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
	n1, err := New(ctx, proto.ParseIP("FD00::1"), "n1", Options{MTU: 1400})
	if err != nil {
		t.Fatal(err)
	}
	n2, err := New(ctx, proto.ParseIP("FD00::2"), "n2", Options{MTU: 1400})
	if err != nil {
		t.Fatal(err)
	}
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
	if err = sess.sendControlSync(ctx, reject); !errors.Is(err, backends.ErrExceedsMTU) {
		t.Fatalf("expected MTU error, got %v", err)
	}
	time.Sleep(100 * time.Millisecond)
	connectedSess, connected := sessionConnected(n1, proto.ParseIP("FD00::2"))
	if !connected || connectedSess != sess {
		t.Fatal("session was canceled after MTU error")
	}
	if err = sess.sendControlSync(ctx, []byte("still-alive")); err != nil {
		t.Fatalf("write after MTU error failed: %v", err)
	}
}

func TestSupersededActivationRejected(t *testing.T) {
	n := &Node{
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
	n := &Node{addr: proto.ParseIP("FD00::1")}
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
	pcOld := &oobPacketConn{}
	reply := make(chan bool, 1)
	p.handleEvent(sessionEvent{kind: evtSetOOBPacketConn, gen: 1, pc: pcOld, reply: reply})
	if <-reply {
		t.Fatal("old generation packet conn was published")
	}
	if p.oobRoutePacketConn.Get() != nil {
		t.Fatal("old generation changed packet conn")
	}
	pcNew := &oobPacketConn{}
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
	n, err := New(ctx, proto.ParseIP("FD00::1"), "n1", Options{MTU: 1400})
	if err != nil {
		t.Fatal(err)
	}
	pc1, err := n.NewOOBPacketConn(ctx, 1234)
	if err != nil {
		t.Fatal(err)
	}
	if err = pc1.Close(); err != nil {
		t.Fatal(err)
	}
	pc2, err := n.NewOOBPacketConn(ctx, 1234)
	if err != nil {
		t.Fatal(err)
	}
	if err = pc1.Close(); err != nil {
		t.Fatal(err)
	}
	portConn, ok := n.oobPorts.Get(1234)
	if !ok || portConn != pc2 {
		t.Fatal("old connection close removed reused port")
	}
	pc3 := newPacketConn(ctx, nil, n.IP(), 0)
	done := make(chan struct{})
	go func() {
		for i := 0; i < inboundChanSize+10; i++ {
			err := pc3.deliverOOBMessage(&proto.OOBMessage{})
			if i >= inboundChanSize && !errors.Is(err, ErrBusy) {
				t.Errorf("expected ErrBusy after buffer fill, got %v", err)
			}
		}
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("deliverOOBMessage blocked")
	}
}

func TestControlPriority(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		conn, peer := newTestBackendPair()
		defer func() { cancel(); _ = conn.Close() }()
		p := &protoSession{ctx: ctx, cancel: cancel, conn: conn, dataWrites: make(chan writeRequest, 2), controlWrites: make(chan writeRequest, controlQueueSize)}
		for i := range 2 {
			if err := p.sendData([]byte{0x60, byte(i)}); err != nil {
				t.Fatal(err)
			}
		}
		if err := p.sendData([]byte{0x60}); !errors.Is(err, errWriteQueueFull) {
			t.Fatalf("expected full data queue, got %v", err)
		}
		done := make(chan error, 1)
		go func() {
			done <- p.sendRoutingOOB(ctx, &proto.OOBMessage{SourceAddr: proto.ParseIP("fd00::1"), DestAddr: proto.ParseIP("fd00::2")})
		}()
		synctest.Wait()
		for range maxControlBurst {
			p.sendKeepalive()
		}
		go p.writeLoop()
		read := func(want proto.MessageType) []byte {
			t.Helper()
			data, err := peer.ReadMessage()
			if err != nil || proto.Message(data).Type() != want {
				t.Fatalf("expected %v, got %x, %v", want, data, err)
			}
			return data
		}
		read(proto.MessageTypeRouteOOB)
		if err := <-done; err != nil {
			t.Fatal(err)
		}
		for range maxControlBurst - 1 {
			read(proto.MessageTypeKeepalive)
		}
		if read(proto.MessageTypeData)[1] != 0 {
			t.Fatal("data reordered")
		}
		read(proto.MessageTypeKeepalive)
		if read(proto.MessageTypeData)[1] != 1 {
			t.Fatal("data reordered")
		}
	})
}

func TestSlowExternalRouteDoesNotBlockControl(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		active, stop := context.WithCancel(ctx)
		defer stop()
		n := &Node{addr: proto.ParseIP("fd00::1")}
		dest := proto.ParseIP("fd00::2")
		block := make(chan struct{})
		delivered := 0
		n.externalRoutes.Set("slow", externalRouteInfo{dest: proto.NewHostOnlySubnet(dest), outgoingPacketFunc: func([]byte) error {
			delivered++
			<-block
			return nil
		}})
		p := &protoSession{n: n, active: true, activeCtx: active, ctx: ctx, packets: make(chan inboundPacket, 1), controlWrites: make(chan writeRequest, 1)}
		p.connectionState.Set(connectionStateConnected)
		pc := newPacketConn(ctx, nil, n.addr, 0)
		p.oobRoutePacketConn.Set(pc)
		go p.packetLoop()
		packet := make(proto.Message, 40)
		packet[0], packet[7] = 0x60, 64
		copy(packet[24:], dest)
		p.handleMessage(packet)
		synctest.Wait()
		if delivered != 1 {
			t.Fatal("external route never ran")
		}
		p.handleMessage(packet)
		p.handleMessage(packet)
		routing, err := (&proto.RouteOOBMessage{SourceAddr: dest, DestAddr: n.addr, Data: []byte("update")}).Marshal()
		if err != nil {
			t.Fatal(err)
		}
		p.handleMessage(routing)
		if got := <-pc.inboundChan; string(got.Data) != "update" {
			t.Fatal("routing message lost")
		}
		stop()
		close(block)
		synctest.Wait()
		if delivered != 1 {
			t.Fatal("delivered stale packet after deactivation")
		}
	})
}

func TestRoutingUpdateDuringPacketBacklog(t *testing.T) {
	defer goleak.VerifyNone(t)
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	sender, err := New(ctx, proto.ParseIP("fd00::1"), "sender", Options{})
	if err != nil {
		t.Fatal(err)
	}
	receiver, err := New(ctx, proto.ParseIP("fd00::2"), "receiver", Options{})
	if err != nil {
		t.Fatal(err)
	}
	dest := proto.ParseIP("fd00::3")
	receiver.AddExternalRoute(proto.ExternalRoute{
		Name: "blocked", Subnet: proto.NewHostOnlySubnet(dest),
		SendPacket: func([]byte) error { <-ctx.Done(); return ctx.Err() },
	})
	if err := backend_pair.RunPair(ctx, sender, receiver, 1500); err != nil {
		t.Fatal(err)
	}
	waitForCondition(t, 4*time.Second, "external route", func() bool {
		hop, err := sender.router.NextHop(dest)
		return err == nil && hop == receiver.IP()
	})
	session, ok := sessionConnected(receiver, sender.IP())
	if !ok {
		t.Fatal("receiver disconnected")
	}
	waitForCondition(t, time.Second, "full inbound queue", func() bool {
		for range dataQueueSize {
			packet := make([]byte, 40)
			packet[0], packet[7] = 0x60, 64
			copy(packet[8:24], sender.IP())
			copy(packet[24:], dest)
			if err := sender.SendPacket(packet); err != nil {
				t.Fatal(err)
			}
		}
		return len(session.packets) == cap(session.packets)
	})
	advertised := proto.ParseIP("fd00::4")
	sender.AddExternalName("advertised", advertised)
	waitForCondition(t, 3*time.Second, "routing update despite blocked receiver", func() bool {
		return receiver.LookupIP("advertised") == advertised
	})
}
