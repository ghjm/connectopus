package config

import "testing"

func TestProxyConfig(t *testing.T) {
	const base = `nodes:
  node:
    address: fd00::1
    proxies:
      - {label: web, role: listen, network: tcp, address: "127.0.0.1:8080"}
`
	var c Config
	if err := c.Unmarshal([]byte(base + "      - {label: web, role: dial, network: unix, address: /run/web.sock}\n")); err != nil {
		t.Fatal(err)
	}
	for _, entry := range []string{
		"label: web, role: listen, network: udp, address: ':1234'",
		"label: web, role: dial, network: bad, address: ':80'",
		"label: web, role: dial, network: tcp, address: 'localhost:65536'",
		"label: web, role: dial, network: tcp, address: ':80'",
		"label: x, role: listen, network: mesh-udp, address: '[fd00::2]:53'",
		"label: '', role: dial, network: unix, address: /tmp/web",
		"label: x, role: foo, network: unix, address: /tmp/web",
	} {
		if err := new(Config).Unmarshal([]byte(base + "      - {" + entry + "}\n")); err == nil {
			t.Errorf("accepted %s", entry)
		}
	}
}
