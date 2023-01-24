package cpctl

import (
	"bytes"
	"context"
	"github.com/99designs/gqlgen/graphql"
	"github.com/ghjm/connectopus/pkg/config"
	"github.com/ghjm/connectopus/pkg/links/netns"
	"github.com/ghjm/connectopus/pkg/proto"
	"github.com/ghjm/connectopus/pkg/proxies"
	"github.com/google/uuid"
	"gopkg.in/yaml.v3"
	"slices"
	"time"
)

type Resolver struct {
	GetProxyStatus      func() []proxies.Status
	GetConfig           func() *config.Config
	GetNetopus          func() proto.Netopus
	GetNsReg            func() *netns.Registry
	GetReconcilerStatus func() error
	UpdateNodeConfig    func([]byte, []byte) error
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
	c := r.GetConfig()
	ns := r.GetNetopus().Status()
	stat := &Status{
		Name: ns.Name,
		Addr: ns.Addr.String(),
		Global: &StatusGlobal{
			Domain:            c.Global.Domain,
			Subnet:            c.Global.Subnet.String(),
			ConfigLastUpdated: c.Global.LastUpdated,
		},
	}
	for _, key := range c.Global.AuthorizedKeys {
		stat.Global.AuthorizedKeys = append(stat.Global.AuthorizedKeys, key.String())
	}
	for routerNode, routerRoutes := range ns.RouterNodes {
		rn := &StatusNode{
			Addr:  routerNode,
			Name:  ns.AddrToName[routerNode],
			Conns: nil,
		}
		rn.Conns = make([]*StatusNodeConn, 0)
		for node, cost := range routerRoutes {
			rn.Conns = append(rn.Conns, &StatusNodeConn{
				Subnet: node,
				Cost:   float64(cost),
			})
		}
		slices.SortFunc(rn.Conns, func(a, b *StatusNodeConn) int {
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
			Addr:      sessAddr,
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
	cfg := r.GetConfig()
	var yamlCfg bytes.Buffer
	yamlEncoder := yaml.NewEncoder(&yamlCfg)
	yamlEncoder.SetIndent(2)
	err := yamlEncoder.Encode(cfg)
	if err != nil {
		return nil, err
	}
	return &ConfigResult{
		Yaml: yamlCfg.String(),
	}, nil
}

func (r *Resolver) UpdateConfig(_ context.Context, config ConfigUpdateInput) (*ConfigUpdateResult, error) {
	err := r.UpdateNodeConfig([]byte(config.Yaml), []byte(config.Signature))
	if err != nil {
		return nil, err
	}
	return &ConfigUpdateResult{
		MutationID: uuid.NewString(),
	}, nil
}
