package connectopus

import (
	"bufio"
	"context"
	"fmt"
	"github.com/ghjm/connectopus/internal/ui_embed"
	"github.com/ghjm/connectopus/pkg/backends/backend_registry"
	"github.com/ghjm/connectopus/pkg/config"
	"github.com/ghjm/connectopus/pkg/cpctl"
	"github.com/ghjm/connectopus/pkg/dns"
	"github.com/ghjm/connectopus/pkg/links/netns"
	"github.com/ghjm/connectopus/pkg/links/tun"
	"github.com/ghjm/connectopus/pkg/netopus"
	"github.com/ghjm/connectopus/pkg/proto"
	"github.com/ghjm/connectopus/pkg/proxies"
	"github.com/ghjm/connectopus/pkg/services"
	"github.com/ghjm/golib/pkg/reconciler"
	"github.com/ghjm/golib/pkg/ssh_jwt"
	"github.com/golang-jwt/jwt/v4"
	log "github.com/sirupsen/logrus"
	"golang.org/x/crypto/ssh/agent"
	"io"
	"net"
	"os"
	"os/exec"
	"path"
	"reflect"
	"sync"
	"time"
)

func SignConfig(keyFile, keyText string, cfg config.Config, updateTime bool) (proto.SignedConfig, error) {
	a, err := ssh_jwt.GetSSHAgent(keyFile)
	if err != nil {
		return proto.SignedConfig{}, fmt.Errorf("error initializing SSH agent: %w", err)
	}
	defer func() {
		_ = a.Close()
	}()
	var keys []*agent.Key
	keys, err = ssh_jwt.GetMatchingKeys(a, keyText)
	if err != nil {
		return proto.SignedConfig{}, fmt.Errorf("error listing SSH keys: %w", err)
	}
	if len(keys) == 0 {
		return proto.SignedConfig{}, cpctl.ErrNoSSHKeys
	}
	if len(keys) > 1 {
		return proto.SignedConfig{}, cpctl.ErrMultipleSSHKeys
	}
	key := proto.MarshalablePublicKey{
		PublicKey: keys[0],
		Comment:   keys[0].Comment,
	}
	if updateTime {
		cfg.Global.LastUpdated = time.Now()
	}
	var cfgData []byte
	cfgData, err = cfg.Marshal()
	if err != nil {
		return proto.SignedConfig{}, fmt.Errorf("error marshaling config: %w", err)
	}
	var sig string
	sig, err = ssh_jwt.SignSSH(string(cfgData), "connectopus", key.String(), a)
	if err != nil {
		return proto.SignedConfig{}, fmt.Errorf("error signing config data: %w", err)
	}
	return proto.SignedConfig{YAML: cfgData, Signature: []byte(sig)}, nil
}

func ParseAndCheckConfig(signed proto.SignedConfig, authKeys []proto.MarshalablePublicKey) (*config.Config, error) {
	cfg := config.Config{}
	err := cfg.Unmarshal(signed.YAML)
	if err != nil {
		return nil, fmt.Errorf("error parsing config file: %w", err)
	}
	if authKeys == nil {
		authKeys = cfg.Global.AuthorizedKeys
	}
	for _, authKey := range authKeys {
		err = ssh_jwt.VerifySSHSignature(string(signed.YAML), string(signed.Signature), "connectopus", authKey.String())
		if err == nil {
			return &cfg, nil
		}
	}
	return nil, fmt.Errorf("configuration signature check failed")
}

type Node struct {
	ri *reconciler.RunningItem
}

type nodeConfig struct {
	signed proto.SignedConfig
	*config.Config
	nodeName string
	datadir  string
}

func getNodeConfig(item reconciler.ConfigItem) (nodeConfig, bool) {
	comp, ok := item.(reconciler.Component[nodeConfig, *nodeInstance])
	if !ok {
		return nodeConfig{}, false
	}
	return comp.Config, true
}

func nodeComponent(nc nodeConfig) reconciler.Component[nodeConfig, *nodeInstance] {
	return reconciler.Component[nodeConfig, *nodeInstance]{
		Config:   nc,
		TypeName: "node",
		Equal: func(old, cur nodeConfig) bool {
			if old.nodeName != cur.nodeName {
				return false
			}
			oldG := old.Global
			curG := cur.Global
			oldG.LastUpdated = time.Time{}
			curG.LastUpdated = time.Time{}
			if !reflect.DeepEqual(oldG, curG) {
				return false
			}
			oldNode, oldOK := old.Nodes[old.nodeName]
			curNode, curOK := cur.Nodes[cur.nodeName]
			if !oldOK || !curOK {
				return false
			}
			return oldNode.IP == curNode.IP
		},
		StartFn: func(ctx context.Context, ri *reconciler.RunningItem, done func()) (*nodeInstance, error) {
			return startNode(nc, ctx, ri, done)
		},
		ChildrenFn: func(nc nodeConfig) map[string]reconciler.ConfigItem {
			node, ok := nc.Nodes[nc.nodeName]
			if !ok {
				return nil
			}
			children := map[string]reconciler.ConfigItem{
				"cpctl": cpctlComponent(node.CPCTL),
				"dns":   dnsComponent(node.DNS),
			}
			for k, v := range node.Backends {
				children[k] = backendComponent(v)
			}
			for k, v := range node.Namespaces {
				children[k] = namespaceComponent(v)
			}
			for k, v := range node.Services {
				children[k] = serviceComponent(v)
			}
			for _, v := range node.Proxies {
				children["proxy/"+v.Role+"/"+v.Label] = proxyComponent(v)
			}
			for k, v := range node.Tunnels {
				children[k] = tunnelComponent(v)
			}
			return children
		},
	}
}

func loadConfig(datadir string) (nodeConfig, error) {
	data, err := os.ReadFile(path.Join(datadir, "config.yml"))
	if err != nil {
		return nodeConfig{}, fmt.Errorf("error loading config file: %w", err)
	}
	sig, err := os.ReadFile(path.Join(datadir, "config.sig"))
	if err != nil {
		return nodeConfig{}, fmt.Errorf("error reading signature file: %w", err)
	}
	signed := proto.SignedConfig{YAML: data, Signature: sig}
	cfg, err := ParseAndCheckConfig(signed, nil)
	if err != nil {
		return nodeConfig{}, err
	}
	return nodeConfig{Config: cfg, signed: signed, datadir: datadir}, nil
}

func RunNode(ctx context.Context, datadir string, nodeName string) (*Node, error) {
	if nodeName == "" {
		return nil, fmt.Errorf("must provide a node name")
	}
	if datadir == "" {
		datadirs, err := config.FindDataDirs(nodeName)
		if err != nil {
			return nil, fmt.Errorf("error finding data dir: %w", err)
		}
		if len(datadirs) != 1 {
			return nil, fmt.Errorf("failed to find data dir for node")
		}
		datadir = datadirs[0]
	}
	cfg, err := loadConfig(datadir)
	if err != nil {
		return nil, fmt.Errorf("error loading config: %w", err)
	}
	ri := reconciler.NewRootRunningItem(ctx, nodeName)
	cfg.nodeName = nodeName
	ri.Reconcile(nodeComponent(cfg))
	return &Node{ri: ri}, ri.Status()
}

func (n *Node) Status() error { return n.ri.Status() }
func (n *Node) reconcile(signed proto.SignedConfig, cfg *config.Config) error {
	nodeCfg, ok := getNodeConfig(n.ri.Config())
	if !ok {
		return fmt.Errorf("running instance config is wrong type")
	}
	if err := cfg.ValidateProxies(); err != nil {
		return err
	}
	nodeCfg.Config = cfg
	nodeCfg.signed = signed
	n.ri.Reconcile(nodeComponent(nodeCfg))
	return n.Status()
}

type nodeInstance struct {
	proxies  *proxies.Manager
	cfg      *config.Config
	nodeName string
	node     *config.Node
	n        *netopus.Node
	nsreg    *netns.Registry
	ri       *reconciler.RunningItem
	datadir  string
}

func (ni *nodeInstance) NewConfig(signed proto.SignedConfig) error {
	cfg, err := ParseAndCheckConfig(signed, ni.cfg.Global.AuthorizedKeys)
	if err != nil {
		return err
	}
	err = os.WriteFile(path.Join(ni.datadir, "config.yml"), signed.YAML, 0600)
	if err != nil {
		return fmt.Errorf("error writing config.yml: %w", err)
	}
	err = os.WriteFile(path.Join(ni.datadir, "config.sig"), signed.Signature, 0600)
	if err != nil {
		return fmt.Errorf("error writing config.sig: %w", err)
	}
	ni.n.UpdateConfig(proto.ConfigUpdate{SignedConfig: signed, Version: cfg.Global.LastUpdated})
	go func() {
		ctx, cancel := context.WithTimeout(ni.ri.Context(), 30*time.Second)
		defer cancel()
		err := ni.n.WaitForConfigConvergence(ctx)
		if err != nil {
			log.Errorf("timeout: configuration did not converge")
			// no return - we'll try to reconcile anyway since we have a valid command from the user
		}
		err = (&Node{ri: ni.ri}).reconcile(signed, cfg)
		if err != nil {
			log.Errorf("error applying new configuration: %s", err)
		}
	}()
	return nil
}

func parentNodeInstance(ri *reconciler.RunningItem) (*nodeInstance, error) {
	inst, ok := reconciler.InstanceOf[*nodeInstance](ri.Parent())
	if !ok {
		return nil, fmt.Errorf("parent node instance is unavailable")
	}
	return inst, nil
}

func startNode(nc nodeConfig, ctx context.Context, ri *reconciler.RunningItem, done func()) (*nodeInstance, error) {
	node, ok := nc.Nodes[nc.nodeName]
	if !ok {
		return nil, fmt.Errorf("invalid node name for config")
	}
	inst := &nodeInstance{
		cfg:      nc.Config,
		nodeName: nc.nodeName,
		node:     &node,
		nsreg:    &netns.Registry{},
		ri:       ri,
		datadir:  nc.datadir,
	}
	var err error
	inst.n, err = netopus.New(ctx, node.IP, nc.nodeName, netopus.Options{MTU: netopus.LeastMTU(node, 1500),
		OnConfig: func(signed proto.SignedConfig) {
			err := inst.NewConfig(signed)
			if err != nil {
				log.Warnf("error updating configuration: %s", err)
				return
			}
		}})
	if err != nil {
		return nil, err
	}
	inst.n.UpdateConfig(proto.ConfigUpdate{SignedConfig: nc.signed, Version: nc.Global.LastUpdated})
	inst.proxies = proxies.New(ctx, inst.n, func() *config.Config {
		cfg, ok := getNodeConfig(ri.Config())
		if !ok {
			return nil
		}
		return cfg.Config
	})
	go func() {
		<-ctx.Done()
		time.Sleep(time.Second)
		done()
	}()
	return inst, nil
}

func cpctlComponent(c config.CPCTL) reconciler.Component[config.CPCTL, any] {
	return reconciler.Component[config.CPCTL, any]{
		Config:   c,
		TypeName: "cpctl",
		StartFn: func(ctx context.Context, ri *reconciler.RunningItem, done func()) (any, error) {
			return startCPCTL(c, ctx, ri, done)
		},
	}
}

func startCPCTL(c config.CPCTL, ctx context.Context, ri *reconciler.RunningItem, done func()) (any, error) {
	parentInst, err := parentNodeInstance(ri)
	if err != nil {
		return nil, err
	}
	var sm jwt.SigningMethod
	{
		sm, err = ssh_jwt.SetupSigningMethod("connectopus", nil)
		if err != nil {
			return nil, fmt.Errorf("error initializing JWT signing method: %w", err)
		}
	}
	csrv := cpctl.Server{
		OOBNode: parentInst.n,
		Resolver: cpctl.Resolver{
			GetConfig: func() (*config.Config, proto.SignedConfig) {
				ncfg, ncOK := getNodeConfig(parentInst.ri.Config())
				if !ncOK {
					return nil, proto.SignedConfig{}
				}
				return ncfg.Config, ncfg.signed
			},
			GetStatus:           parentInst.n.Status,
			GetProxyStatus:      parentInst.proxies.Status,
			GetNsReg:            func() *netns.Registry { return parentInst.nsreg },
			GetReconcilerStatus: func() error { return parentInst.ri.Status() },
			UpdateNodeConfig:    parentInst.NewConfig,
		},
		SigningMethod: sm,
	}
	wg := sync.WaitGroup{}
	{
		li, err := parentInst.n.ListenOOB(ctx, ui_embed.ProxyPortNo)
		if err != nil {
			return nil, fmt.Errorf("error initializing cpctl proxy listener: %w", err)
		}
		wg.Add(1)
		go func() {
			<-ctx.Done()
			_ = li.Close()
			wg.Done()
		}()
		err = csrv.ServeHTTP(ctx, li)
		if err != nil {
			return nil, fmt.Errorf("error running cpctl proxy server: %w", err)
		}
	}
	if !c.NoSocket {
		socketFile, err := config.ExpandFilename(parentInst.nodeName, c.SocketFile)
		if err != nil {
			return nil, fmt.Errorf("error expanding socket filename: %w", err)
		}
		var li net.Listener
		li, err = csrv.ServeUnix(ctx, socketFile)
		if err != nil {
			return nil, fmt.Errorf("error running socket server: %w", err)
		}
		wg.Add(1)
		go func() {
			<-ctx.Done()
			_ = li.Close()
			wg.Done()
		}()
	}
	if c.Port != 0 {
		lc := net.ListenConfig{}
		li, err := lc.Listen(ctx, "tcp", fmt.Sprintf(":%d", c.Port))
		if err != nil {
			return nil, fmt.Errorf("error initializing cpctl web server: %w", err)
		}
		err = csrv.ServeHTTP(ctx, li)
		if err != nil {
			_ = li.Close()
			return nil, fmt.Errorf("error running cpctl web server: %w", err)
		}
		wg.Add(1)
		go func() {
			<-ctx.Done()
			_ = li.Close()
			wg.Done()
		}()
	}
	go func() {
		<-ctx.Done()
		wg.Wait()
		done()
	}()
	return nil, nil
}

func dnsComponent(d config.DNS) reconciler.Component[config.DNS, any] {
	return reconciler.Component[config.DNS, any]{
		Config:   d,
		TypeName: "dns",
		StartFn: func(ctx context.Context, ri *reconciler.RunningItem, done func()) (any, error) {
			return startDNS(d, ctx, ri, done)
		},
	}
}

func startDNS(d config.DNS, ctx context.Context, ri *reconciler.RunningItem, done func()) (any, error) {
	parentInst, err := parentNodeInstance(ri)
	if err != nil {
		return nil, err
	}
	if d.Disable {
		go func() {
			<-ctx.Done()
			done()
		}()
		return nil, nil
	}

	pc, err := parentInst.n.DialUDP(53, "", 0)
	if err != nil {
		return nil, fmt.Errorf("udp listener error: %w", err)
	}

	var li net.Listener
	li, err = parentInst.n.ListenTCP(53)
	if err != nil {
		_ = pc.Close()
		return nil, fmt.Errorf("tcp listener error: %w", err)
	}

	srv := dns.Server{
		Domain:     parentInst.cfg.Global.Domain,
		PacketConn: pc,
		Listener:   li,
		LookupIP:   parentInst.n.LookupIP,
		LookupName: parentInst.n.LookupName,
	}

	err = srv.Run(ctx)
	if err != nil {
		_ = pc.Close()
		_ = li.Close()
		return nil, err
	}

	go func() {
		<-ctx.Done()
		_ = pc.Close()
		_ = li.Close()
		done()
	}()

	return nil, nil
}

func backendComponent(b config.Params) reconciler.Component[config.Params, any] {
	return reconciler.Component[config.Params, any]{
		Config:   b,
		TypeName: "backend",
		StartFn: func(ctx context.Context, ri *reconciler.RunningItem, done func()) (any, error) {
			return startBackend(b, ctx, ri, done)
		},
	}
}

func startBackend(b config.Params, ctx context.Context, ri *reconciler.RunningItem, done func()) (any, error) {
	parentInst, err := parentNodeInstance(ri)
	if err != nil {
		return nil, err
	}
	backendType := b.StringOrDefault("type", "")
	backendCost, err := b.Float32OrDefault("cost", 0)
	if err != nil {
		return nil, fmt.Errorf("backend configuration error: %w", err)
	}
	err = backend_registry.RunBackend(ctx, parentInst.n, backendType, defaultCost(backendCost), b)
	if err != nil {
		return nil, fmt.Errorf("error initializing backend: %w", err)
	}
	go func() {
		<-ctx.Done()
		done()
	}()
	return nil, nil
}

func serviceComponent(s config.Service) reconciler.Component[config.Service, any] {
	return reconciler.Component[config.Service, any]{
		Config:   s,
		TypeName: "service",
		StartFn: func(ctx context.Context, ri *reconciler.RunningItem, done func()) (any, error) {
			return startService(s, ctx, ri, done)
		},
	}
}

func startService(s config.Service, ctx context.Context, ri *reconciler.RunningItem, done func()) (any, error) {
	parentInst, err := parentNodeInstance(ri)
	if err != nil {
		return nil, err
	}
	_, err = services.RunService(ctx, parentInst.n, s)
	if err != nil {
		return nil, fmt.Errorf("error initializing service: %w", err)
	}
	go func() {
		<-ctx.Done()
		done()
	}()
	return nil, nil
}

func proxyComponent(s config.Proxy) reconciler.Component[config.Proxy, any] {
	return reconciler.Component[config.Proxy, any]{
		Config:   s,
		TypeName: "proxy",
		StartFn: func(ctx context.Context, ri *reconciler.RunningItem, done func()) (any, error) {
			return startProxy(s, ctx, ri, done)
		},
	}
}

func startProxy(s config.Proxy, ctx context.Context, ri *reconciler.RunningItem, done func()) (any, error) {
	parentInst, err := parentNodeInstance(ri)
	if err != nil {
		return nil, err
	}
	return parentInst.proxies, parentInst.proxies.Start(ctx, s, done, ri.SetFailed)
}

func tunnelComponent(t config.Tunnel) reconciler.Component[config.Tunnel, any] {
	return reconciler.Component[config.Tunnel, any]{
		Config:   t,
		TypeName: "tundev",
		StartFn: func(ctx context.Context, ri *reconciler.RunningItem, done func()) (any, error) {
			return startTunnel(t, ctx, ri, done)
		},
	}
}

func startTunnel(t config.Tunnel, ctx context.Context, ri *reconciler.RunningItem, done func()) (any, error) {
	parentInst, err := parentNodeInstance(ri)
	if err != nil {
		return nil, err
	}
	tunLink, err := tun.New(ctx, t.DeviceName, t.IP, parentInst.cfg.Global.Subnet, parentInst.n.MTU())
	if err != nil {
		return nil, fmt.Errorf("error initializing tunnel: %w", err)
	}
	tunCh := tunLink.SubscribePackets()
	parentInst.n.AddExternalRoute(proto.ExternalRoute{Name: ri.Name(), Subnet: proto.NewHostOnlySubnet(t.IP), Cost: defaultCost(t.Cost), SendPacket: tunLink.SendPacket})
	parentInst.n.AddExternalName(ri.Name(), t.IP)
	go func() {
		for {
			select {
			case <-ctx.Done():
				parentInst.n.RemoveExternalName(ri.Name())
				parentInst.n.RemoveExternalRoute(ri.Name())
				done()
				return
			case packet := <-tunCh:
				_ = parentInst.n.SendPacket(packet)
			}
		}
	}()
	return nil, nil
}

type namespaceInstance struct {
	ni *nodeInstance
	ns *netns.Link
}

func namespaceComponent(nc config.Namespace) reconciler.Component[config.Namespace, *namespaceInstance] {
	return reconciler.Component[config.Namespace, *namespaceInstance]{
		Config:   nc,
		TypeName: "namespace",
		Equal: func(old, cur config.Namespace) bool {
			return old.IP == cur.IP && old.Cost == cur.Cost
		},
		StartFn: func(ctx context.Context, ri *reconciler.RunningItem, done func()) (*namespaceInstance, error) {
			return startNamespace(nc, ctx, ri, done)
		},
		ChildrenFn: func(nc config.Namespace) map[string]reconciler.ConfigItem {
			children := make(map[string]reconciler.ConfigItem)
			for name, svc := range nc.Services {
				children[name] = namespaceServiceComponent(namespaceServiceConfig{
					command: svc.Command,
				})
			}
			return children
		},
	}
}

func startNamespace(nc config.Namespace, ctx context.Context, ri *reconciler.RunningItem, done func()) (*namespaceInstance, error) {
	parentInst, err := parentNodeInstance(ri)
	if err != nil {
		return nil, err
	}
	ns, err := netns.New(ctx, nc.IP, parentInst.cfg.Global.Domain, parentInst.n.IP().String(), netns.Options{MTU: parentInst.n.MTU()})
	if err != nil {
		return nil, fmt.Errorf("error initializing namespace: %w", err)
	}
	nsCh := ns.SubscribePackets()
	parentInst.n.AddExternalRoute(proto.ExternalRoute{Name: ri.Name(), Subnet: proto.NewHostOnlySubnet(nc.IP), Cost: defaultCost(nc.Cost), SendPacket: ns.SendPacket})
	parentInst.n.AddExternalName(ri.Name(), nc.IP)
	parentInst.nsreg.Add(ri.Name(), ns.PID())
	go func() {
		for {
			select {
			case <-ctx.Done():
				ns.UnsubscribePackets(nsCh)
				parentInst.nsreg.Remove(ri.Name())
				parentInst.n.RemoveExternalName(ri.Name())
				parentInst.n.RemoveExternalRoute(ri.Name())
				done()
				return
			case packet := <-nsCh:
				_ = parentInst.n.SendPacket(packet)
			}
		}
	}()
	return &namespaceInstance{
		ni: parentInst,
		ns: ns,
	}, nil
}

type namespaceServiceConfig struct {
	command string
}

func namespaceServiceComponent(nsc namespaceServiceConfig) reconciler.Component[namespaceServiceConfig, any] {
	return reconciler.Component[namespaceServiceConfig, any]{
		Config:   nsc,
		TypeName: "namespace_service",
		StartFn: func(ctx context.Context, ri *reconciler.RunningItem, done func()) (any, error) {
			return startNamespaceService(nsc, ctx, ri, done)
		},
	}
}

func startNamespaceService(nsc namespaceServiceConfig, ctx context.Context, ri *reconciler.RunningItem, done func()) (any, error) {
	parentInst, ok := reconciler.InstanceOf[*namespaceInstance](ri.Parent())
	if !ok {
		return nil, fmt.Errorf("parent namespace instance is unavailable")
	}
	var stderrPipe io.ReadCloser
	cmd, err := parentInst.ns.RunInNamespace(ctx, nsc.command, func(c *exec.Cmd) error {
		var err error
		stderrPipe, err = c.StderrPipe()
		return err
	})
	if err != nil {
		return nil, fmt.Errorf("error running command: %w", err)
	}
	go func() {
		r := bufio.NewReader(stderrPipe)
		for {
			s, err := r.ReadString('\n')
			if ctx.Err() != nil {
				return
			}
			if err != nil {
				return
			}
			log.Warnf("%s wrote to stderr: %s", ri.QualifiedName(), s)
		}
	}()
	go func() {
		err := cmd.Wait()
		if err != nil && ctx.Err() == nil {
			log.Errorf("%s exited unexpectedly: %s", ri.QualifiedName(), err)
			ri.SetFailed(err)
		}
		done()
	}()
	return nil, nil
}

func defaultCost(cost float32) float32 {
	if cost <= 0 {
		return 1.0
	}
	return cost
}
