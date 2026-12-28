//go:build !windows

package connectopus

import (
	"crypto/ed25519"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/ghjm/connectopus/pkg/cpctl"
	"github.com/ghjm/golib/pkg/ssh_jwt"
	"golang.org/x/crypto/ssh"
	"golang.org/x/crypto/ssh/agent"
)

func testSigningAgent(t *testing.T) (agent.Agent, string) {
	t.Helper()
	_, key, err := ed25519.GenerateKey(nil)
	if err != nil {
		t.Fatal(err)
	}
	a := agent.NewKeyring()
	if err := a.Add(agent.AddedKey{PrivateKey: key}); err != nil {
		t.Fatal(err)
	}
	public, err := ssh.NewPublicKey(key.Public())
	if err != nil {
		t.Fatal(err)
	}
	authorized := string(ssh.MarshalAuthorizedKey(public))
	return a, authorized
}

func TestSignedConfigSnapshot(t *testing.T) {
	ctx := t.Context()
	dir := t.TempDir()
	socket := filepath.Join(dir, "node.sock")
	a, authorized := testSigningAgent(t)
	sign := func(version int) cpctl.ConfigUpdateInput {
		t.Helper()
		data := fmt.Sprintf(`# Keep this comment
global:
  domain: example.test
  subnet: "fd00::/64"
  last_updated: 2026-01-0%dT00:00:00Z
  authorized_keys:
    - %snodes:
  local:
    address: fd00::1
    dns: {disable: true}
    cpctl: {socket_file: %q}
`, version, authorized, socket)
		sig, err := ssh_jwt.SignSSH(data, "connectopus", authorized, a)
		if err != nil {
			t.Fatal(err)
		}
		return cpctl.ConfigUpdateInput{Yaml: data, Signature: sig}
	}
	first, second := sign(1), sign(2)
	for name, data := range map[string]string{"config.yml": first.Yaml, "config.sig": first.Signature} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(data), 0600); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := RunNode(ctx, dir, "local"); err != nil {
		t.Fatal(err)
	}
	token, err := cpctl.GenTokenFromAgent(a, "", "")
	if err != nil {
		t.Fatal(err)
	}
	client, err := cpctl.NewSocketClient(socket, "", token, "")
	if err != nil {
		t.Fatal(err)
	}
	read := func() cpctl.ConfigUpdateInput {
		t.Helper()
		result, err := client.GetConfig(ctx)
		if err != nil {
			t.Fatal(err)
		}
		cfg := result.Config
		if err := ssh_jwt.VerifySSHSignature(cfg.Yaml, cfg.Signature, "connectopus", authorized); err != nil {
			t.Fatal(err)
		}
		return cpctl.ConfigUpdateInput{Yaml: cfg.Yaml, Signature: cfg.Signature}
	}
	if read() != first {
		t.Fatal("wrong initial config")
	}
	if _, err := client.SetConfig(ctx, cpctl.ConfigUpdateInput{Yaml: second.Yaml, Signature: first.Signature}); err == nil {
		t.Fatal("accepted mismatched signature")
	}
	if read() != first {
		t.Fatal("rejected config published")
	}
	if _, err := client.SetConfig(ctx, second); err != nil {
		t.Fatal(err)
	}
	if read() != first {
		t.Fatal("published pending config before convergence")
	}
	deadline := time.Now().Add(5 * time.Second)
	for read() != second {
		if time.Now().After(deadline) {
			t.Fatal("updated config never published")
		}
		time.Sleep(25 * time.Millisecond)
	}
}
