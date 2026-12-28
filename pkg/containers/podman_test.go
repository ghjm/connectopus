//go:build linux

package containers

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/ghjm/connectopus/pkg/config"
)

func TestCreateArgs(t *testing.T) {
	dir := t.TempDir()
	w := &workload{name: "web", host: Host{NodeName: "foo"}, config: config.Container{
		Image: "registry.test/web:v1", Entrypoint: []string{"/bin/sh", "-c"}, Command: []string{"echo hello"},
		Environment: map[string]config.EnvironmentValue{"PLAIN": {Value: "a b"}, "TOKEN": {Type: "podman-secret", Name: "web-token"}},
		Volumes:     []config.Volume{{Name: "data", Path: "/data"}}, Memory: "1g", CPUs: "0.5",
	}}
	resolver := filepath.Join(dir, "resolv.conf")
	args, err := w.createArgs(t.Context(), 123, resolver)
	if err != nil {
		t.Fatal(err)
	}
	volume := filepath.Join(dir, "containers", "web", "data")
	for _, arg := range []string{"connectopus-web.foo", "ns:/proc/123/ns/net", resolver + ":/etc/resolv.conf:ro,Z", volume + ":/data:Z", "PLAIN=a b", "web-token,type=env,target=TOKEN", `["/bin/sh","-c"]`, "echo hello", "1g", "0.5"} {
		if !slices.Contains(args, arg) {
			t.Errorf("missing %s in %v", arg, args)
		}
	}
	if info, err := os.Stat(volume); err != nil || info.Mode().Perm() != 0777 {
		t.Fatalf("new volume: %v %v", info, err)
	}
	if err = os.Chmod(volume, 0700); err != nil {
		t.Fatal(err)
	}
	w.config.Memory, w.config.CPUs = "", ""
	args, err = w.createArgs(t.Context(), 456, resolver)
	if err != nil {
		t.Fatal(err)
	}
	if slices.Contains(args, "--memory") || slices.Contains(args, "--cpus") {
		t.Error(args)
	}
	if info, err := os.Stat(volume); err != nil || info.Mode().Perm() != 0700 {
		t.Fatalf("existing volume changed: %v %v", info, err)
	}
}

func TestRejectVolumeSymlink(t *testing.T) {
	dir := t.TempDir()
	root, err := os.OpenRoot(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = root.Close() }()
	if err = os.Symlink(t.TempDir(), filepath.Join(dir, "data")); err != nil {
		t.Fatal(err)
	}
	if err = prepareVolume(t.Context(), root, config.Volume{Name: "data"}); err == nil {
		t.Error("accepted symlink")
	}
}

func TestPull(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "podman"), []byte(`#!/bin/sh
case "$1" in
pull) if [ "$IMAGE_ID" = failed ]; then echo unavailable >&2; exit 1; fi;;
image) echo "sha256:$IMAGE_ID";;
*) exit 2;;
esac
`), 0700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir)
	for _, id := range []string{"existing", "new", "failed"} {
		t.Setenv("IMAGE_ID", id)
		w := &workload{ctx: t.Context(), config: config.Container{Image: "web"}, status: Status{ImageID: "existing"}, restart: make(chan struct{}, 1)}
		m := Manager{items: map[string]*workload{"web": w}}
		if err := m.Pull("web"); err != nil {
			t.Fatal(err)
		}
		waitFor(t, func() bool { w.mu.Lock(); defer w.mu.Unlock(); return !w.pulling })
		if (len(w.restart) == 1) != (id == "new") {
			t.Errorf("unexpected restart for %s", id)
		}
		if strings.Contains(m.Status()[0].LastError, "unavailable") != (id == "failed") {
			t.Errorf("unexpected status: %v", m.Status())
		}
	}
}

func waitFor(t *testing.T, condition func() bool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for !condition() {
		if time.Now().After(deadline) {
			t.Fatal("condition timed out")
		}
		time.Sleep(time.Millisecond)
	}
}

func TestRestart(t *testing.T) {
	for _, tc := range []struct {
		policy        string
		failed, retry bool
	}{
		{"", false, true}, {"always", true, true}, {"never", true, false}, {"on-failure", false, false}, {"on-failure", true, true},
	} {
		t.Run(tc.policy, func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			w := &workload{ctx: ctx, config: config.Container{Restart: tc.policy}, restart: make(chan struct{}, 1)}
			m := Manager{items: map[string]*workload{"web": w}}
			attempts := make(chan struct{}, 2)
			done := make(chan struct{})
			go func() {
				defer close(done)
				w.supervise(func(ctx context.Context) error {
					attempts <- struct{}{}
					if tc.failed {
						return context.DeadlineExceeded
					}
					return nil
				})
			}()
			expected := "exited"
			if tc.retry {
				expected = "backoff"
			}
			waitFor(t, func() bool { return m.Status()[0].State == expected })
			if !tc.retry {
				if err := m.Restart("web"); err != nil {
					t.Fatal(err)
				}
			}
			waitFor(t, func() bool { return len(attempts) == 2 })
			cancel()
			<-done
		})
	}
}
