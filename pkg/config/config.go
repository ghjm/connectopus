package config

import (
	"fmt"
	"github.com/ghjm/connectopus/pkg/proto"
	"gopkg.in/yaml.v3"
	"io/fs"
	"os"
	"path"
	"time"
)

type Config struct {
	Global Global          `yaml:"global"`
	Nodes  map[string]Node `yaml:"nodes"`
}

type Global struct {
	Domain         string                       `yaml:"domain"`
	Subnet         proto.Subnet                 `yaml:"subnet"`
	AuthorizedKeys []proto.MarshalablePublicKey `yaml:"authorized_keys"`
	LastUpdated    time.Time                    `yaml:"last_updated,omitempty"`
}

type Node struct {
	IP         proto.IP             `yaml:"address"`
	Backends   map[string]Params    `yaml:"backends,omitempty"`
	Services   map[string]Service   `yaml:"services,omitempty"`
	Proxies    []Proxy              `yaml:"proxies,omitempty"`
	Tunnels    map[string]Tunnel    `yaml:"tun_devs,omitempty"`
	Namespaces map[string]Namespace `yaml:"namespaces,omitempty"`
	CPCTL      CPCTL                `yaml:"cpctl,omitempty"`
	DNS        DNS                  `yaml:"dns,omitempty"`
}

type Service struct {
	Port    int    `yaml:"port"`
	Command string `yaml:"command"`
}

type Proxy struct {
	Label   string `yaml:"label"`
	Role    string `yaml:"role"`
	Network string `yaml:"network"`
	Address string `yaml:"address"`
}

type Tunnel struct {
	DeviceName string   `yaml:"device"`
	IP         proto.IP `yaml:"address"`
	Cost       float32  `yaml:"cost,omitempty"`
}

type Namespace struct {
	IP       proto.IP                    `yaml:"address"`
	Cost     float32                     `yaml:"cost,omitempty"`
	Services map[string]NamespaceService `yaml:"services,omitempty"`
}

type NamespaceService struct {
	Command string `yaml:"command"`
}

type CPCTL struct {
	SocketFile string `yaml:"socket_file,omitempty"`
	NoSocket   bool   `yaml:"no_socket,omitempty"`
	Port       int    `yaml:"port,omitempty"`
}

type DNS struct {
	Disable bool `yaml:"disable,omitempty"`
}

func ExpandFilename(nodeName, filename string) (string, error) {
	if path.IsAbs(filename) {
		return filename, nil
	}
	if filename == "" {
		filename = "cpctl.sock"
	}
	ucd, err := os.UserConfigDir()
	if err != nil {
		return "", err
	}
	return path.Join(ucd, "connectopus", nodeName, filename), nil
}

func FindDataDirs(nodeName string) ([]string, error) {
	ucd, err := os.UserConfigDir()
	if err != nil {
		return nil, err
	}
	basePath := path.Join(ucd, "connectopus")
	if nodeName != "" {
		dirName := path.Join(basePath, nodeName)
		_, err = os.Stat(dirName)
		if err != nil {
			return nil, fmt.Errorf("could not open data dir: %w", err)
		}
		return []string{dirName}, nil
	}
	var files []fs.DirEntry
	files, err = os.ReadDir(basePath)
	if err != nil {
		return nil, err
	}
	var fileList []string
	for _, file := range files {
		if file.IsDir() {
			fileList = append(fileList, path.Join(basePath, file.Name()))
		}
	}
	return fileList, nil
}

func (c *Config) Unmarshal(data []byte) error {
	if err := yaml.Unmarshal(data, c); err != nil {
		return err
	}
	return c.ValidateProxies()
}

func (c *Config) Marshal() ([]byte, error) {
	return yaml.Marshal(c)
}

func (c *Config) Load(filename string) error {
	data, err := os.ReadFile(filename)
	if err != nil {
		return err
	}
	return c.Unmarshal(data)
}

func (c *Config) Save(filename string) error {
	data, err := c.Marshal()
	if err != nil {
		return err
	}
	return os.WriteFile(filename, data, 0600)
}
