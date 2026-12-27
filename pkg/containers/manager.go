// Package containers manages node-local Podman workloads.
package containers

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/ghjm/connectopus/pkg/config"
	"github.com/ghjm/connectopus/pkg/links/netns"
	"github.com/ghjm/connectopus/pkg/netopus"
	"github.com/ghjm/connectopus/pkg/proto"
	log "github.com/sirupsen/logrus"
)

type Host struct {
	Node                      *netopus.Node
	Registry                  *netns.Registry
	NodeName, Domain, DataDir string
}

type Status struct {
	Name, Address, Image, ImageID, State, LastError string
	Restarts                                        int
}

type Manager struct {
	mu    sync.Mutex
	items map[string]*workload
}

type workload struct {
	host    Host
	name    string
	config  config.Container
	ctx     context.Context
	restart chan struct{}
	stopped chan struct{}

	mu       sync.Mutex
	status   Status
	id, logs string
	pulling  bool
}

func (m *Manager) Start(ctx context.Context, h Host, name string, c config.Container, done func()) {
	w := &workload{
		host: h, name: name, config: c, ctx: ctx,
		restart: make(chan struct{}, 1), stopped: make(chan struct{}),
		status: Status{Name: name, Address: c.IP.String(), Image: c.Image, State: "starting"},
	}
	m.mu.Lock()
	if m.items == nil {
		m.items = make(map[string]*workload)
	}
	m.items[name] = w
	m.mu.Unlock()
	go func() {
		defer done()
		defer close(w.stopped)
		w.supervise(w.attempt)
		m.mu.Lock()
		delete(m.items, name)
		m.mu.Unlock()
	}()
}

// Wait waits for workloads registered before node cancellation.
func (m *Manager) Wait() {
	m.mu.Lock()
	var stopped []chan struct{}
	for _, w := range m.items {
		stopped = append(stopped, w.stopped)
	}
	m.mu.Unlock()
	for _, ch := range stopped {
		<-ch
	}
}

func (m *Manager) Status() []Status {
	m.mu.Lock()
	defer m.mu.Unlock()
	var result []Status
	for _, w := range m.items {
		w.mu.Lock()
		status := w.status
		if w.pulling {
			status.State = "pulling"
		}
		result = append(result, status)
		w.mu.Unlock()
	}
	slices.SortFunc(result, func(a, b Status) int { return strings.Compare(a.Name, b.Name) })
	return result
}

func (m *Manager) lookup(name string) (*workload, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	w := m.items[name]
	if w == nil {
		return nil, fmt.Errorf("unknown container %q", name)
	}
	return w, nil
}

func (m *Manager) Logs(ctx context.Context, name string) (string, error) {
	w, err := m.lookup(name)
	if err != nil {
		return "", err
	}
	w.mu.Lock()
	id, logs := w.id, w.logs
	w.mu.Unlock()
	if id == "" {
		return logs, nil
	}
	return containerLogs(ctx, id)
}

func (w *workload) requestRestart() {
	select {
	case w.restart <- struct{}{}:
	default:
	}
}

func (m *Manager) Restart(name string) error {
	w, err := m.lookup(name)
	if err == nil {
		w.requestRestart()
	}
	return err
}

// Pull returns once the update is queued. Registry access can outlast a control request.
func (m *Manager) Pull(name string) error {
	w, err := m.lookup(name)
	if err != nil {
		return err
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.pulling {
		return fmt.Errorf("already pulling %s", name)
	}
	w.pulling = true
	go func() {
		_, err := podman(w.ctx, "pull", "--quiet", "--", w.config.Image)
		var image string
		if err == nil {
			image, err = podman(w.ctx, "image", "inspect", "--format", "{{.Id}}", w.config.Image)
		}
		w.mu.Lock()
		defer w.mu.Unlock()
		w.pulling = false
		if w.ctx.Err() != nil {
			return
		}
		if err != nil {
			w.status.LastError = err.Error()
			log.Errorf("pull %s: %v", name, err)
		} else if strings.TrimPrefix(image, "sha256:") != strings.TrimPrefix(w.status.ImageID, "sha256:") {
			w.requestRestart()
		} else if w.status.State == "running" {
			w.status.LastError = ""
		}
	}()
	return nil
}

func stopAttempt(cancel context.CancelFunc, result <-chan error) {
	cancel()
	if err := <-result; err != nil && !errors.Is(err, context.Canceled) {
		log.Debugf("container stopped: %v", err)
	}
}

func (w *workload) supervise(run func(context.Context) error) {
	delay := time.Second
	for w.ctx.Err() == nil {
		started := time.Now()
		ctx, cancel := context.WithCancel(w.ctx)
		result := make(chan error, 1)
		go func() { result <- run(ctx) }()
		select {
		case <-w.ctx.Done():
			stopAttempt(cancel, result)
			return
		case <-w.restart:
			delay = time.Second
			stopAttempt(cancel, result)
		case err := <-result:
			cancel()
			if w.ctx.Err() != nil {
				return
			}
			retry := w.config.Restart != "never" && (err != nil || w.config.Restart != "on-failure")
			w.mu.Lock()
			w.status.State = "exited"
			if err != nil {
				w.status.LastError = err.Error()
				log.Errorf("container %s: %v", w.name, err)
			}
			if retry {
				w.status.State = "backoff"
			}
			w.mu.Unlock()
			var timer <-chan time.Time
			if retry {
				if time.Since(started) > time.Minute {
					delay = time.Second
				}
				timer = time.After(delay)
				delay = min(delay*2, time.Minute)
			}
			select {
			case <-w.ctx.Done():
				return
			case <-w.restart:
			case <-timer:
			}
		}
		w.mu.Lock()
		w.status.Restarts++
		w.status.State = "starting"
		w.status.ImageID = ""
		w.mu.Unlock()
	}
}

func (w *workload) attempt(ctx context.Context) error {
	h := w.host
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	ns, err := netns.New(ctx, w.config.IP, h.Domain, h.Node.IP().String(), netns.Options{Podman: true, MTU: h.Node.MTU()})
	if err != nil {
		return err
	}
	name := w.name + "." + h.NodeName
	h.Registry.Add(w.name, ns.PID())
	defer h.Registry.Remove(w.name)
	packets := ns.SubscribePackets()
	defer ns.UnsubscribePackets(packets)
	h.Node.AddExternalRoute(proto.ExternalRoute{Name: name, Subnet: proto.NewHostOnlySubnet(w.config.IP), Cost: 1, SendPacket: ns.SendPacket})
	defer h.Node.RemoveExternalRoute(name)
	h.Node.AddExternalName(name, w.config.IP)
	defer h.Node.RemoveExternalName(name)
	result := make(chan error, 1)
	go func() { result <- w.run(ctx, ns.PID()) }()
	for {
		select {
		case err := <-result:
			return err
		case <-ctx.Done():
			return <-result
		case <-ns.Done():
			stopAttempt(cancel, result)
			return fmt.Errorf("network namespace exited")
		case packet, ok := <-packets:
			if !ok {
				stopAttempt(cancel, result)
				return fmt.Errorf("network namespace disconnected")
			}
			_ = h.Node.SendPacket(packet)
		}
	}
}
