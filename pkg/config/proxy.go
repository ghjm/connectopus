package config

import (
	"fmt"
	"net"
	"strconv"
	"strings"
)

func (p Proxy) Datagram() bool { return p.Network == "udp" || p.Network == "mesh-udp" }

func (c *Config) ValidateProxies() error {
	for name, node := range c.Nodes {
		seen := make(map[[2]string]bool)
		for _, p := range node.Proxies {
			key := [2]string{p.Role, p.Label}
			if seen[key] {
				return fmt.Errorf("node %s: duplicate %s proxy %q", name, p.Role, p.Label)
			}
			seen[key] = true
			if err := p.validate(node); err != nil {
				return fmt.Errorf("node %s proxy %q: %w", name, p.Label, err)
			}
		}
	}
	return nil
}

func (p Proxy) validate(node Node) error {
	if strings.TrimSpace(p.Label) == "" || len(p.Label) > 255 {
		return fmt.Errorf("label must contain 1 to 255 bytes")
	}
	if p.Role != "listen" && p.Role != "dial" {
		return fmt.Errorf("unknown role %q", p.Role)
	}
	switch p.Network {
	case "unix":
		if p.Address == "" || strings.ContainsRune(p.Address, 0) {
			return fmt.Errorf("invalid Unix socket path")
		}
		return nil
	case "tcp", "udp", "mesh-tcp", "mesh-udp":
	default:
		return fmt.Errorf("unknown network %q", p.Network)
	}
	host, port, err := net.SplitHostPort(p.Address)
	if err != nil {
		return err
	}
	if n, err := strconv.ParseUint(port, 10, 16); err != nil || n == 0 {
		return fmt.Errorf("invalid port %q", port)
	}
	if host == "" && p.Role == "dial" {
		return fmt.Errorf("missing destination host")
	}
	if strings.HasPrefix(p.Network, "mesh-") {
		ip := net.ParseIP(host)
		if ip == nil || ip.To4() != nil {
			return fmt.Errorf("expected mesh IPv6 address")
		}
		if p.Role == "listen" && !ip.Equal(net.IP(node.Address)) {
			return fmt.Errorf("mesh listener must use node address")
		}
	}
	return nil
}
