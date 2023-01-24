//go:build !windows

package cpctl

import (
	"context"
	"crypto/rand"
	"crypto/rsa"
	"github.com/ghjm/connectopus/pkg/config"
	"github.com/ghjm/connectopus/pkg/links/netns"
	"github.com/ghjm/connectopus/pkg/proto"
	"github.com/ghjm/connectopus/pkg/proxies"
	"github.com/ghjm/golib/pkg/ssh_jwt"
	"github.com/golang-jwt/jwt/v4"
	"go.uber.org/goleak"
	"golang.org/x/crypto/ssh"
	"golang.org/x/crypto/ssh/agent"
	"os"
	"testing"
	"time"
)

type statusNode struct{ proto.Netopus }

func (statusNode) Status() *proto.Status { return &proto.Status{} }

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
			GetConfig: func() *config.Config {
				return &config.Config{
					Global: config.Global{
						AuthorizedKeys: []proto.MarshalablePublicKey{mpk},
						LastUpdated:    time.Now(),
					},
				}
			},
			GetNetopus: func() proto.Netopus { return statusNode{} },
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
	status, err := c.GetStatus(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if p := status.Status.Proxies; len(p) != 1 || p[0].Active != 3 || p[0].SelectedDialer != "next" || p[0].Label != "web" {
		t.Fatalf("unexpected proxies %+v", p)
	}
	_, err = c.GetNetns(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
}
