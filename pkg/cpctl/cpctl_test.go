//go:build !windows

package cpctl

import (
	"context"
	"crypto/rand"
	"crypto/rsa"
	"errors"
	"github.com/ghjm/connectopus/pkg/config"
	"github.com/ghjm/connectopus/pkg/containers"
	"github.com/ghjm/connectopus/pkg/links/netns"
	"github.com/ghjm/connectopus/pkg/proto"
	"github.com/ghjm/connectopus/pkg/proxies"
	"github.com/ghjm/golib/pkg/ssh_jwt"
	"github.com/golang-jwt/jwt/v4"
	"go.uber.org/goleak"
	"golang.org/x/crypto/ssh"
	"golang.org/x/crypto/ssh/agent"
	"os"
	"path/filepath"
	"runtime"
	"testing"
	"time"
)

func TestCpctl(t *testing.T) {
	defer goleak.VerifyNone(t, goleak.IgnoreCurrent())
	f, err := os.CreateTemp("", "temp_cpctl_*.sock")
	if err != nil {
		t.Fatal(err)
	}
	fn := f.Name()
	ctx, cancel := context.WithCancel(context.Background())
	defer func() {
		cancel()
		time.Sleep(50 * time.Millisecond)
		_ = os.Remove(fn)
	}()
	var privateKey *rsa.PrivateKey
	privateKey, err = rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	var publicKey ssh.PublicKey
	publicKey, err = ssh.NewPublicKey(&privateKey.PublicKey)
	if err != nil {
		t.Fatal(err)
	}
	a := agent.NewKeyring()
	err = a.Add(agent.AddedKey{PrivateKey: privateKey})
	if err != nil {
		t.Fatal(err)
	}
	mpk := proto.MarshalablePublicKey{
		PublicKey: publicKey,
		Comment:   "",
	}
	var sm jwt.SigningMethod
	sm, err = ssh_jwt.SetupSigningMethod("connectopus", nil)
	if err != nil {
		t.Fatal("error initializing JWT signing method: %w", err)
	}
	r := Server{
		Resolver: Resolver{
			Workloads: &containers.Manager{},
			GetConfig: func() (*config.Config, proto.SignedConfig) {
				return &config.Config{
					Global: config.Global{
						AuthorizedKeys: []proto.MarshalablePublicKey{mpk},
						LastUpdated:    time.Now(),
					},
				}, proto.SignedConfig{YAML: []byte("# original\n"), Signature: []byte("signature")}
			},
			GetStatus: func() *proto.Status { return &proto.Status{} },
			GetProxyStatus: func() []proxies.Status {
				return []proxies.Status{{Proxy: config.Proxy{Label: "web", Role: "listen", Network: "tcp", Address: "localhost:8080"}, Active: 3, SelectedDialer: "next"}}
			},
			GetNsReg: func() *netns.Registry { return nil },
		},
		SigningMethod: sm,
	}
	err = os.Remove(fn)
	if err != nil {
		t.Fatal(err)
	}
	_, err = r.ServeUnix(ctx, fn)
	if err != nil {
		t.Fatal(err)
	}
	var tok string
	tok, err = GenTokenFromAgent(a, mpk.String(), "")
	if err != nil {
		t.Fatal(err)
	}
	var c *Client
	c, err = NewSocketClient(fn, "", tok, "")
	if err != nil {
		t.Fatal(err)
	}
	cfg, err := c.GetConfig(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Config.Yaml != "# original\n" || cfg.Config.Signature != "signature" {
		t.Fatalf("unexpected signed config: %+v", cfg)
	}
	status, err := c.GetStatus(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if p := status.Status.Proxies; len(p) != 1 || p[0].Active != 3 || p[0].SelectedDialer != "next" || p[0].Label != "web" {
		t.Fatalf("unexpected proxies %+v", p)
	}
	if list, err := c.ListContainers(ctx); err != nil || len(list.Containers) != 0 {
		t.Fatalf("containers: %v %v", list, err)
	}
	if _, err := c.RestartContainer(ctx, "missing"); err == nil {
		t.Fatal("restarted missing workload")
	}
	if _, err := c.PullContainer(ctx, "missing"); err == nil {
		t.Fatal("pulled missing workload")
	}
	if _, err := c.ContainerLogs(ctx, "missing"); err == nil {
		t.Fatal("retrieved logs for missing workload")
	}
	_, err = c.ListNamespaces(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
}

func TestFindUniqueSocket(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("uses XDG_CONFIG_HOME")
	}
	dir := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", dir)
	t.Setenv("CPCTL_SOCK", "")
	if _, err := FindUniqueSocket(""); !errors.Is(err, ErrNoNode) {
		t.Fatal(err)
	}
	for _, node := range []string{"one", "two"} {
		path := filepath.Join(dir, "connectopus", node, "cpctl.sock")
		if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, nil, 0600); err != nil {
			t.Fatal(err)
		}
		if got, err := FindUniqueSocket(node); err != nil || got != path {
			t.Fatal(got, err)
		}
	}
	if _, err := FindUniqueSocket(""); !errors.Is(err, ErrMultipleNode) {
		t.Fatal(err)
	}
}
