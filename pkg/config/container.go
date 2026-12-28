package config

import (
	"fmt"
	"net"
	"path"
	"regexp"
	"strings"

	"github.com/ghjm/connectopus/pkg/proto"
	"gopkg.in/yaml.v3"
)

type Container struct {
	IP          proto.IP                    `yaml:"address"`
	Image       string                      `yaml:"image"`
	Environment map[string]EnvironmentValue `yaml:"environment,omitempty"`
	Volumes     []Volume                    `yaml:"volumes,omitempty"`
	Command     []string                    `yaml:"command,omitempty"`
	Entrypoint  Entrypoint                  `yaml:"entrypoint,omitempty"`
	Memory      string                      `yaml:"memory,omitempty"`
	CPUs        string                      `yaml:"cpus,omitempty"`
	Restart     string                      `yaml:"restart,omitempty"`
}

type Entrypoint []string

// IsZero keeps an explicit [] in YAML so Podman clears the image entrypoint.
func (e Entrypoint) IsZero() bool { return e == nil }

type Volume struct {
	Name string  `yaml:"name"`
	Path string  `yaml:"path"`
	UID  *uint32 `yaml:"uid,omitempty"`
	GID  *uint32 `yaml:"gid,omitempty"`
}

type EnvironmentValue struct {
	Value string `yaml:"-"`
	Type  string `yaml:"type"`
	Name  string `yaml:"name"`
}

type environmentSource EnvironmentValue

func (v *EnvironmentValue) UnmarshalYAML(n *yaml.Node) error {
	*v = EnvironmentValue{}
	if n.Kind == yaml.ScalarNode {
		return n.Decode(&v.Value)
	}
	if err := n.Decode((*environmentSource)(v)); err != nil {
		return err
	}
	if v.Type != "podman-secret" || v.Name == "" || strings.ContainsAny(v.Name, ",=\x00") {
		return fmt.Errorf("invalid environment source at line %d", n.Line)
	}
	return nil
}

func (v EnvironmentValue) MarshalYAML() (any, error) {
	if v.Type == "" {
		return v.Value, nil
	}
	return environmentSource(v), nil
}

var containerName = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?$`)
var volumeName = regexp.MustCompile(`^[A-Za-z0-9_][A-Za-z0-9._-]*$`)

func (c *Config) ValidateContainers() error {
	for node, n := range c.Nodes {
		for name, w := range n.Containers {
			if !containerName.MatchString(name) {
				return fmt.Errorf("invalid container name %q", name)
			}
			if err := w.validate(); err != nil {
				return fmt.Errorf("container %s.%s: %w", name, node, err)
			}
		}
	}
	return nil
}

func (c Container) validate() error {
	if len(c.IP) != net.IPv6len || net.IP(c.IP).To4() != nil || net.IP(c.IP).IsUnspecified() {
		return fmt.Errorf("expected IPv6 address")
	}
	if c.Image == "" || strings.HasPrefix(c.Image, "-") || strings.ContainsAny(c.Image, " \t\n") {
		return fmt.Errorf("invalid image")
	}
	switch c.Restart {
	case "", "always", "on-failure", "never":
	default:
		return fmt.Errorf("invalid restart policy %q", c.Restart)
	}
	for k := range c.Environment {
		if k == "" || strings.ContainsAny(k, ",=\x00") {
			return fmt.Errorf("invalid environment key %q", k)
		}
	}
	seen := map[string]bool{"/etc/resolv.conf": true}
	for _, v := range c.Volumes {
		if !volumeName.MatchString(v.Name) || !path.IsAbs(v.Path) || path.Clean(v.Path) != v.Path || strings.ContainsAny(v.Path, ":\x00") || seen[v.Path] || seen[v.Name] {
			return fmt.Errorf("invalid or duplicate volume %q at %q", v.Name, v.Path)
		}
		seen[v.Name], seen[v.Path] = true, true
	}
	return nil
}
