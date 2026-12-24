package proto

import (
	"context"
	"net"
	"strconv"
	"time"
)

type ExternalRoute struct {
	Name       string
	Subnet     Subnet
	Cost       float32
	SendPacket func(packet []byte) error
}

// ExternalRouter is a device that can accept and send packets to external routes
type ExternalRouter interface {
	AddExternalRoute(route ExternalRoute)
	// RemoveExternalRoute removes a previously added external route.  If the route does not exist, this has no effect.
	RemoveExternalRoute(string)
	// SendPacket routes and sends a packet
	SendPacket(packet []byte) error
	// SubscribeUpdates returns a channel that will be sent to whenever the routing policy changes
	SubscribeUpdates() <-chan RoutingPolicy
	// UnsubscribeUpdates unsubscribes a previously subscribed updates channel
	UnsubscribeUpdates(<-chan RoutingPolicy)
}

// NameService is a service that can map names to IP addresses
type NameService interface {
	// LookupIP returns the IP for a name, with the IP being zero length if it is unknown.
	LookupIP(string) IP
	// LookupName returns the name for an IP, or the empty string if it is unknown.
	LookupName(IP) string
	// AddExternalName adds an external name and associated IP address.
	AddExternalName(string, IP)
	// RemoveExternalName deletes a previous added external name.
	RemoveExternalName(string)
}

type SignedConfig struct {
	YAML      []byte
	Signature []byte
}

type ConfigUpdate struct {
	SignedConfig
	Version time.Time
}

// ConfigUpdater is a service that can update configurations
type ConfigUpdater interface {
	UpdateConfig(update ConfigUpdate)
	WaitForConfigConvergence(context.Context) error
}

type OOBAddr struct {
	IP   IP
	Port uint16
}

func (a OOBAddr) Network() string {
	return "oob"
}

func (a OOBAddr) String() string {
	return net.JoinHostPort(a.IP.String(), strconv.Itoa(int(a.Port)))
}

type OOBConnector interface {
	NewOOBPacketConn(ctx context.Context, port uint16) (net.PacketConn, error)
	DialOOB(ctx context.Context, raddr OOBAddr) (net.Conn, error)
	ListenOOB(ctx context.Context, port uint16) (net.Listener, error)
}

// Status is returned by netopus.Status()
type Status struct {
	Name         string
	IP           IP
	NameToIP     map[string]IP
	IPToName     map[IP]string
	RoutingNodes RoutingNodes
	Sessions     map[IP]SessionStatus
}

// SessionStatus represents the status of a single session
type SessionStatus struct {
	Connected bool
	ConnStart time.Time
}
