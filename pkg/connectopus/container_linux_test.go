package connectopus

import (
	"context"

	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/ghjm/connectopus/pkg/cpctl"
	"github.com/ghjm/golib/pkg/ssh_jwt"
)

// This test runs a real node, including its re-executed namespace shims.
func TestPodmanMesh(t *testing.T) {
	binary := os.Getenv("CONNECTOPUS_TEST_BINARY")
	if binary == "" {
		t.Skip("set CONNECTOPUS_TEST_BINARY to a built Connectopus executable to run the Podman test")
	}
	dir := t.TempDir()
	socket := filepath.Join(dir, "node.sock")
	name := fmt.Sprintf("test%d", os.Getpid())
	a, authorized := testSigningAgent(t)
	data := fmt.Sprintf(`global:
  domain: example.test
  subnet: fd00::/64
  authorized_keys:
    - %snodes:
  %s:
    address: fd00::1
    cpctl: {socket_file: %q}
    containers:
      web:
        address: fd00::2
        image: docker.io/library/node:24-bookworm-slim
        restart: never
        command: [node, -e, 'require("http").createServer((req,res)=>res.end("mesh-ok")).listen(8080,"::")']
      client:
        address: fd00::3
        image: docker.io/library/alpine:latest
        restart: never
        volumes: [{name: data, path: /data}]
        command: [sh, -c, 'until wget -T 2 -qO - http://web:8080/ >> /data/result; do sleep 1; done; cat /data/result']
`, authorized, name, socket)
	sig, err := ssh_jwt.SignSSH(data, "connectopus", authorized, a)
	if err != nil {
		t.Fatal(err)
	}
	for file, value := range map[string]string{"config.yml": data, "config.sig": sig} {
		if err = os.WriteFile(filepath.Join(dir, file), []byte(value), 0600); err != nil {
			t.Fatal(err)
		}
	}
	token, err := cpctl.GenTokenFromAgent(a, "", "")
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Minute)
	defer cancel()
	node := exec.CommandContext(ctx, binary, "node", "--datadir", dir, "--id", name)
	node.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	node.Cancel = func() error { return node.Process.Signal(os.Interrupt) }
	node.WaitDelay = 15 * time.Second
	node.Stderr = os.Stderr
	node.Stdout = os.Stdout
	if err = node.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() {
		// Ctrl+C goes to the foreground process group, including any cleanup command.
		_ = syscall.Kill(-node.Process.Pid, syscall.SIGINT)
		time.Sleep(300 * time.Millisecond)
		_ = syscall.Kill(-node.Process.Pid, syscall.SIGINT)
		if err := node.Wait(); err != nil {
			t.Errorf("node shutdown: %v", err)
		}
		check, stop := context.WithTimeout(t.Context(), 10*time.Second)
		defer stop()
		out, err := exec.CommandContext(check, "podman", "ps", "-aq", "--filter", "label=connectopus.node="+name).CombinedOutput()
		if err != nil || len(out) != 0 {
			t.Errorf("expected no containers after shutdown: %s (%v)", out, err)
		}
	}()
	var client *cpctl.Client
	for client == nil && ctx.Err() == nil {
		client, err = cpctl.NewSocketClient(socket, "", token, "")
		if err != nil && !os.IsNotExist(err) {
			t.Fatal(err)
		}
		if client == nil {
			time.Sleep(100 * time.Millisecond)
		}
	}
	for pass := 1; pass <= 2; pass++ {
		for {
			if ctx.Err() != nil {
				t.Fatal(ctx.Err())
			}
			result, err := client.ListContainers(ctx)
			if err != nil {
				t.Fatal(err)
			}
			finished := false
			for _, c := range result.Containers {
				if c.LastError != "" {
					t.Fatalf("%s: %s", c.Name, c.LastError)
				}
				if c.Name == "client" && c.State == "exited" && c.Restarts == pass-1 {
					finished = true
				}
			}
			if finished {
				break
			}
			time.Sleep(250 * time.Millisecond)
		}
		logs, err := client.ContainerLogs(ctx, "client")
		if err != nil {
			t.Fatal(err)
		}
		lines := strings.Split(strings.TrimSpace(logs.ContainerLogs), "\n")
		if lines[len(lines)-1] != strings.Repeat("mesh-ok", pass) {
			t.Fatalf("pass %d: %q", pass, logs.ContainerLogs)
		}
		if pass == 1 {
			if _, err = client.RestartContainer(ctx, "client"); err != nil {
				t.Fatal(err)
			}
		}
	}
}
