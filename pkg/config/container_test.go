package config

import (
	"reflect"
	"strings"
	"testing"
)

const containerYAML = `nodes:
  foo:
    address: fd00::1
    host_interfaces:
      host: {device: ctun, address: "fd00::2"}
    containers:
      web:
        address: fd00::3
        image: docker.io/library/alpine:latest
        entrypoint: [sh, -c]
        command: ["echo hello"]
        cpus: 1.5
        memory: 32m
        restart: on-failure
        environment:
          PORT: "8080"
          PASSWORD: {type: podman-secret, name: web-password}
        volumes:
          - {name: files, path: /data, uid: 0, gid: 42}
`

func TestContainerRoundTrip(t *testing.T) {
	var c, rebuilt Config
	if err := c.Unmarshal([]byte(containerYAML)); err != nil {
		t.Fatal(err)
	}
	node := c.Nodes["foo"]
	web := node.Containers["web"]
	if node.HostInterfaces["host"].DeviceName != "ctun" || web.CPUs != "1.5" || web.Environment["PASSWORD"].Name != "web-password" || web.Environment["PORT"].Value != "8080" || *web.Volumes[0].UID != 0 {
		t.Fatal("unexpected workload", node)
	}
	signed, err := c.Marshal()
	if err != nil {
		t.Fatal(err)
	}
	if err = rebuilt.Unmarshal(signed); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(c.Nodes, rebuilt.Nodes) {
		t.Fatalf("round trip failed:\n%s", signed)
	}
}

func TestEntrypointRoundTrip(t *testing.T) {
	for _, tc := range []struct {
		field string
		want  []string
	}{
		{"", nil},
		{"entrypoint: []", []string{}},
		{"entrypoint: [sh, -c]", []string{"sh", "-c"}},
	} {
		var c, rebuilt Config
		if err := c.Unmarshal([]byte(strings.Replace(containerYAML, "entrypoint: [sh, -c]", tc.field, 1))); err != nil {
			t.Fatal(err)
		}
		data, err := c.Marshal()
		if err != nil {
			t.Fatal(err)
		}
		if err := rebuilt.Unmarshal(data); err != nil {
			t.Fatal(err)
		}
		if got := []string(rebuilt.Nodes["foo"].Containers["web"].Entrypoint); !reflect.DeepEqual(got, tc.want) {
			t.Errorf("%q: got %#v, want %#v", tc.field, got, tc.want)
		}
	}
}

func TestInvalidContainer(t *testing.T) {
	for from, to := range map[string]string{
		"web:": "../web:", "fd00::3": "0.0.0.0", "image:": "omitted:", "podman-secret": "unknown", "on-failure": "sometimes",
		"name: files": "name: ..", "path: /data": "path: /data:ro", "web-password": "'web-password,type=mount'",
	} {
		if err := new(Config).Unmarshal([]byte(strings.Replace(containerYAML, from, to, 1))); err == nil {
			t.Errorf("accepted %s", to)
		}
	}
}
