package cpctl

import (
	"context"
	"github.com/99designs/gqlgen/graphql"
	"github.com/ghjm/connectopus/pkg/config"
	"github.com/ghjm/connectopus/pkg/containers"
	"github.com/ghjm/connectopus/pkg/links/netns"
	"github.com/ghjm/connectopus/pkg/proto"
	"github.com/ghjm/connectopus/pkg/proxies"
	"github.com/google/uuid"

	"slices"
	"time"
)

type Resolver struct {
	Workloads           *containers.Manager
	GetProxyStatus      func() []proxies.Status
	GetConfig           func() (*config.Config, proto.SignedConfig)
	GetStatus           func() *proto.Status
	GetNsReg            func() *netns.Registry
	GetReconcilerStatus func() error
	UpdateNodeConfig    func(proto.SignedConfig) error
}

func (r *Resolver) Query() QueryResolver {
	return r
}

func (r *Resolver) Netns(_ context.Context, filter *NetnsFilter) ([]*NetnsResult, error) {
	var nspid []netns.NamePID
	nsReg := r.GetNsReg()
	if nsReg != nil {
		if filter == nil || filter.Name == nil {
			nspid = nsReg.GetAll()
		} else {
			nsp, err := nsReg.Get(*filter.Name)
			if err == nil {
				nspid = []netns.NamePID{{Name: *filter.Name, PID: nsp}}
			}
		}
	}
	nsr := make([]*NetnsResult, 0, len(nspid))
	for _, np := range nspid {
		nsr = append(nsr, &NetnsResult{np.Name, np.PID})
	}
	return nsr, nil
}

func (r *Resolver) Status(ctx context.Context) (*Status, error) {
	c, _ := r.GetConfig()
	ns := r.GetStatus()
	stat := &Status{
		Name: ns.Name,
		Addr: ns.IP.String(),
		Global: &StatusGlobal{
			Domain:            c.Global.Domain,
			Subnet:            c.Global.Subnet.String(),
			ConfigLastUpdated: c.Global.LastUpdated,
		},
	}
	for _, key := range c.Global.AuthorizedKeys {
		stat.Global.AuthorizedKeys = append(stat.Global.AuthorizedKeys, key.String())
	}
	for routerNode, routerRoutes := range ns.RoutingNodes {
		rn := &StatusNode{
			Addr:        routerNode.String(),
			Name:        ns.IPToName[routerNode],
			Connections: make([]*StatusNodeConnection, 0, len(routerRoutes)),
		}

		for node, cost := range routerRoutes {
			rn.Connections = append(rn.Connections, &StatusNodeConnection{
				Subnet: node.String(),
				Cost:   float64(cost),
			})
		}
		slices.SortFunc(rn.Connections, func(a, b *StatusNodeConnection) int {
			if a.Subnet < b.Subnet {
				return -1
			}
			if a.Subnet > b.Subnet {
				return 1
			}
			return 0
		})
		stat.Nodes = append(stat.Nodes, rn)
	}
	slices.SortFunc(stat.Nodes, func(a, b *StatusNode) int {
		if a.Addr < b.Addr {
			return -1
		}
		if a.Addr > b.Addr {
			return 1
		}
		return 0
	})
	for sessAddr, sessStatus := range ns.Sessions {
		stat.Sessions = append(stat.Sessions, &StatusSession{
			Addr:      sessAddr.String(),
			Connected: sessStatus.Connected,
			ConnStart: sessStatus.ConnStart.Format(time.RFC3339),
		})
	}
	slices.SortFunc(stat.Sessions, func(a, b *StatusSession) int {
		if a.Addr < b.Addr {
			return -1
		}
		if a.Addr > b.Addr {
			return 1
		}
		return 0
	})
	if r.GetProxyStatus != nil && graphql.FieldRequested(ctx, "proxies") {
		for _, p := range r.GetProxyStatus() {
			stat.Proxies = append(stat.Proxies, &StatusProxy{Label: p.Label, Role: p.Role, Network: p.Network, Address: p.Address, Active: p.Active, SelectedDialer: p.SelectedDialer, Draining: p.Draining})
		}
	}
	return stat, nil
}

func (r *Resolver) Mutation() MutationResolver {
	return r
}

func (r *Resolver) Config(_ context.Context) (*ConfigResult, error) {
	_, signed := r.GetConfig()
	return &ConfigResult{Yaml: string(signed.YAML), Signature: string(signed.Signature)}, nil
}

func (r *Resolver) UpdateConfig(_ context.Context, config ConfigUpdateInput) (*ConfigUpdateResult, error) {
	err := r.UpdateNodeConfig(proto.SignedConfig{YAML: []byte(config.Yaml), Signature: []byte(config.Signature)})
	if err != nil {
		return nil, err
	}
	return &ConfigUpdateResult{
		MutationID: uuid.NewString(),
	}, nil
}

func (r *Resolver) Containers(context.Context) ([]*ContainerStatus, error) {
	result := []*ContainerStatus{}
	for _, s := range r.Workloads.Status() {
		result = append(result, &ContainerStatus{Name: s.Name, Address: s.Address, State: s.State, Image: s.Image, ImageID: s.ImageID, LastError: s.LastError, Restarts: s.Restarts})
	}
	return result, nil
}

func (r *Resolver) ContainerLogs(ctx context.Context, name string) (string, error) {
	return r.Workloads.Logs(ctx, name)
}

func (r *Resolver) PullContainer(_ context.Context, name string) (bool, error) {
	err := r.Workloads.Pull(name)
	return err == nil, err
}

func (r *Resolver) RestartContainer(_ context.Context, name string) (bool, error) {
	err := r.Workloads.Restart(name)
	return err == nil, err
}
