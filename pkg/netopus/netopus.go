package netopus

import (
	"bufio"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/ghjm/connectopus/pkg/backends"
	"github.com/ghjm/connectopus/pkg/backends/backend_registry"
	"github.com/ghjm/connectopus/pkg/config"
	"github.com/ghjm/connectopus/pkg/netstack"
	"github.com/ghjm/connectopus/pkg/proto"
	"github.com/ghjm/connectopus/pkg/router"
	"github.com/ghjm/golib/pkg/syncro"
	"github.com/ghjm/golib/pkg/timerunner"
	log "github.com/sirupsen/logrus"
	"gvisor.dev/gvisor/pkg/tcpip"
	"gvisor.dev/gvisor/pkg/tcpip/header"
	"math"
	"net"
	"slices"
	"strings"
	"sync"
	"time"
)

// Node runs a Connectopus network node.
type Node struct {
	ctx            context.Context
	addr           proto.IP
	name           string
	mtu            uint16
	stack          netstack.NetStack
	proxyStack     syncro.Var[netstack.NetStack]
	router         router.Router
	sessionInfo    syncro.Var[sessInfo]
	peers          syncro.Var[map[proto.IP]*peerInfo]
	epoch          uint64
	sequence       syncro.Var[uint64]
	knownNodeInfo  syncro.Map[proto.IP, nodeInfo]
	externalRoutes syncro.Map[string, externalRouteInfo]
	externalNames  syncro.Map[string, externalNameInfo]
	updateSender   timerunner.TimeRunner
	oobPorts       syncro.Map[uint16, *oobPacketConn]
	configInfo     syncro.Var[proto.ConfigUpdate]
	newConfigFunc  func(proto.SignedConfig)
}

const (
	connectionStateInit byte = iota
	connectionStateConnecting
	connectionStateConnected
)

const (
	initDeadline       = 10 * time.Second
	oobStartupDeadline = 10 * time.Second
)

// externalRouteInfo stores information about a route
type externalRouteInfo struct {
	dest               proto.Subnet
	cost               float32
	outgoingPacketFunc func(data []byte) error
}

// externalNameInfo stores information about a name
type externalNameInfo struct {
	ip       proto.IP
	fromNode string
}

// sessInfo stores information about sessions
type sessInfo map[proto.IP]*protoSession

type peerInfo struct {
	sessions map[*protoSession]struct{}
	active   *protoSession
}

type sessionPriority struct {
	epochLow  uint64
	epochHigh uint64
	nonceLow  string
	nonceHigh string
}

func newSessionPriority(localAddr, remoteAddr proto.IP, localEpoch, remoteEpoch uint64,
	localNonce, remoteNonce string) sessionPriority {
	if strings.Compare(string(localAddr), string(remoteAddr)) < 0 {
		return sessionPriority{localEpoch, remoteEpoch, localNonce, remoteNonce}
	}
	return sessionPriority{remoteEpoch, localEpoch, remoteNonce, localNonce}
}

func (a sessionPriority) compare(b sessionPriority) int {
	if c := compareUint64(a.epochLow, b.epochLow); c != 0 {
		return c
	}
	if c := compareUint64(a.epochHigh, b.epochHigh); c != 0 {
		return c
	}
	if c := strings.Compare(a.nonceLow, b.nonceLow); c != 0 {
		return c
	}
	return strings.Compare(a.nonceHigh, b.nonceHigh)
}

func compareUint64(a, b uint64) int {
	if a < b {
		return -1
	}
	if a > b {
		return 1
	}
	return 0
}

const (
	dataQueueSize    = 256
	controlQueueSize = 32
	maxControlBurst  = 8
)

type inboundPacket struct {
	active context.Context
	data   []byte
	proxy  bool
}

type writeRequest struct {
	ctx    context.Context
	data   []byte
	result chan error
}

type sessionEventKind int

const (
	evtActivate sessionEventKind = iota
	evtDeactivate
	evtOOBResult
	evtSetOOBPacketConn
	evtClearOOBPacketConn
)

type oobResult struct {
	gen    uint64
	conn   net.Conn
	reader *bufio.Reader
}

type sessionEvent struct {
	kind  sessionEventKind
	oob   *oobResult
	gen   uint64
	pc    *oobPacketConn
	reply chan bool
}

var errWriteQueueFull = errors.New("session write queue full")

// protoSession represents one running session of a protocol
type protoSession struct {
	n          *Node
	ctx        context.Context
	cancel     context.CancelFunc
	conn       backends.BackendConnection
	cost       float32
	localNonce string

	readChan      chan proto.Message
	dataWrites    chan writeRequest
	controlWrites chan writeRequest
	packets       chan inboundPacket
	events        chan sessionEvent
	wg            sync.WaitGroup

	// Owned by the session event loop
	identified   bool
	remoteEpoch  uint64
	remoteNonce  string
	priority     sessionPriority
	active       bool
	activeCtx    context.Context
	activeCancel context.CancelFunc
	activeGen    uint64
	startTime    time.Time
	activeStart  time.Time
	lastActivity time.Time

	remoteAddr         syncro.Var[proto.IP]
	connectionState    syncro.Var[byte]
	connStart          syncro.Var[time.Time]
	oobRoutePacketConn syncro.Var[*oobPacketConn]
	oobRouteConn       syncro.Var[net.Conn]
	routeUpdates       chan *proto.RoutingUpdate
}

// nodeInfo represents known information about a node
type nodeInfo struct {
	name          string
	epoch         uint64
	sequence      uint64
	configVersion time.Time
	lastUpdate    time.Time
}

var (
	_ proto.NameService    = (*Node)(nil)
	_ proto.OOBConnector   = (*Node)(nil)
	_ proto.ConfigUpdater  = (*Node)(nil)
	_ proto.ExternalRouter = (*Node)(nil)
)

type Options struct {
	MTU      uint16
	OnConfig func(proto.SignedConfig)
}

func New(ctx context.Context, addr proto.IP, nodeName string, o Options) (*Node, error) {
	if o.MTU == 0 {
		o.MTU = 1500
	}
	if len(addr) != net.IPv6len {
		return nil, fmt.Errorf("address must be IPv6")
	}
	stack, err := netstack.NewStackDefault(ctx, addr, o.MTU)
	if err != nil {
		return nil, err
	}
	n := &Node{
		ctx:         ctx,
		addr:        addr,
		name:        nodeName,
		mtu:         o.MTU,
		stack:       stack,
		router:      router.New(ctx, addr, 100*time.Millisecond),
		sessionInfo: syncro.NewVar(make(sessInfo)),
		peers:       syncro.NewVar(make(map[proto.IP]*peerInfo)),
		//nolint: gosec // UnixNano is always positive, therefore no overflow here
		epoch:         uint64(time.Now().UnixNano()),
		sequence:      syncro.Var[uint64]{},
		knownNodeInfo: syncro.Map[proto.IP, nodeInfo]{},
		oobPorts:      syncro.Map[uint16, *oobPacketConn]{},
		newConfigFunc: o.OnConfig,
	}
	go func() {
		routerUpdateChan := n.router.SubscribeUpdates()
		defer n.router.UnsubscribeUpdates(routerUpdateChan)
		var lastRouteMsg string
		for {
			select {
			case <-ctx.Done():
				return
			case u := <-routerUpdateChan:
				conns := make([]string, 0, len(u))
				for k, v := range u {
					conns = append(conns, fmt.Sprintf("%s via %s", k, v))
				}
				slices.Sort(conns)
				var routeLogMsg string
				if len(conns) > 0 {
					routeLogMsg = fmt.Sprintf("%s: routing update: %v", n.addr.String(), strings.Join(conns, ", "))
				} else {
					routeLogMsg = fmt.Sprintf("%s: routing update: no routes", n.addr.String())
				}
				if routeLogMsg != lastRouteMsg {
					log.Info(routeLogMsg)
				} else {
					log.Debug(routeLogMsg)
				}
				lastRouteMsg = routeLogMsg
				n.sessionInfo.WorkWithReadOnly(func(s sessInfo) {
					for _, p := range s {
						p.n.updateSender.RunWithin(100 * time.Millisecond)
					}
				})
			}
		}
	}()
	go n.netStackReadLoop()
	n.updateSender = timerunner.New(ctx,
		func() {
			log.Debugf("%s: sending routing update", n.addr.String())
			ru, uerr := n.generateRoutingUpdate()
			if uerr != nil {
				log.Errorf("error generating routing update: %s", uerr)
				return
			}
			n.router.UpdateNode(n.addr, ru.Connections)
			n.floodRoutingUpdate(ru, nil)
		},
		timerunner.Periodic(10*time.Second))
	go n.monitorDeadNodes()
	return n, nil
}

// LeastMTU gives the smallest MTU of any backend defined on a node.  If there are no backends, defaultMTU is returned.
func LeastMTU(node config.Node, defaultMTU uint16) uint16 {
	mtu := uint16(math.MaxUint16)
	for _, b := range node.Backends {
		spec := backend_registry.LookupBackend(b.StringOrDefault("type", ""))
		if spec != nil && spec.MTU < mtu {
			mtu = spec.MTU
		}
	}
	if mtu == math.MaxUint16 {
		mtu = defaultMTU
	}
	return mtu
}

// MTU returns the global MTU for the Netopus instance.  This may not be the same as the MTU for a given backend.
func (n *Node) MTU() uint16 {
	return n.mtu
}

// backendReadLoop reads messages from the connection and sends them to a channel
func (p *protoSession) backendReadLoop() {
	defer p.cancel()
	for {
		data, err := p.conn.ReadMessage()
		if p.ctx.Err() != nil {
			return
		}
		if err != nil {
			log.Warnf("protocol read error: %s", err)
			return
		}
		select {
		case <-p.ctx.Done():
			return
		case p.readChan <- proto.Message(data):
		}
	}
}

// Prefer control, but give waiting data a turn after a bounded burst.
func (p *protoSession) nextWrite(burst int) (writeRequest, int) {
	if burst >= maxControlBurst {
		select {
		case req := <-p.dataWrites:
			return req, 0
		default:
		}
	} else {
		select {
		case req := <-p.controlWrites:
			return req, burst + 1
		default:
		}
	}
	select {
	case <-p.ctx.Done():
		return writeRequest{}, 0
	case req := <-p.controlWrites:
		return req, burst + 1
	case req := <-p.dataWrites:
		return req, 0
	}
}

func (p *protoSession) writeLoop() {
	burst := 0
	for p.ctx.Err() == nil {
		req, next := p.nextWrite(burst)
		if p.ctx.Err() != nil {
			return
		}
		burst = next
		if req.ctx != nil && req.ctx.Err() != nil {
			continue
		}
		err := p.conn.WriteMessage(req.data)
		if req.result != nil {
			select {
			case req.result <- err:
			case <-p.ctx.Done():
			}
		}
		if err != nil {
			if errors.Is(err, backends.ErrExceedsMTU) {
				log.Debugf("protocol write skipped: %s", err)
				continue
			}
			if p.ctx.Err() == nil {
				log.Warnf("protocol write error: %s", err)
				p.cancel()
			}
			return
		}
	}
}

func (p *protoSession) sendData(data []byte) error {
	if p.ctx.Err() != nil {
		return p.ctx.Err()
	}
	select {
	case p.dataWrites <- writeRequest{data: data}:
		return nil
	case <-p.ctx.Done():
		return p.ctx.Err()
	default:
		return errWriteQueueFull
	}
}

func (p *protoSession) sendControlSync(ctx context.Context, data []byte) error {
	if p.ctx.Err() != nil {
		return p.ctx.Err()
	}
	result := make(chan error, 1)
	select {
	case p.controlWrites <- writeRequest{ctx: ctx, data: data, result: result}:
	case <-ctx.Done():
		return ctx.Err()
	case <-p.ctx.Done():
		return p.ctx.Err()
	}
	select {
	case err := <-result:
		return err
	case <-ctx.Done():
		return ctx.Err()
	case <-p.ctx.Done():
		return p.ctx.Err()
	}
}

func (p *protoSession) sendControl(data []byte) {
	select {
	case p.controlWrites <- writeRequest{data: data}:
	case <-p.ctx.Done():
	default:
		log.Debug("protocol control queue full")
	}
}

func (p *protoSession) sendInit(ack bool) {
	im := &proto.InitMessage{
		Version: proto.ProtocolVersion,
		MyAddr:  p.n.addr,
		Epoch:   p.n.epoch,
		Nonce:   p.localNonce,
		Ack:     ack,
	}
	data, err := im.Marshal()
	if err != nil {
		log.Errorf("error marshaling init message: %s", err)
		return
	}
	p.sendControl(data)
}

func (p *protoSession) sendActivate() {
	am := &proto.ActivateMessage{
		MyAddr: p.n.addr,
		Epoch:  p.n.epoch,
		Nonce:  p.localNonce,
	}
	data, err := am.Marshal()
	if err != nil {
		log.Errorf("error marshaling activate message: %s", err)
		return
	}
	p.sendControl(data)
}

func (p *protoSession) sendKeepaliveReply() {
	kr := &proto.KeepaliveReplyMessage{}
	data, err := kr.Marshal()
	if err != nil {
		log.Errorf("error marshaling keepalive reply: %s", err)
		return
	}
	p.sendControl(data)
}

func (p *protoSession) sendKeepalive() {
	km := &proto.KeepaliveMessage{}
	data, err := km.Marshal()
	if err != nil {
		log.Errorf("error marshaling keepalive: %s", err)
		return
	}
	p.sendControl(data)
}

func (p *protoSession) oobRoleKey() (proto.IP, proto.IP) {
	return p.n.addr, p.remoteAddr.Get()
}

func (p *protoSession) isOOBListener() bool {
	local, remote := p.oobRoleKey()
	return strings.Compare(string(local), string(remote)) < 0
}

func (p *protoSession) oobHello(ack bool) *proto.OOBHelloMessage {
	return &proto.OOBHelloMessage{
		Version:     proto.ProtocolVersion,
		MyAddr:      p.n.addr,
		RemoteAddr:  p.remoteAddr.Get(),
		MyEpoch:     p.n.epoch,
		RemoteEpoch: p.remoteEpoch,
		MyNonce:     p.localNonce,
		RemoteNonce: p.remoteNonce,
		Ack:         ack,
	}
}

func (p *protoSession) validateOOBHello(h *proto.OOBHelloMessage) bool {
	return h.Version == proto.ProtocolVersion &&
		h.MyAddr.Equal(p.remoteAddr.Get()) &&
		h.RemoteAddr.Equal(p.n.addr) &&
		h.MyEpoch == p.remoteEpoch &&
		h.RemoteEpoch == p.n.epoch &&
		h.MyNonce == p.remoteNonce &&
		h.RemoteNonce == p.localNonce
}

func writeJSONLine(conn net.Conn, v any) error {
	data, err := json.Marshal(v)
	if err != nil {
		return err
	}
	data = append(data, '\n')
	n, err := conn.Write(data)
	if err != nil {
		return err
	}
	if n != len(data) {
		return fmt.Errorf("short write")
	}
	return nil
}

func readJSONLine(reader *bufio.Reader, v any) error {
	data, err := reader.ReadBytes('\n')
	if err != nil {
		return err
	}
	return json.Unmarshal(data, v)
}

func (p *protoSession) serverOOBHandshake(conn net.Conn) (*bufio.Reader, error) {
	if err := conn.SetReadDeadline(time.Now().Add(3 * time.Second)); err != nil {
		return nil, err
	}
	defer func() {
		_ = conn.SetReadDeadline(time.Time{})
	}()
	reader := bufio.NewReader(conn)
	var hello proto.OOBHelloMessage
	if err := readJSONLine(reader, &hello); err != nil {
		return nil, err
	}
	if hello.Ack || !p.validateOOBHello(&hello) {
		return nil, fmt.Errorf("invalid OOB hello")
	}
	if err := writeJSONLine(conn, p.oobHello(true)); err != nil {
		return nil, err
	}
	return reader, nil
}

func (p *protoSession) clientOOBHandshake(conn net.Conn) (*bufio.Reader, error) {
	if err := conn.SetReadDeadline(time.Now().Add(3 * time.Second)); err != nil {
		return nil, err
	}
	defer func() {
		_ = conn.SetReadDeadline(time.Time{})
	}()
	if err := writeJSONLine(conn, p.oobHello(false)); err != nil {
		return nil, err
	}
	reader := bufio.NewReader(conn)
	var hello proto.OOBHelloMessage
	if err := readJSONLine(reader, &hello); err != nil {
		return nil, err
	}
	if !hello.Ack || !p.validateOOBHello(&hello) {
		return nil, fmt.Errorf("invalid OOB ack")
	}
	return reader, nil
}

func (p *protoSession) publishOOBPacketConn(ctx context.Context, gen uint64, pc *oobPacketConn) bool {
	reply := make(chan bool, 1)
	ev := sessionEvent{kind: evtSetOOBPacketConn, gen: gen, pc: pc, reply: reply}
	select {
	case p.events <- ev:
	case <-ctx.Done():
		return false
	case <-p.ctx.Done():
		return false
	}
	select {
	case ok := <-reply:
		return ok
	case <-ctx.Done():
		return false
	case <-p.ctx.Done():
		return false
	}
}

func (p *protoSession) clearOOBPacketConn(ctx context.Context, gen uint64, pc *oobPacketConn) {
	reply := make(chan bool, 1)
	ev := sessionEvent{kind: evtClearOOBPacketConn, gen: gen, pc: pc, reply: reply}
	select {
	case p.events <- ev:
	case <-ctx.Done():
		return
	case <-p.ctx.Done():
		return
	}
	select {
	case <-reply:
	case <-ctx.Done():
	case <-p.ctx.Done():
	}
}

func (p *protoSession) waitActiveRetry(ctx context.Context, backoff *time.Duration) bool {
	timer := time.NewTimer(*backoff)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-timer.C:
	}
	*backoff *= 2
	if *backoff > 2*time.Second {
		*backoff = 2 * time.Second
	}
	return true
}

func (p *protoSession) runOOBClient(gen uint64, ctx context.Context) {
	backoff := 100 * time.Millisecond
	for {
		if ctx.Err() != nil {
			return
		}
		pc := newPacketConn(ctx, p.sendRoutingOOB, p.n.addr, 0)
		if !p.publishOOBPacketConn(ctx, gen, pc) {
			_ = pc.Close()
			return
		}
		orc, err := DialOOB(ctx, proto.OOBAddr{IP: p.remoteAddr.Get(), Port: 0}, pc)
		if err != nil {
			log.Debugf("%s: RoutingOOB dialing %s: error %s", p.n.addr.String(),
				p.remoteAddr.Get().String(), err)
			_ = pc.Close()
			p.clearOOBPacketConn(ctx, gen, pc)
			if !p.waitActiveRetry(ctx, &backoff) {
				return
			}
			continue
		}
		reader, err := p.clientOOBHandshake(orc)
		if err != nil {
			log.Debugf("%s: RoutingOOB handshake with %s failed: %s", p.n.addr.String(),
				p.remoteAddr.Get().String(), err)
			_ = orc.Close()
			_ = pc.Close()
			p.clearOOBPacketConn(ctx, gen, pc)
			if ctx.Err() != nil {
				return
			}
			if !p.waitActiveRetry(ctx, &backoff) {
				return
			}
			continue
		}
		select {
		case p.events <- sessionEvent{kind: evtOOBResult, oob: &oobResult{gen: gen, conn: orc, reader: reader}}:
		case <-ctx.Done():
			_ = orc.Close()
			_ = pc.Close()
			p.clearOOBPacketConn(ctx, gen, pc)
		}
		return
	}
}

func (p *protoSession) runOOBServer(gen uint64, ctx context.Context) {
	pc := newPacketConn(ctx, p.sendRoutingOOB, p.n.addr, 0)
	if !p.publishOOBPacketConn(ctx, gen, pc) {
		_ = pc.Close()
		return
	}
	li, err := ListenOOB(ctx, pc)
	if err != nil {
		log.Errorf("%s: OOB routing listen error: %s", p.n.addr.String(), err)
		_ = pc.Close()
		p.clearOOBPacketConn(ctx, gen, pc)
		p.cancel()
		return
	}
	keep := false
	defer func() {
		if !keep {
			p.clearOOBPacketConn(ctx, gen, pc)
		}
	}()
	for {
		orc, err := li.Accept()
		if err != nil {
			if ctx.Err() != nil {
				return
			}
			log.Errorf("%s: RoutingOOB accept failed from %s: %s", p.n.addr.String(),
				p.remoteAddr.Get().String(), err)
			p.cancel()
			return
		}
		reader, err := p.serverOOBHandshake(orc)
		if err != nil {
			log.Debugf("%s: RoutingOOB accept handshake failed from %s: %s", p.n.addr.String(),
				p.remoteAddr.Get().String(), err)
			_ = orc.Close()
			if ctx.Err() != nil {
				return
			}
			continue
		}
		if ctx.Err() != nil {
			_ = orc.Close()
			return
		}
		select {
		case p.events <- sessionEvent{kind: evtOOBResult, oob: &oobResult{gen: gen, conn: orc, reader: reader}}:
			keep = true
			return
		case <-ctx.Done():
			_ = orc.Close()
			return
		}
	}
}

func (p *protoSession) startActive() {
	if !p.active || !p.identified || p.activeCtx != nil {
		return
	}
	p.activeCtx, p.activeCancel = context.WithCancel(p.ctx)
	p.activeGen++
	gen := p.activeGen
	ctx := p.activeCtx
	p.activeStart = time.Now()
	p.connectionState.Set(connectionStateInit)
	if p.isOOBListener() {
		p.wg.Add(1)
		go func() {
			defer p.wg.Done()
			p.runOOBServer(gen, ctx)
		}()
	} else {
		p.wg.Add(1)
		go func() {
			defer p.wg.Done()
			p.runOOBClient(gen, ctx)
		}()
	}
}

func (p *protoSession) stopActive() {
	if p.activeCancel != nil {
		p.activeCancel()
		p.activeCancel = nil
	}
	p.activeCtx = nil
	if orc := p.oobRouteConn.Get(); orc != nil {
		_ = orc.Close()
		p.oobRouteConn.Set(nil)
	}
	if pc := p.oobRoutePacketConn.Get(); pc != nil {
		_ = pc.Close()
		p.oobRoutePacketConn.Set(nil)
	}
	p.connectionState.Set(connectionStateInit)
	for {
		select {
		case <-p.routeUpdates:
		default:
			return
		}
	}
}

func (p *protoSession) finalizeOOB(res *oobResult) {
	p.oobRouteConn.Set(res.conn)
	p.connectionState.Set(connectionStateConnected)
	p.connStart.Set(time.Now())
	log.Infof("%s: connected to %s", p.n.addr.String(), p.remoteAddr.Get().String())
	ctx := p.activeCtx
	p.wg.Add(2)
	go func() {
		defer p.wg.Done()
		p.routeReader(ctx, res.reader)
	}()
	go func() {
		defer p.wg.Done()
		p.routeWriter(ctx, res.conn)
	}()
	p.n.updateSender.RunWithin(100 * time.Millisecond)
}

func (p *protoSession) routeWriter(ctx context.Context, orc net.Conn) {
	for {
		select {
		case <-ctx.Done():
			return
		case update := <-p.routeUpdates:
			msgBytes, err := json.Marshal(update)
			if err != nil {
				log.Errorf("routing update marshal error: %s", err)
				continue
			}
			msgBytes = append(msgBytes, '\n')
			_, err = orc.Write(msgBytes)
			if err != nil {
				if ctx.Err() == nil && p.ctx.Err() == nil {
					log.Warnf("routing update send error: %s", err)
					p.cancel()
				}
				return
			}
		}
	}
}

func (p *protoSession) routeReader(ctx context.Context, reader *bufio.Reader) {
	for {
		msgBytes, err := reader.ReadBytes('\n')
		if ctx.Err() != nil || p.ctx.Err() != nil {
			return
		}
		var msg proto.RoutingUpdate
		if err == nil {
			err = json.Unmarshal(msgBytes, &msg)
		}
		if err != nil {
			log.Errorf("OOB route reader failure: %s", err)
			p.cancel()
			return
		}
		viaNode := p.remoteAddr.Get()
		log.Debugf("%s: received routing update %d from %s via %s", p.n.addr.String(),
			msg.UpdateSequence, msg.Origin.String(), viaNode)
		if p.n.handleRoutingUpdate(&msg) {
			p.n.router.UpdateNode(msg.Origin, msg.Connections)
			p.n.externalNames.WorkWith(func(_en *map[string]externalNameInfo) {
				en := *_en
				for k, v := range msg.Names {
					r, ok := en[k]
					if ok && r.fromNode == "" {
						continue
					}
					en[k] = externalNameInfo{
						ip:       v,
						fromNode: msg.Origin.String(),
					}
				}
			})
			p.n.floodRoutingUpdate(&msg, &viaNode)
		}
	}
}

func (p *protoSession) handleInit(msg *proto.InitMessage) {
	if msg.Version != proto.ProtocolVersion {
		log.Warnf("%s: unsupported protocol version %d from %s", p.n.addr.String(),
			msg.Version, msg.MyAddr.String())
		p.cancel()
		return
	}
	if !p.identified {
		if msg.MyAddr.Equal(p.n.addr) {
			log.Warnf("%s: connected to self", p.n.addr.String())
			p.cancel()
			return
		}
		p.remoteAddr.Set(msg.MyAddr)
		p.remoteEpoch = msg.Epoch
		p.remoteNonce = msg.Nonce
		p.priority = newSessionPriority(p.n.addr, msg.MyAddr, p.n.epoch, msg.Epoch,
			p.localNonce, msg.Nonce)
		p.identified = true
		log.Debugf("%s: identified peer %s on session %s", p.n.addr.String(),
			msg.MyAddr.String(), p.localNonce)
		oldActive, isActive, evicted := p.n.registerSession(p)
		if oldActive != nil && oldActive != p {
			oldActive.notifyActive(false)
		}
		if !msg.Ack {
			p.sendInit(true)
		}
		for _, ev := range evicted {
			if ev == p {
				p.cancel()
				return
			}
			ev.cancel()
		}
		if isActive {
			p.active = true
			p.startActive()
		}
		return
	}
	if !msg.MyAddr.Equal(p.remoteAddr.Get()) || msg.Epoch != p.remoteEpoch || msg.Nonce != p.remoteNonce {
		log.Warnf("%s: session identity changed from %s", p.n.addr.String(),
			p.remoteAddr.Get().String())
		return
	}
	if !msg.Ack {
		p.sendInit(true)
	}
}

func (p *protoSession) handleActivate(msg *proto.ActivateMessage) {
	if !p.identified || !msg.MyAddr.Equal(p.remoteAddr.Get()) ||
		msg.Epoch != p.remoteEpoch || msg.Nonce != p.remoteNonce {
		log.Warnf("%s: activate message does not match session", p.n.addr.String())
		return
	}
	oldActive, changed := p.n.activateSession(p)
	if oldActive != nil && oldActive != p {
		oldActive.notifyActive(false)
	}
	if changed && !p.active {
		p.active = true
		p.startActive()
	}
}

// A slow stack or external route must not stall the session event loop.
func (p *protoSession) queuePacket(data []byte, proxy bool) {
	if !p.active || p.connectionState.Get() != connectionStateConnected {
		return
	}
	select {
	case p.packets <- inboundPacket{active: p.activeCtx, data: data, proxy: proxy}:
	default:
	}
}

func (p *protoSession) packetLoop() {
	for {
		select {
		case <-p.ctx.Done():
			return
		case packet := <-p.packets:
			if packet.active.Err() != nil {
				continue
			}
			if packet.proxy {
				if err := p.n.sendProxyPacket(packet.data); err != nil {
					log.Debugf("proxy packet: %v", err)
				}
			} else if err := p.n.SendPacket(packet.data); err != nil && !errors.Is(err, context.Canceled) {
				log.Warnf("packet sending error: %s", err)
			}
		}
	}
}

func (p *protoSession) handleMessage(data proto.Message) {
	msgAny, err := data.Unmarshal()
	if err != nil {
		log.Warnf("packet unmarshaling error: %s", err)
		return
	}
	p.lastActivity = time.Now()
	switch msg := msgAny.(type) {
	case *proto.InitMessage:
		p.handleInit(msg)
	case *proto.ActivateMessage:
		p.handleActivate(msg)
	case *proto.KeepaliveMessage:
		p.sendKeepaliveReply()
	case *proto.KeepaliveReplyMessage:
	case []byte:
		p.queuePacket(msg, false)
	case proto.ProxyPacket:
		p.queuePacket(msg, true)
	case *proto.OOBMessage:
		if p.active && p.connectionState.Get() == connectionStateConnected {
			err = p.n.sendOOBMessage(p.ctx, msg)
			if err != nil && !errors.Is(err, context.Canceled) && !errors.Is(err, ErrBusy) {
				log.Warnf("OOB error from %s:%d to %s:%d: %s",
					msg.SourceAddr, msg.SourcePort, msg.DestAddr, msg.DestPort, err)
			}
		}
	case *proto.RouteOOBMessage:
		if p.active {
			opc := p.oobRoutePacketConn.Get()
			if opc != nil {
				oobMsg := (*proto.OOBMessage)(msg)
				err = opc.deliverOOBMessage(oobMsg)
				if err != nil && !errors.Is(err, context.Canceled) && !errors.Is(err, ErrBusy) {
					log.Warnf("OOB error from %s:%d to %s:%d: %s",
						msg.SourceAddr, msg.SourcePort, msg.DestAddr, msg.DestPort, err)
				}
			}
		}
	default:
		log.Debugf("%s: received unexpected message type", p.n.addr.String())
	}
}

func (p *protoSession) handleEvent(ev sessionEvent) {
	switch ev.kind {
	case evtActivate:
		if p.active {
			return
		}
		p.active = true
		p.sendActivate()
		p.startActive()
	case evtDeactivate:
		if !p.active {
			return
		}
		p.active = false
		p.stopActive()
	case evtOOBResult:
		if ev.oob == nil {
			return
		}
		if !p.active || ev.oob.gen != p.activeGen || p.activeCtx == nil {
			_ = ev.oob.conn.Close()
			return
		}
		p.finalizeOOB(ev.oob)
	case evtSetOOBPacketConn:
		if ev.gen == p.activeGen && p.activeCtx != nil {
			old := p.oobRoutePacketConn.Get()
			if old != nil && old != ev.pc {
				_ = old.Close()
			}
			p.oobRoutePacketConn.Set(ev.pc)
			if ev.reply != nil {
				ev.reply <- true
			}
		} else if ev.reply != nil {
			ev.reply <- false
		}
	case evtClearOOBPacketConn:
		if ev.gen == p.activeGen && p.oobRoutePacketConn.Get() == ev.pc {
			p.oobRoutePacketConn.Set(nil)
		}
		if ev.reply != nil {
			ev.reply <- true
		}
	}
}

func (p *protoSession) notifyActive(active bool) {
	ev := sessionEvent{kind: evtDeactivate}
	if active {
		ev.kind = evtActivate
	}
	select {
	case p.events <- ev:
	case <-p.ctx.Done():
	}
}

func (p *protoSession) onTick() {
	if !p.identified {
		if time.Since(p.startTime) > initDeadline {
			log.Warnf("%s: init timed out", p.n.addr.String())
			p.cancel()
			return
		}
		p.sendInit(false)
		return
	}
	if p.active && p.connectionState.Get() != connectionStateConnected &&
		time.Since(p.activeStart) > oobStartupDeadline {
		log.Warnf("%s: OOB connection to %s timed out", p.n.addr.String(),
			p.remoteAddr.Get().String())
		p.cancel()
		return
	}
	idle := time.Since(p.lastActivity)
	if idle > 7*time.Second {
		log.Warnf("%s: closing connection to %s due to inactivity", p.n.addr.String(),
			p.remoteAddr.Get().String())
		p.cancel()
	} else if idle > 3*time.Second {
		p.sendKeepalive()
	}
}

func (p *protoSession) eventLoop() {
	p.startTime = time.Now()
	p.lastActivity = p.startTime
	p.sendInit(false)
	ticker := time.NewTicker(time.Second)
	defer ticker.Stop()
	for {
		select {
		case <-p.ctx.Done():
			return
		case ev := <-p.events:
			p.handleEvent(ev)
		case data := <-p.readChan:
			p.handleMessage(data)
		case <-ticker.C:
			p.onTick()
		}
	}
}

func (p *protoSession) queueRoutingUpdate(update *proto.RoutingUpdate) {
	if p.connectionState.Get() != connectionStateConnected {
		return
	}
	select {
	case p.routeUpdates <- update:
	default:
		select {
		case <-p.routeUpdates:
		default:
		}
		select {
		case p.routeUpdates <- update:
		default:
		}
	}
}

func (n *Node) setActiveSessionLocked(addr proto.IP, oldSess, newSess *protoSession) {
	n.sessionInfo.WorkWith(func(s *sessInfo) {
		si := *s
		if oldSess != nil && si[addr] == oldSess {
			delete(si, addr)
		}
		if newSess != nil {
			si[addr] = newSess
		}
		*s = si
	})
}

func (n *Node) registerSession(p *protoSession) (oldActive *protoSession, isActive bool, evicted []*protoSession) {
	addr := p.remoteAddr.Get()
	n.peers.WorkWith(func(_peers *map[proto.IP]*peerInfo) {
		peers := *_peers
		pi := peers[addr]
		if pi == nil {
			pi = &peerInfo{sessions: make(map[*protoSession]struct{})}
			peers[addr] = pi
		}
		if _, ok := pi.sessions[p]; ok {
			isActive = pi.active == p
			return
		}
		pi.sessions[p] = struct{}{}
		if pi.active == nil || p.priority.compare(pi.active.priority) > 0 {
			oldActive = pi.active
			pi.active = p
			n.setActiveSessionLocked(addr, oldActive, p)
			isActive = true
		}
		if len(pi.sessions) > 2 {
			var worst *protoSession
			for s := range pi.sessions {
				if worst == nil || s.priority.compare(worst.priority) < 0 {
					worst = s
				}
			}
			if worst != nil {
				delete(pi.sessions, worst)
				evicted = append(evicted, worst)
				if pi.active == worst {
					var best *protoSession
					for s := range pi.sessions {
						if best == nil || s.priority.compare(best.priority) > 0 {
							best = s
						}
					}
					oldActive = pi.active
					pi.active = best
					n.setActiveSessionLocked(addr, worst, best)
					isActive = best == p
				}
			}
		}
	})
	return
}

func (n *Node) unregisterSession(p *protoSession) (newActive *protoSession) {
	addr := p.remoteAddr.Get()
	if len(addr) == 0 {
		return nil
	}
	n.peers.WorkWith(func(_peers *map[proto.IP]*peerInfo) {
		peers := *_peers
		pi := peers[addr]
		if pi == nil {
			return
		}
		if _, ok := pi.sessions[p]; !ok {
			return
		}
		delete(pi.sessions, p)
		if pi.active == p {
			var best *protoSession
			for s := range pi.sessions {
				if best == nil || s.priority.compare(best.priority) > 0 {
					best = s
				}
			}
			pi.active = best
			n.setActiveSessionLocked(addr, p, best)
			newActive = best
		}
		if len(pi.sessions) == 0 {
			delete(peers, addr)
		}
	})
	return
}

func (n *Node) activateSession(p *protoSession) (oldActive *protoSession, changed bool) {
	addr := p.remoteAddr.Get()
	n.peers.WorkWith(func(_peers *map[proto.IP]*peerInfo) {
		peers := *_peers
		pi := peers[addr]
		if pi == nil {
			pi = &peerInfo{sessions: make(map[*protoSession]struct{})}
			peers[addr] = pi
		}
		pi.sessions[p] = struct{}{}
		if pi.active == p {
			return
		}
		if pi.active != nil && p.priority.compare(pi.active.priority) < 0 {
			return
		}
		oldActive = pi.active
		pi.active = p
		n.setActiveSessionLocked(addr, oldActive, p)
		changed = true
	})
	return
}

func randomNonce() (string, error) {
	b := make([]byte, 8)
	n, err := rand.Read(b)
	if err != nil {
		return "", err
	}
	if n != len(b) {
		return "", fmt.Errorf("wrong number of random bytes read")
	}
	return hex.EncodeToString(b), nil
}

// RunProtocol runs the Netopus protocol over a given backend connection
func (n *Node) RunProtocol(ctx context.Context, cost float32, conn backends.BackendConnection) {
	if cost <= 0 {
		cost = 1.0
	}
	protoCtx, protoCancel := context.WithCancel(ctx)
	localNonce, err := randomNonce()
	if err != nil {
		log.Errorf("error getting random number: %s", err)
		protoCancel()
		_ = conn.Close()
		return
	}
	p := &protoSession{
		n:             n,
		ctx:           protoCtx,
		cancel:        protoCancel,
		conn:          conn,
		cost:          cost,
		localNonce:    localNonce,
		readChan:      make(chan proto.Message),
		dataWrites:    make(chan writeRequest, dataQueueSize),
		controlWrites: make(chan writeRequest, controlQueueSize),
		packets:       make(chan inboundPacket, dataQueueSize),
		events:        make(chan sessionEvent, 64),
		routeUpdates:  make(chan *proto.RoutingUpdate, 32),
	}
	p.wg.Go(p.packetLoop)
	p.wg.Go(p.backendReadLoop)
	p.wg.Go(p.writeLoop)
	p.eventLoop()
	p.stopActive()
	_ = p.conn.Close()
	p.cancel()
	p.wg.Wait()
	if promoted := n.unregisterSession(p); promoted != nil {
		promoted.notifyActive(true)
	}
	n.updateSender.RunWithin(100 * time.Millisecond)
}

// netStackReadLoop reads packets from the netstack and processes them
func (n *Node) netStackReadLoop() {
	readChan := n.stack.SubscribePackets()
	for {
		select {
		case <-n.ctx.Done():
			return
		case packet := <-readChan:
			err := n.SendPacket(packet)
			if n.ctx.Err() != nil {
				return
			}
			if err != nil {
				log.Warnf("protocol write error: %s", err)
				continue
			}
		}
	}
}

func (n *Node) sendICMPv6Error(origPacket header.IPv6, icmpType header.ICMPv6Type, icmpCode header.ICMPv6Code) {
	extraSize := header.IPv6MinimumSize + 8
	if extraSize > len(origPacket) {
		extraSize = len(origPacket)
	}
	replyPkt := header.IPv6(make([]byte, header.IPv6MinimumSize+header.ICMPv6MinimumSize+extraSize))
	replyPkt.Encode(&header.IPv6Fields{
		// #nosec G115
		PayloadLength:     uint16(header.ICMPv6MinimumSize + extraSize),
		TransportProtocol: header.ICMPv6ProtocolNumber,
		HopLimit:          30,
		SrcAddr:           tcpip.AddrFromSlice([]byte(n.addr)),
		DstAddr:           origPacket.SourceAddress(),
	})
	replyICMP := header.ICMPv6(replyPkt.Payload())
	replyICMP.SetType(icmpType)
	replyICMP.SetCode(icmpCode)
	copy(replyICMP[header.ICMPv6MinimumSize:], origPacket[:extraSize])
	replyICMP.SetChecksum(header.ICMPv6Checksum(header.ICMPv6ChecksumParams{
		Header: replyICMP,
		Src:    replyPkt.SourceAddress(),
		Dst:    replyPkt.DestinationAddress(),
	}))
	_ = n.SendPacket(replyPkt)
}

// SendPacket sends a single IPv6 packet over the network.
func (n *Node) SendPacket(packet []byte) error {
	if len(packet) < header.IPv6MinimumSize || packet[0]>>4 != 6 {
		return fmt.Errorf("malformed IPv6 packet")
	}
	ipv6Pkt := header.IPv6(packet)
	da := ipv6Pkt.DestinationAddress()
	dest := proto.IP((&da).AsSlice())
	if header.IsV6MulticastAddress(da) {
		return nil
	}

	// Check if we can deliver the packet locally
	if dest.Equal(n.addr) {
		return n.stack.SendPacket(packet)
	}

	// Packet is being forwarded, so check the hop count
	limit := ipv6Pkt.HopLimit()
	if limit <= 1 {
		// No good - return an ICMPv6 Hop Limit Exceeded
		n.sendICMPv6Error(ipv6Pkt, header.ICMPv6TimeExceeded, header.ICMPv6HopLimitExceeded)
		return nil
	}
	ipv6Pkt.SetHopLimit(limit - 1)

	// Check if this packet is destined to an external route
	var opf func([]byte) error
	n.externalRoutes.WorkWithReadOnly(func(routes map[string]externalRouteInfo) {
		for _, r := range routes {
			if r.dest.Contains(dest) {
				opf = r.outgoingPacketFunc
				break
			}
		}
	})
	if opf != nil {
		return opf(packet)
	}

	// Send the packet to the next hop
	nextHop, err := n.router.NextHop(dest)
	if err != nil {
		n.updateSender.RunWithin(100 * time.Millisecond)
		n.sendICMPv6Error(ipv6Pkt, header.ICMPv6DstUnreachable, header.ICMPv6NetworkUnreachable)
		return fmt.Errorf("no route to host: %s", dest.String())
	}
	var nextHopSess *protoSession
	n.sessionInfo.WorkWithReadOnly(func(s sessInfo) {
		si := s
		nextHopSess = si[nextHop]
	})
	if nextHopSess == nil {
		return fmt.Errorf("no connection to next hop %s", nextHop)
	}
	err = nextHopSess.sendData(packet)
	if err != nil && !errors.Is(err, context.Canceled) && !errors.Is(err, errWriteQueueFull) {
		log.Warnf("packet write error: %s", err)
	}
	return nil
}

func (n *Node) sendOOBMessage(ctx context.Context, msg *proto.OOBMessage) error {
	if ctx.Err() != nil {
		return ctx.Err()
	}
	// Check if we can deliver the packet locally
	if msg.DestAddr.Equal(n.addr) {
		pc, ok := n.oobPorts.Get(msg.DestPort)
		if !ok {
			return fmt.Errorf("OOB port unreachable")
		}
		return pc.deliverOOBMessage(msg)
	}

	// Packet is being forwarded, so check the hop count
	msg.Hops++
	if msg.Hops >= 30 {
		return fmt.Errorf("OOB message expired in transit")
	}

	// Send the packet to the next hop
	nextHop, err := n.router.NextHop(msg.DestAddr)
	if err != nil {
		nextHop = msg.DestAddr
	}
	var nextHopSess *protoSession
	n.sessionInfo.WorkWithReadOnly(func(s sessInfo) {
		si := s
		nextHopSess = si[nextHop]
	})
	if nextHopSess == nil {
		return fmt.Errorf("OOB no connection to next hop %s", nextHop)
	}
	var msgBytes []byte
	msgBytes, err = msg.Marshal()
	if err != nil {
		return fmt.Errorf("OOB marshal error: %w", err)
	}
	err = nextHopSess.sendData(msgBytes)
	if err != nil && !errors.Is(err, context.Canceled) && !errors.Is(err, errWriteQueueFull) {
		log.Warnf("packet write error: %s", err)
	}
	return nil
}

// KCP can flush during teardown after another session has taken over.
func (p *protoSession) sendRoutingOOB(ctx context.Context, msg *proto.OOBMessage) error {
	msgBytes, err := (*proto.RouteOOBMessage)(msg).Marshal()
	if err != nil {
		return fmt.Errorf("RouteOOB marshal error: %w", err)
	}
	return p.sendControlSync(ctx, msgBytes)
}

// floodRoutingUpdate forwards a message to all neighbors except one (likely the one we received it from)
func (n *Node) floodRoutingUpdate(update *proto.RoutingUpdate, except *proto.IP) {
	n.sessionInfo.WorkWithReadOnly(func(s sessInfo) {
		for node, sess := range s {
			if except != nil && node == *except {
				continue
			}
			if sess.connectionState.Get() == connectionStateConnected {
				sess.queueRoutingUpdate(update)
			}
		}
	})
}

// generateRoutingUpdate produces a routing update suitable for being sent to peers.
func (n *Node) generateRoutingUpdate() (*proto.RoutingUpdate, error) {
	conns := make(proto.RoutingConnections)
	n.sessionInfo.WorkWithReadOnly(func(s sessInfo) {
		for _, sess := range s {
			if sess.connectionState.Get() == connectionStateConnected {
				conns[proto.NewSubnet(sess.remoteAddr.Get(), proto.CIDRMask(128, 128))] = sess.cost
			}
		}
	})
	n.externalRoutes.WorkWithReadOnly(func(routes map[string]externalRouteInfo) {
		for _, r := range routes {
			conns[r.dest] = r.cost
		}
	})
	names := make(map[string]proto.IP)
	n.externalNames.WorkWithReadOnly(func(m map[string]externalNameInfo) {
		for k, v := range m {
			names[k] = v.ip
		}
	})
	ci := n.configInfo.Get()
	up := &proto.RoutingUpdate{
		Origin:        n.addr,
		NodeName:      n.name,
		UpdateEpoch:   n.epoch,
		Connections:   conns,
		Names:         names,
		ConfigVersion: ci.Version,
	}
	if !n.checkConfigsConverged(ci.Version) {
		log.Debugf("%s: sending updated configuration", n.addr.String())
		up.ConfigData = ci.YAML
		up.ConfigSignature = ci.Signature
	}
	n.sequence.WorkWith(func(_seq *uint64) {
		seq := *_seq
		seq++
		up.UpdateSequence = seq
		*_seq = seq
	})
	return up, nil
}

// handleRoutingUpdate updates the local routing table and known nodes data.  Returns a bool indicating whether the
// update should be forwarded.
func (n *Node) handleRoutingUpdate(ru *proto.RoutingUpdate) bool {
	if ru.Origin.String() == n.addr.String() {
		log.Debugf("%s: rejecting routing update because we are the origin", n.addr.String())
		return false
	}
	var retval bool
	n.knownNodeInfo.WorkWith(func(_knownNodeInfo *map[proto.IP]nodeInfo) {
		knownNodeInfo := *_knownNodeInfo
		ni, ok := (knownNodeInfo)[ru.Origin]
		if ok && (ru.UpdateEpoch < ni.epoch || (ru.UpdateEpoch == ni.epoch && ru.UpdateSequence < ni.sequence)) {
			log.Debugf("%s: ignoring outdated routing update", n.addr.String())
			return
		}
		if ru.UpdateEpoch == ni.epoch && ru.UpdateSequence == ni.sequence {
			log.Debugf("%s: ignoring duplicate routing update", n.addr.String())
			return
		}
		retval = true
		knownNodeInfo[ru.Origin] = nodeInfo{
			name:          ru.NodeName,
			epoch:         ru.UpdateEpoch,
			sequence:      ru.UpdateSequence,
			configVersion: ru.ConfigVersion,
			lastUpdate:    time.Now(),
		}
		if n.newConfigFunc != nil && len(ru.ConfigData) > 0 && len(ru.ConfigSignature) > 0 {
			ci := n.configInfo.Get()
			if ru.ConfigVersion.After(ci.Version) {
				log.Debugf("%s: received newer configuration from %s", n.addr.String(), ru.Origin)
				n.newConfigFunc(proto.SignedConfig{YAML: ru.ConfigData, Signature: ru.ConfigSignature})
			}
		}
	})
	return retval
}

// monitorDeadNodes prunes nodes that haven't had an update in a long time
func (n *Node) monitorDeadNodes() {
	for {
		n.knownNodeInfo.WorkWith(func(_knownNodeInfo *map[proto.IP]nodeInfo) {
			knownNodeInfo := *_knownNodeInfo
			for node, info := range knownNodeInfo {
				if info.lastUpdate.Before(time.Now().Add(-time.Minute)) {
					log.Warnf("%s: removing dead node %s", n.addr.String(), node.String())
					delete(knownNodeInfo, node)
					n.router.RemoveNode(node)
				}
			}
		})
		select {
		case <-n.ctx.Done():
			return
		case <-time.After(2 * time.Second):
		}
	}
}

// Status returns status of the Netopus instance
func (n *Node) Status() *proto.Status {
	s := proto.Status{
		Name: n.name,
		IP:   n.addr,
	}
	s.NameToIP = make(map[string]proto.IP)
	s.IPToName = make(map[proto.IP]string)
	s.NameToIP[n.name] = n.addr
	s.IPToName[n.addr] = n.name
	n.knownNodeInfo.WorkWithReadOnly(func(kn map[proto.IP]nodeInfo) {
		for k, v := range kn {
			s.NameToIP[v.name] = k
			s.IPToName[k] = v.name
		}
	})
	s.RoutingNodes = n.router.Nodes()
	s.Sessions = make(map[proto.IP]proto.SessionStatus)
	n.sessionInfo.WorkWithReadOnly(func(si sessInfo) {
		for k, v := range si {
			s.Sessions[k] = proto.SessionStatus{
				Connected: v.connectionState.Get() == connectionStateConnected,
				ConnStart: v.connStart.Get(),
			}
		}
	})
	return &s
}

// DialTCP implements netstack.UserStack
func (n *Node) DialTCP(addr proto.IP, port uint16) (net.Conn, error) {
	return n.stack.DialTCP(addr, port)
}

// DialContextTCP implements netstack.UserStack
func (n *Node) DialContextTCP(ctx context.Context, addr proto.IP, port uint16) (net.Conn, error) {
	return n.stack.DialContextTCP(ctx, addr, port)
}

// ListenTCP implements netstack.UserStack
func (n *Node) ListenTCP(port uint16) (net.Listener, error) {
	return n.stack.ListenTCP(port)
}

// DialUDP implements netstack.UserStack
func (n *Node) DialUDP(lport uint16, addr proto.IP, rport uint16) (netstack.UDPConn, error) {
	return n.stack.DialUDP(lport, addr, rport)
}

// AddExternalRoute implements ExternalRouter
func (n *Node) AddExternalRoute(route proto.ExternalRoute) {
	if route.Cost <= 0 {
		route.Cost = 1
	}
	n.externalRoutes.Set(route.Name, externalRouteInfo{dest: route.Subnet, cost: route.Cost, outgoingPacketFunc: route.SendPacket})
	n.updateSender.RunWithin(500 * time.Millisecond)
}

// RemoveExternalRoute implements ExternalRouter
func (n *Node) RemoveExternalRoute(name string) {
	n.externalRoutes.Delete(name)
	n.updateSender.RunWithin(500 * time.Millisecond)
}

// SubscribeUpdates implements ExternalRouter
func (n *Node) SubscribeUpdates() <-chan proto.RoutingPolicy {
	return n.router.SubscribeUpdates()
}

// UnsubscribeUpdates implements ExternalRouter
func (n *Node) UnsubscribeUpdates(ch <-chan proto.RoutingPolicy) {
	n.router.UnsubscribeUpdates(ch)
}

// AddExternalName implements NameService
func (n *Node) AddExternalName(name string, ip proto.IP) {
	n.externalNames.Set(name, externalNameInfo{
		ip:       ip,
		fromNode: "",
	})
	n.updateSender.RunWithin(500 * time.Millisecond)
}

// RemoveExternalName implements NameService
func (n *Node) RemoveExternalName(name string) {
	n.externalNames.Delete(name)
	n.updateSender.RunWithin(500 * time.Millisecond)
}

// LookupIP implements NameService
func (n *Node) LookupIP(name string) proto.IP {
	if name == n.name {
		return n.addr
	}
	var foundIP proto.IP
	n.knownNodeInfo.WorkWithReadOnly(func(kn map[proto.IP]nodeInfo) {
		for k, v := range kn {
			if v.name == name {
				foundIP = k
				return
			}
		}
	})
	if len(foundIP) > 0 {
		return foundIP
	}
	v, ok := n.externalNames.Get(name)
	if ok {
		return v.ip
	}
	return ""
}

// LookupName implements NameService
func (n *Node) LookupName(ip proto.IP) string {
	if ip.Equal(n.addr) {
		return n.name
	}
	ni, ok := n.knownNodeInfo.Get(ip)
	if ok {
		return ni.name
	}
	foundName := ""
	n.externalNames.WorkWithReadOnly(func(en map[string]externalNameInfo) {
		for k, v := range en {
			if v.ip == ip {
				foundName = k
				return
			}
		}
	})
	return foundName
}

func (n *Node) IP() proto.IP {
	return n.addr
}

func (n *Node) UpdateConfig(update proto.ConfigUpdate) {
	n.configInfo.Set(update)
	n.updateSender.RunWithin(100 * time.Millisecond)
}

func (n *Node) checkConfigsConverged(myVersion time.Time) bool {
	converged := true
	n.knownNodeInfo.WorkWithReadOnly(func(m map[proto.IP]nodeInfo) {
		for _, v := range m {
			if v.configVersion.Before(myVersion) {
				converged = false
				return
			}
		}
	})
	return converged
}

func (n *Node) WaitForConfigConvergence(ctx context.Context) error {
	myVersion := n.configInfo.Get().Version
	for {
		t := time.NewTimer(time.Second)
		select {
		case <-ctx.Done():
			t.Stop()
			return ctx.Err()
		case <-t.C:
		}
		if n.checkConfigsConverged(myVersion) {
			return nil
		}
	}
}
