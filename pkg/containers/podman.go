package containers

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/ghjm/connectopus/pkg/config"
	log "github.com/sirupsen/logrus"
)

func podman(ctx context.Context, args ...string) (string, error) {
	cmd := podmanCommand(ctx, args...)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	cmd.WaitDelay = 2 * time.Second
	out, err := cmd.Output()
	if err != nil {
		if ctx.Err() != nil {
			return "", ctx.Err()
		}
		return "", fmt.Errorf("podman %s: %w: %s", args[0], err, strings.TrimSpace(stderr.String()))
	}
	return strings.TrimSpace(string(out)), nil
}

func prepareVolume(ctx context.Context, root *os.Root, v config.Volume) error {
	err := root.Mkdir(v.Name, 0700)
	existing := os.IsExist(err)
	if err != nil && !existing {
		return err
	}
	info, err := root.Lstat(v.Name)
	if err != nil {
		return err
	}
	if !info.IsDir() {
		return fmt.Errorf("volume %s must be a directory", v.Name)
	}
	if existing {
		return nil
	}
	// Do not leave an uninitialized directory for the next startup attempt.
	if v.UID == nil && v.GID == nil {
		err = root.Chmod(v.Name, 0777)
	} else {
		var uid, gid uint32
		if v.UID != nil {
			uid = *v.UID
		}
		if v.GID != nil {
			gid = *v.GID
		}
		_, err = podman(ctx, "unshare", "chown", fmt.Sprintf("%d:%d", uid, gid), filepath.Join(root.Name(), v.Name))
	}
	if err != nil {
		_ = root.Remove(v.Name)
	}
	return err
}

func (w *workload) createArgs(ctx context.Context, pid int, resolver string) ([]string, error) {
	c := w.config
	base, err := os.OpenRoot(filepath.Dir(resolver))
	if err != nil {
		return nil, err
	}
	defer func(root *os.Root) { _ = root.Close() }(base)
	for _, name := range []string{"containers", w.name} {
		if err = base.Mkdir(name, 0700); err != nil && !os.IsExist(err) {
			return nil, err
		}
		info, err := base.Lstat(name)
		if err != nil {
			return nil, err
		}
		if !info.IsDir() {
			return nil, fmt.Errorf("invalid container directory %s", name)
		}
		child, err := base.OpenRoot(name)
		if err != nil {
			return nil, err
		}
		defer func() { _ = child.Close() }()
		base = child
	}

	name := w.name + "." + w.host.NodeName
	args := []string{
		"create", "--pull=missing", "--name", "connectopus-" + name,
		"--label", "connectopus.node=" + w.host.NodeName,
		"--label", "connectopus.container=" + w.name,
		"--network", fmt.Sprintf("ns:/proc/%d/ns/net", pid),
		"--dns=none", "--volume", resolver + ":/etc/resolv.conf:ro,Z",
	}
	for _, v := range c.Volumes {
		if err = prepareVolume(ctx, base, v); err != nil {
			return nil, fmt.Errorf("volume %s: %w", v.Name, err)
		}
		args = append(args, "--volume", filepath.Join(base.Name(), v.Name)+":"+v.Path+":Z")
	}
	for k, v := range c.Environment {
		if v.Type == "podman-secret" {
			args = append(args, "--secret", v.Name+",type=env,target="+k)
		} else {
			args = append(args, "--env", k+"="+v.Value)
		}
	}
	if c.CPUs != "" {
		args = append(args, "--cpus", c.CPUs)
	}
	if c.Memory != "" {
		args = append(args, "--memory", c.Memory)
	}
	if c.Entrypoint != nil {
		entry, err := json.Marshal(c.Entrypoint)
		if err != nil {
			return nil, err
		}
		args = append(args, "--entrypoint", string(entry))
	}
	args = append(args, "--", c.Image)
	return append(args, c.Command...), nil
}

func (w *workload) run(ctx context.Context, pid int) error {
	// Use a private file so :Z never relabels the host resolver.
	dir, err := filepath.Abs(w.host.DataDir)
	if err != nil {
		return err
	}
	resolver, err := os.CreateTemp(dir, "resolv-*.conf")
	if err != nil {
		return err
	}
	defer func() { _ = os.Remove(resolver.Name()) }()
	_, err = fmt.Fprintf(resolver, "nameserver %s\nsearch %s.%s %s\n", w.host.Node.IP(), w.host.NodeName, w.host.Domain, w.host.Domain)
	if closeErr := resolver.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		return err
	}
	if err = os.Chmod(resolver.Name(), 0644); err != nil {
		return err
	}
	args, err := w.createArgs(ctx, pid, resolver.Name())
	if err != nil {
		return err
	}
	id, err := podman(ctx, args...)
	if err != nil {
		return err
	}
	defer func() {
		cleanup, cancel := context.WithTimeout(context.Background(), 8*time.Second)
		defer cancel()
		if _, err := podman(cleanup, "rm", "--force", "--volumes", "--time", "3", id); err != nil {
			log.Errorf("clean up %s: %v", w.name, err)
		}
	}()
	image, err := podman(ctx, "inspect", "--format", "{{.Image}}", id)
	if err != nil {
		return err
	}
	if _, err = podman(ctx, "start", id); err != nil {
		return err
	}
	w.mu.Lock()
	w.status.ImageID = image
	w.status.LastError = ""
	w.status.State = "running"
	w.id = id
	w.mu.Unlock()
	code, err := podman(ctx, "wait", id)
	w.mu.Lock()
	w.status.State = "stopping"
	w.id = ""
	w.mu.Unlock()
	if err != nil {
		return err
	}
	logs, logErr := containerLogs(ctx, id)
	if logErr == nil {
		w.mu.Lock()
		w.logs = logs
		w.mu.Unlock()
	}
	if code != "0" {
		return fmt.Errorf("container exited with status %s", code)
	}
	return nil
}

func containerLogs(ctx context.Context, id string) (string, error) {
	cmd := podmanCommand(ctx, "logs", "--tail", "200", id)
	out, err := cmd.CombinedOutput()
	if err != nil {
		return "", fmt.Errorf("podman logs: %w: %s", err, out)
	}
	return string(out), nil
}
