package netopus

import (
	"context"
	"errors"
	"fmt"
	"github.com/ghjm/connectopus/pkg/proto"
	"github.com/xtaci/kcp-go"
	"math/rand"
	"net"
	"os"
	"sync"
	"time"
)

const (
	oobMTU          = 1200
	inboundChanSize = 256
)

type oobPacketConn struct {
	ctx       context.Context
	cancel    context.CancelFunc
	sendFunc  oobOutboundFunc
	closeFunc func()
	closeOnce sync.Once

	sourceAddr                  proto.IP
	sourcePort                  uint16
	readDeadline, writeDeadline packetDeadline
	inboundChan                 chan *proto.OOBMessage
}

type oobOutboundFunc func(ctx context.Context, message *proto.OOBMessage) error

var ErrPortInUse = fmt.Errorf("port in use")
var ErrBusy = fmt.Errorf("inbound queue full")

func (n *Node) NewOOBPacketConn(ctx context.Context, port uint16) (net.PacketConn, error) {
	var reterr error
	opc := newPacketConn(ctx, n.sendOOBMessage, n.addr, port)
	n.oobPorts.WorkWith(func(_m *map[uint16]*oobPacketConn) {
		m := *_m

		if port == 0 {
			for {
				//nolint:gosec // math/rand is ok here
				port = uint16(32768 + (rand.Int() % 32768))
				_, ok := m[port]
				if !ok {
					break
				}
			}
		}
		var ok bool
		_, ok = m[port]
		if ok {
			reterr = ErrPortInUse
			return
		}
		opc.sourcePort = port
		opc.closeFunc = func() {
			n.oobPorts.WorkWith(func(ports *map[uint16]*oobPacketConn) {
				if (*ports)[port] == opc {
					delete(*ports, port)
				}
			})
		}
		m[port] = opc
	})
	if reterr != nil {
		_ = opc.Close()
		return nil, reterr
	}
	context.AfterFunc(opc.ctx, func() { _ = opc.Close() })
	return opc, nil
}

func newPacketConn(ctx context.Context, sendFunc oobOutboundFunc, sourceAddr proto.IP, sourcePort uint16) *oobPacketConn {
	pcCtx, pcCancel := context.WithCancel(ctx)
	return &oobPacketConn{
		ctx:         pcCtx,
		cancel:      pcCancel,
		sendFunc:    sendFunc,
		sourceAddr:  sourceAddr,
		sourcePort:  sourcePort,
		inboundChan: make(chan *proto.OOBMessage, inboundChanSize),
	}
}

func (c *oobPacketConn) deliverOOBMessage(msg *proto.OOBMessage) error {
	if c == nil {
		return fmt.Errorf("attempt to inject packet to nil connection")
	}
	select {
	case <-c.ctx.Done():
		return net.ErrClosed
	case c.inboundChan <- msg:
		return nil
	default:
		return ErrBusy
	}
}

func (c *oobPacketConn) ReadFrom(p []byte) (n int, addr net.Addr, err error) {
	if c == nil {
		return 0, nil, fmt.Errorf("attempt to read from nil connection")
	}
	if c.ctx.Err() != nil {
		return 0, nil, net.ErrClosed
	}
	ctx := c.readDeadline.current(c.ctx)
	if ctx.Err() != nil {
		return 0, nil, packetError(ctx)
	}
	select {
	case <-ctx.Done():
		return 0, nil, packetError(ctx)
	case msg := <-c.inboundChan:
		return copy(p, msg.Data), proto.OOBAddr{IP: msg.SourceAddr, Port: msg.SourcePort}, nil
	}
}

func (c *oobPacketConn) WriteTo(p []byte, addr net.Addr) (n int, err error) {
	if c.ctx.Err() != nil {
		return 0, net.ErrClosed
	}
	oobAddr, ok := addr.(proto.OOBAddr)
	if !ok {
		return 0, fmt.Errorf("address not an OOB address")
	}
	msg := &proto.OOBMessage{
		SourceAddr: c.sourceAddr,
		SourcePort: c.sourcePort,
		DestAddr:   oobAddr.IP,
		DestPort:   oobAddr.Port,
		Data:       append([]byte(nil), p...),
	}
	ctx := c.writeDeadline.current(c.ctx)
	if ctx.Err() != nil {
		return 0, packetError(ctx)
	}
	err = c.sendFunc(ctx, msg)
	if err != nil && ctx.Err() != nil {
		return 0, packetError(ctx)
	}
	if err != nil {
		return 0, err
	}
	return len(p), nil
}

func (c *oobPacketConn) Close() error {
	if c == nil {
		return fmt.Errorf("attempt to close nil connection")
	}
	c.closeOnce.Do(func() {
		if c.cancel != nil {
			c.cancel()
		}
		_ = c.SetReadDeadline(time.Time{})
		_ = c.SetWriteDeadline(time.Time{})
		if c.closeFunc != nil {
			c.closeFunc()
		}
	})
	return nil
}

func (c *oobPacketConn) LocalAddr() net.Addr {
	return proto.OOBAddr{IP: c.sourceAddr, Port: c.sourcePort}
}

// Pending operations share a context until the deadline expires.
type packetDeadline struct {
	mu     sync.Mutex
	ctx    context.Context
	cancel context.CancelCauseFunc
	timer  *time.Timer
}

func (d *packetDeadline) current(parent context.Context) context.Context {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.ctx == nil {
		d.ctx, d.cancel = context.WithCancelCause(parent)
	}
	return d.ctx
}

func (d *packetDeadline) set(parent context.Context, t time.Time) error {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.timer != nil {
		d.timer.Stop()
		d.timer = nil
	}
	if parent.Err() != nil {
		return net.ErrClosed
	}
	if d.ctx == nil || d.ctx.Err() != nil {
		d.ctx, d.cancel = context.WithCancelCause(parent)
	}
	if t.IsZero() {
		return nil
	}
	if delay := time.Until(t); delay <= 0 {
		d.cancel(os.ErrDeadlineExceeded)
	} else {
		var timer *time.Timer
		timer = time.AfterFunc(delay, func() {
			d.mu.Lock()
			defer d.mu.Unlock()
			if d.timer == timer {
				d.cancel(os.ErrDeadlineExceeded)
			}
		})
		d.timer = timer
	}
	return nil
}

func packetError(ctx context.Context) error {
	if errors.Is(context.Cause(ctx), os.ErrDeadlineExceeded) {
		return os.ErrDeadlineExceeded
	}
	return net.ErrClosed
}

func (c *oobPacketConn) SetDeadline(t time.Time) error {
	if err := c.SetReadDeadline(t); err != nil {
		return err
	}
	return c.SetWriteDeadline(t)
}

func (c *oobPacketConn) SetReadDeadline(t time.Time) error  { return c.readDeadline.set(c.ctx, t) }
func (c *oobPacketConn) SetWriteDeadline(t time.Time) error { return c.writeDeadline.set(c.ctx, t) }

type oobConn struct {
	net.Conn
	release   func()
	cancel    context.CancelFunc
	closeOnce sync.Once
	closeErr  error
}

func setupUDPSess(ctx context.Context, us *kcp.UDPSession, release func()) *oobConn {
	sessCtx, sessCancel := context.WithCancel(ctx)
	oc := &oobConn{
		Conn:    us,
		release: release,
		cancel:  sessCancel,
	}
	us.SetMtu(oobMTU)
	us.SetNoDelay(1, 20, 2, 1)
	go func() {
		<-sessCtx.Done()
		_ = oc.Close()
	}()
	return oc
}

func (c *oobConn) Close() error {
	c.closeOnce.Do(func() {
		c.cancel()
		c.closeErr = c.Conn.Close()
		if c.release != nil {
			c.release()
		}
	})
	return c.closeErr
}

func DialOOB(ctx context.Context, raddr proto.OOBAddr, pc net.PacketConn) (net.Conn, error) {
	if pc == nil {
		return nil, fmt.Errorf("pc cannot be nil")
	}
	us, err := kcp.NewConn2(raddr, nil, 0, 0, pc)
	if err != nil {
		return nil, err
	}
	return setupUDPSess(ctx, us, nil), nil
}

func (n *Node) DialOOB(ctx context.Context, raddr proto.OOBAddr) (net.Conn, error) {
	pc, err := n.NewOOBPacketConn(ctx, 0)
	if err != nil {
		return nil, err
	}
	return DialOOB(ctx, raddr, pc)
}

type oobListener struct {
	net.Listener
	sessionCtx context.Context
	done       chan struct{}
	incoming   chan *kcp.UDPSession
	acceptErr  error
	mu         sync.Mutex
	sessions   int
	closed     bool
	closeErr   error
}

func ListenOOB(ctx context.Context, pc net.PacketConn) (net.Listener, error) {
	if pc == nil {
		return nil, fmt.Errorf("pc cannot be nil")
	}
	listener, err := kcp.ServeConn(nil, 0, 0, pc)
	if err != nil {
		return nil, err
	}
	l := &oobListener{Listener: listener, sessionCtx: ctx, done: make(chan struct{}), incoming: make(chan *kcp.UDPSession)}
	go l.acceptLoop(listener)
	go func() {
		select {
		case <-ctx.Done():
			_ = l.Close()
		case <-l.done:
		}
	}()
	return l, nil
}

// KCP shares its listener socket with accepted sessions. Reject new sessions
// while draining, keeping the socket alive until the last session closes.
func (l *oobListener) acceptLoop(listener *kcp.Listener) {
	defer close(l.incoming)
	for {
		session, err := listener.AcceptKCP()
		if err != nil {
			l.acceptErr = err
			return
		}
		select {
		case l.incoming <- session:
		case <-l.done:
			_ = session.Close()
		}
	}
}

func (l *oobListener) Close() error {
	l.mu.Lock()
	defer l.mu.Unlock()
	if !l.closed {
		l.closed = true
		close(l.done)
		if l.sessions == 0 {
			l.closeErr = l.Listener.Close()
		}
	}
	return l.closeErr
}

func (l *oobListener) release() {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.sessions--
	if l.closed && l.sessions == 0 {
		l.closeErr = l.Listener.Close()
	}
}

func (n *Node) ListenOOB(ctx context.Context, port uint16) (net.Listener, error) {
	pc, err := n.NewOOBPacketConn(ctx, port)
	if err != nil {
		return nil, err
	}
	return ListenOOB(ctx, pc)
}

func (l *oobListener) Accept() (net.Conn, error) {
	select {
	case <-l.done:
		return nil, net.ErrClosed
	case session, ok := <-l.incoming:
		l.mu.Lock()
		defer l.mu.Unlock()
		if l.closed {
			if ok {
				_ = session.Close()
			}
			return nil, net.ErrClosed
		}
		if !ok {
			return nil, l.acceptErr
		}
		l.sessions++
		return setupUDPSess(l.sessionCtx, session, l.release), nil
	}
}
