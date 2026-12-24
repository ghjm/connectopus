package config

import (
	"github.com/ghjm/connectopus/pkg/proto"
	"testing"
)

func TestParams(t *testing.T) {
	p := Params{"v4": "127.0.0.1", "peer": "[fd00::1]:65535", "host": "example.invalid:80", "bad": "65536"}
	if _, err := p.RequireIP("missing"); err == nil {
		t.Fatal("accepted missing IP")
	}
	if _, err := p.RequirePort("bad"); err == nil {
		t.Fatal("accepted invalid port")
	}
	if _, err := p.IPOrDefault("bad", ""); err == nil {
		t.Fatal("ignored malformed IP")
	}
	ip := proto.ParseIP("127.0.0.1")
	if got, err := p.IPOrDefault("missing", ip); err != nil || got != ip {
		t.Fatal(got, err)
	}
	if got, err := p.RequireIP("v4"); err != nil || got != ip || len(got) != 4 {
		t.Fatal(got, err)
	}
	if hp, err := p.RequireHostPort("host"); err != nil || hp.Host != "example.invalid" {
		t.Fatal(hp, err)
	}
	hp, err := p.RequireHostPort("peer")
	if err != nil {
		t.Fatal(err)
	}
	if got, err := hp.Resolve(t.Context()); err != nil || got.IP != proto.ParseIP("fd00::1") || got.Port != 65535 {
		t.Fatal(got, err)
	}
}
