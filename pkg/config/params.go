package config

import (
	"context"
	"fmt"
	"github.com/ghjm/connectopus/pkg/proto"
	"net"
	"strconv"
)

type Params map[string]string

func (p Params) RequireIP(name string) (proto.IP, error) {
	host, ok := p[name]
	if !ok {
		return "", fmt.Errorf("missing parameter: %s", name)
	}
	ip := proto.ParseIP(host)
	if ip == "" {
		return "", fmt.Errorf("invalid IP address: %s", host)
	}
	return ip, nil
}

func (p Params) RequirePort(name string) (uint16, error) {
	valStr, ok := p[name]
	if !ok {
		return 0, fmt.Errorf("missing parameter: %s", name)
	}
	val, err := strconv.ParseUint(valStr, 10, 16)
	if err != nil {
		return 0, fmt.Errorf("error parsing %s: %w", name, err)
	}
	// #nosec G115
	return uint16(val), nil
}

func (p Params) IPOrDefault(name string, fallback proto.IP) (proto.IP, error) {
	if _, ok := p[name]; !ok {
		return fallback, nil
	}
	return p.RequireIP(name)
}

type HostPort struct {
	Host string
	Port uint16
}

type Endpoint struct {
	IP   proto.IP
	Port uint16
}

func (p Params) RequireHostPort(name string) (HostPort, error) {
	peer, ok := p[name]
	if !ok {
		return HostPort{}, fmt.Errorf("missing parameter: %s", name)
	}
	host, service, err := net.SplitHostPort(peer)
	if err != nil {
		return HostPort{}, fmt.Errorf("error parsing %s: %w", name, err)
	}
	if host == "" {
		return HostPort{}, fmt.Errorf("missing host in %s", name)
	}
	port, err := strconv.ParseUint(service, 10, 16)
	if err != nil {
		return HostPort{}, fmt.Errorf("error parsing %s: %w", name, err)
	}
	return HostPort{Host: host, Port: uint16(port)}, nil
}

func (hp HostPort) Resolve(ctx context.Context) (Endpoint, error) {
	ip := proto.ParseIP(hp.Host)
	if ip == "" {
		addrs, err := net.DefaultResolver.LookupNetIP(ctx, "ip", hp.Host)
		if err != nil {
			return Endpoint{}, err
		}
		if len(addrs) == 0 {
			return Endpoint{}, fmt.Errorf("no addresses for %s", hp.Host)
		}
		ip = proto.IP(addrs[0].Unmap().AsSlice())
	}
	return Endpoint{IP: ip, Port: hp.Port}, nil
}

func (p Params) StringOrDefault(name string, defaultValue string) string {
	valStr, ok := p[name]
	if !ok {
		return defaultValue
	}
	return valStr
}

func (p Params) BoolOrDefault(name string, defaultValue bool) (bool, error) {
	valStr, ok := p[name]
	if !ok {
		return defaultValue, nil
	}
	val, err := strconv.ParseBool(valStr)
	if err != nil {
		return false, fmt.Errorf("error parsing %s: %w", name, err)
	}
	return val, nil
}

func (p Params) Float32OrDefault(name string, defaultValue float32) (float32, error) {
	valStr, ok := p[name]
	if !ok {
		return defaultValue, nil
	}
	val, err := strconv.ParseFloat(valStr, 32)
	if err != nil {
		return 0, fmt.Errorf("error parsing %s: %w", name, err)
	}
	return float32(val), nil
}
