//go:build linux

package netns

import (
	"bufio"
	"bytes"
	"context"
	"fmt"
	"github.com/ghjm/connectopus/pkg/proto"
	"github.com/ghjm/golib/pkg/chanreader"
	"github.com/ghjm/golib/pkg/file_cleaner"
	"github.com/ghjm/golib/pkg/syncro"
	"github.com/google/shlex"
	log "github.com/sirupsen/logrus"
	"github.com/songgao/water"
	"github.com/vishvananda/netlink"
	"golang.org/x/sys/unix"
	"io"
	"net"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"syscall"
	"time"
)

const linkReadyMessage = "netns_shim link ready "

// Link implements link.Link for a local private network namespace
type Link struct {
	publisher *chanreader.Publisher
	socket    *os.File
	exited    chan struct{}
	pid       int
	mtu       uint16
}

// New creates a new Linux network namespace based network stack
func New(ctx context.Context, addr proto.IP, domain string, dnsServer string, params Options) (*Link, error) {
	if params.MTU == 0 {
		params.MTU = 1500
	}
	ns := &Link{
		mtu: params.MTU,
	}

	myExec := params.ShimBin
	if myExec == "" {
		var err error
		myExec, err = os.Executable()
		if err != nil {
			return nil, err
		}
	}
	fds, err := syscall.Socketpair(syscall.AF_UNIX, syscall.SOCK_SEQPACKET|syscall.SOCK_CLOEXEC, 0)
	if err != nil {
		return nil, err
	}
	if err = unix.SetNonblock(fds[0], true); err != nil {
		_ = syscall.Close(fds[0])
		_ = syscall.Close(fds[1])
		return nil, err
	}
	ns.socket = os.NewFile(uintptr(fds[0]), "netns")
	child := os.NewFile(uintptr(fds[1]), "shim")
	defer func() { _ = child.Close() }()
	ready := false
	defer func() {
		if !ready {
			_ = ns.socket.Close()
		}
	}()

	args := []string{myExec, "netns_shim", "--fd", "0", "--tunif", "nstun", "--addr", addr.String() + "/128", "--mtu", strconv.Itoa(int(params.MTU)), "--domain", domain, "--dns-server", dnsServer}
	var cmd *exec.Cmd
	if params.Podman {
		// Join Podman's user namespace before creating the network namespace.
		cmd = exec.CommandContext(ctx, "podman", append([]string{"unshare", "unshare", "--net", "--mount", "--uts", "--"}, args...)...)
		cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
		cmd.Cancel = func() error { return syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL) }
	} else {
		cmd = exec.CommandContext(ctx, myExec, args[1:]...)
		cmd.SysProcAttr = &syscall.SysProcAttr{
			Unshareflags: syscall.CLONE_NEWNS | syscall.CLONE_NEWUSER | syscall.CLONE_NEWNET | syscall.CLONE_NEWUTS,
			UidMappings:  []syscall.SysProcIDMap{{ContainerID: 0, HostID: unix.Getuid(), Size: 1}},
			GidMappings:  []syscall.SysProcIDMap{{ContainerID: 0, HostID: unix.Getgid(), Size: 1}},
		}
	}
	// podman unshare preserves standard streams but may consume extra descriptors.
	cmd.Stdin = child
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return nil, err
	}
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	if err = cmd.Start(); err != nil {
		return nil, err
	}
	ns.exited = make(chan struct{})
	initialized := make(chan int, 1)
	go func() {
		defer close(ns.exited)
		scanner := bufio.NewScanner(stdout)
		for scanner.Scan() {
			value, ok := strings.CutPrefix(scanner.Text(), linkReadyMessage)
			if pid, err := strconv.Atoi(value); ok && err == nil && pid > 0 {
				initialized <- pid
			}
		}
		if err := cmd.Wait(); err != nil && ctx.Err() == nil {
			log.Errorf("netns shim %s: %v: %s", addr, err, stderr.String())
		}
	}()
	select {
	case <-ctx.Done():
		return nil, ctx.Err()
	case <-ns.exited:
		return nil, fmt.Errorf("namespace shim exited: %s", strings.TrimSpace(stderr.String()))
	case ns.pid = <-initialized:
	case <-time.After(15 * time.Second):
		_ = cmd.Cancel()
		return nil, fmt.Errorf("namespace shim startup timed out")
	}
	ready = true
	ns.publisher = chanreader.NewPublisher(ctx, ns.socket, chanreader.WithBufferSize(int(params.MTU)))
	return ns, nil
}

func (ns *Link) Done() <-chan struct{} { return ns.exited }

func (ns *Link) SendPacket(packet []byte) error {
	_, err := ns.socket.Write(packet)
	return err
}

func (ns *Link) PID() int {
	return ns.pid
}

func (ns *Link) MTU() uint16 {
	return ns.mtu
}

func (ns *Link) RunInNamespace(ctx context.Context, command string, prep func(*exec.Cmd) error) (*exec.Cmd, error) {
	args, err := shlex.Split(command)
	if err != nil {
		return nil, fmt.Errorf("error splitting command args: %w", err)
	}
	args = append([]string{"--preserve-credentials", "--user", "--mount", "--net",
		"--uts", "-t", strconv.Itoa(ns.pid)}, args...)
	cmd := exec.CommandContext(ctx, "nsenter", args...)
	if prep != nil {
		err = prep(cmd)
		if err != nil {
			return nil, err
		}
	}
	err = cmd.Start()
	if err != nil {
		return nil, fmt.Errorf("error running command: %w", err)
	}
	return cmd, nil
}

func RunShim(fd int, tunif string, mtu uint16, addr string, domain string, dnsServer string) error {
	// Bring up the lo interface
	lo, err := netlink.LinkByName("lo")
	if err != nil {
		return fmt.Errorf("error opening lo: %w", err)
	}
	err = netlink.LinkSetUp(lo)
	if err != nil {
		return fmt.Errorf("error bringing up lo: %w", err)
	}

	// Create the tun interface
	var tun *water.Interface
	tun, err = water.New(water.Config{
		DeviceType: water.TUN,
		PlatformSpecificParams: water.PlatformSpecificParams{
			Name:    tunif,
			Persist: false,
		},
	})
	if err != nil {
		return fmt.Errorf("error creating tun interface: %w", err)
	}

	// Set the tun interface address
	var tunLink netlink.Link
	tunLink, err = netlink.LinkByName(tunif)
	if err != nil {
		return fmt.Errorf("error opening tun interface: %w", err)
	}
	var tunAddr *netlink.Addr
	tunAddr, err = netlink.ParseAddr(addr)
	if err != nil {
		return fmt.Errorf("error parsing IP address: %w", err)
	}
	err = netlink.AddrAdd(tunLink, tunAddr)
	if err != nil {
		return fmt.Errorf("error adding IP address to tun interface: %w", err)
	}

	// Set the tun MTU
	err = netlink.LinkSetMTU(tunLink, int(mtu))
	if err != nil {
		return fmt.Errorf("error setting tun interface MTU: %w", err)
	}

	// Bring up the tun interface
	err = netlink.LinkSetUp(tunLink)
	if err != nil {
		return fmt.Errorf("error bringing up tun: %w", err)
	}

	// Set the tun interface IPv4 default route
	err = netlink.RouteAdd(&netlink.Route{
		LinkIndex: tunLink.Attrs().Index,
		Scope:     netlink.SCOPE_UNIVERSE,
		Dst: &net.IPNet{
			IP:   net.ParseIP("0.0.0.0"),
			Mask: net.CIDRMask(0, 32),
		},
		Hoplimit: 30,
	})
	if err != nil {
		return fmt.Errorf("error adding IPv4 route to tun interface: %w", err)
	}

	// Set the tun interface IPv6 default route
	err = netlink.RouteAdd(&netlink.Route{
		LinkIndex: tunLink.Attrs().Index,
		Scope:     netlink.SCOPE_UNIVERSE,
		Dst: &net.IPNet{
			IP:   net.IPv6unspecified,
			Mask: net.CIDRMask(0, 128),
		},
		Hoplimit: 30,
	})
	if err != nil {
		return fmt.Errorf("error adding IPv6 route to tun interface: %w", err)
	}

	// Create resolv.conf
	var rf *os.File
	rf, err = os.CreateTemp("", "connectopus-resolv-*.conf")
	if err != nil {
		return fmt.Errorf("error creating resolv.conf temp file: %w", err)
	}
	rdh := file_cleaner.DeleteOnExit(rf.Name())
	_, err = fmt.Fprintf(rf, "nameserver %s\n", dnsServer)
	if err != nil {
		return fmt.Errorf("error writing resolv.conf temp file: %w", err)
	}
	_, err = fmt.Fprintf(rf, "search %s\n", domain)
	if err != nil {
		return fmt.Errorf("error writing resolv.conf temp file: %w", err)
	}
	err = rf.Close()
	if err != nil {
		return fmt.Errorf("error closing resolv.conf temp file: %w", err)
	}
	err = syscall.Mount(rf.Name(), "/etc/resolv.conf", "", syscall.MS_BIND, "")
	if err != nil {
		return fmt.Errorf("error binding resolv.conf: %w", err)
	}

	// Create nsswitch.conf
	var origNsf []byte
	origNsf, err = os.ReadFile("/etc/nsswitch.conf")
	if err != nil {
		return fmt.Errorf("error reading nsswitch.conf: %w", err)
	}
	var nsf *os.File
	nsf, err = os.CreateTemp("", "connectopus-nsswitch-*.conf")
	if err != nil {
		return fmt.Errorf("error creating nsswitch.conf temp file: %w", err)
	}
	ndh := file_cleaner.DeleteOnExit(nsf.Name())
	for _, line := range strings.Split(string(origNsf), "\n") {
		if strings.HasPrefix(strings.TrimLeft(line, " "), "hosts:") {
			line = "hosts: files dns"
		}
		_, err = fmt.Fprintf(nsf, "%s\n", line)
		if err != nil {
			return fmt.Errorf("error writing resolv.conf temp file: %w", err)
		}
	}
	err = nsf.Close()
	if err != nil {
		return fmt.Errorf("error closing nsswitch.conf temp file: %w", err)
	}
	err = syscall.Mount(nsf.Name(), "/etc/nsswitch.conf", "", syscall.MS_BIND, "")
	if err != nil {
		return fmt.Errorf("error binding nsswitch.conf: %w", err)
	}

	// Bind mounts retain their inodes after unlink.
	_ = rdh.DeleteNow()
	_ = ndh.DeleteNow()

	// Notify that the link is ready
	_, _ = fmt.Println(linkReadyMessage + strconv.Itoa(os.Getpid()))

	// Copy packets between the tun interface and the provided fd
	serr := syncro.Var[error]{}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	f := os.NewFile(uintptr(fd), "conn")
	go func() {
		_, gerr := io.Copy(f, tun)
		if gerr != nil {
			serr.Set(gerr)
		}
		cancel()
	}()
	go func() {
		_, gerr := io.Copy(tun, f)
		if gerr != nil {
			serr.Set(gerr)
		}
		cancel()
	}()

	<-ctx.Done()
	err = serr.Get()
	_ = tun.Close()
	_ = f.Close()
	return err
}
