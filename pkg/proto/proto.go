package proto

import (
	"encoding/binary"
	"encoding/json"
	"fmt"
	"time"
)

// Data structures for the Netopus wire protocol

// Message is the type of a single Netopus protocol datagram
type Message []byte

type ProxyPacket []byte

// MessageType enumerates the types of Netopus protocol messages
type MessageType int

const (
	MessageTypeError          MessageType = -1
	MessageTypeData           MessageType = 0
	MessageTypeInit           MessageType = 1
	MessageTypeRouteOOB       MessageType = 2
	MessageTypeOOB            MessageType = 3
	MessageTypeKeepalive      MessageType = 4
	MessageTypeKeepaliveReply MessageType = 5
	MessageTypeActivate       MessageType = 6
	MessageTypeProxy          MessageType = 7
	MaxMessageType                        = MessageTypeProxy
)

const ProtocolVersion uint32 = 1

// InitMessage is a message type sent at connection initialization time
type InitMessage struct {
	Version uint32
	MyAddr  IP
	Epoch   uint64
	Nonce   string
	Ack     bool
}

// ActivateMessage tells a peer that a session should become the active session for this node pair
type ActivateMessage struct {
	MyAddr IP
	Epoch  uint64
	Nonce  string
}

// OOBHelloMessage is exchanged over an OOB stream to confirm that it is established
type OOBHelloMessage struct {
	Version     uint32
	MyAddr      IP
	RemoteAddr  IP
	MyEpoch     uint64
	RemoteEpoch uint64
	MyNonce     string
	RemoteNonce string
	Ack         bool
}

// RoutingNodes stores the known connection information for a network of nodes
type RoutingNodes map[IP]RoutingConnections

// RoutingConnections stores the known connections and costs directly connected to a node
type RoutingConnections map[Subnet]float32

// RoutingPolicy is a routing table giving the next hop for a list of subnets
type RoutingPolicy map[Subnet]IP

// RoutingCosts is a table of known nodes (even indirect ones) and the cost to get there from here
type RoutingCosts map[IP]float32

// RoutingUpdate is a message type carrying routing information
type RoutingUpdate struct {
	Origin          IP
	NodeName        string
	UpdateEpoch     uint64
	UpdateSequence  uint64
	Connections     RoutingConnections
	Names           map[string]IP
	ConfigVersion   time.Time
	ConfigData      []byte
	ConfigSignature []byte
}

// OOBMessage is an out-of-band message
type OOBMessage struct {
	Hops       byte
	SourceAddr IP
	SourcePort uint16
	DestAddr   IP
	DestPort   uint16
	Data       []byte
}

type RouteOOBMessage OOBMessage

type KeepaliveMessage struct{}

type KeepaliveReplyMessage struct{}

var ErrUnknownMessageType = fmt.Errorf("unknown message type")

// Type returns the MessageType of a Message
func (m Message) Type() MessageType {
	if len(m) < 1 {
		return MessageTypeError
	}
	b := m[0]
	switch {
	case b>>4 == 6: // Data packets are just unmodified IPv6 packets
		return MessageTypeData
	case MessageType(b) <= MaxMessageType:
		return MessageType(b)
	default:
		return MessageTypeError
	}
}

// Unmarshal unmarshals a message, returning []byte for a data message or a pointer to struct for other types
func (m Message) Unmarshal() (any, error) {
	unmarshalMessage := func(v any) (any, error) {
		err := json.Unmarshal(m[1:], v)
		if err != nil {
			return nil, err
		}
		return v, nil
	}
	switch m.Type() {
	case MessageTypeData:
		return []byte(m), nil
	case MessageTypeProxy:
		return ProxyPacket(m[1:]), nil
	case MessageTypeInit:
		return unmarshalMessage(&InitMessage{})
	case MessageTypeRouteOOB:
		return m.unmarshalRouteOOB()
	case MessageTypeOOB:
		return m.unmarshalOOB()
	case MessageTypeKeepalive:
		return unmarshalMessage(&KeepaliveMessage{})
	case MessageTypeKeepaliveReply:
		return unmarshalMessage(&KeepaliveReplyMessage{})
	case MessageTypeActivate:
		return unmarshalMessage(&ActivateMessage{})
	}
	return nil, ErrUnknownMessageType
}

// marshalMessage marshals a message of some type to a []byte
func marshalMessage[T any](m T, msgType MessageType) ([]byte, error) {
	d, err := json.Marshal(m)
	if err != nil {
		return nil, err
	}
	d = append([]byte{byte(msgType)}, d...)
	return d, nil
}

// Marshal marshals an InitMessage to a []byte
func (m *InitMessage) Marshal() ([]byte, error) {
	d, err := marshalMessage(m, MessageTypeInit)
	if err != nil {
		return nil, err
	}
	return d, nil
}

// Marshal marshals a KeepaliveMessage to a []byte
func (m *KeepaliveMessage) Marshal() ([]byte, error) {
	d, err := marshalMessage(m, MessageTypeKeepalive)
	if err != nil {
		return nil, err
	}
	return d, nil
}

// Marshal marshals a KeepaliveReplyMessage to a []byte
func (m *KeepaliveReplyMessage) Marshal() ([]byte, error) {
	d, err := marshalMessage(m, MessageTypeKeepaliveReply)
	if err != nil {
		return nil, err
	}
	return d, nil
}

// Marshal marshals an ActivateMessage to a []byte
func (m *ActivateMessage) Marshal() ([]byte, error) {
	d, err := marshalMessage(m, MessageTypeActivate)
	if err != nil {
		return nil, err
	}
	return d, nil
}

const oobHeaderHops = 1
const oobHeaderSourceAddr = 2
const oobHeaderSourcePort = 18
const oobHeaderDestAddr = 20
const oobHeaderDestPort = 37
const oobHeaderData = 39

// Marshal marshals an OOBMessage to a []byte
func (oob *OOBMessage) Marshal() ([]byte, error) {
	b := make([]byte, oobHeaderData+len(oob.Data))
	b[0] = byte(MessageTypeOOB)
	b[oobHeaderHops] = oob.Hops
	copy(b[oobHeaderSourceAddr:oobHeaderSourceAddr+16], oob.SourceAddr)
	binary.BigEndian.PutUint16(b[oobHeaderSourcePort:oobHeaderSourcePort+2], oob.SourcePort)
	copy(b[oobHeaderDestAddr:oobHeaderDestAddr+16], oob.DestAddr)
	binary.BigEndian.PutUint16(b[oobHeaderDestPort:oobHeaderDestPort+2], oob.DestPort)
	copy(b[oobHeaderData:], oob.Data)
	return b, nil
}

// unmarshalOOB unmarshals an OOBMessage from a Message
func (m Message) unmarshalOOB() (*OOBMessage, error) {
	if len(m) < oobHeaderData {
		return nil, fmt.Errorf("message too short")
	}
	if m[0] != byte(MessageTypeOOB) {
		return nil, fmt.Errorf("message is not an OOBMessage")
	}
	return &OOBMessage{
		Hops:       m[oobHeaderHops],
		SourceAddr: IP(m[oobHeaderSourceAddr : oobHeaderSourceAddr+16]),
		SourcePort: binary.BigEndian.Uint16(m[oobHeaderSourcePort : oobHeaderSourcePort+2]),
		DestAddr:   IP(m[oobHeaderDestAddr : oobHeaderDestAddr+16]),
		DestPort:   binary.BigEndian.Uint16(m[oobHeaderDestPort : oobHeaderDestPort+2]),
		Data:       m[oobHeaderData:],
	}, nil
}

// String produces a string representation of an OOBMessage
func (oob *OOBMessage) String() string {
	return fmt.Sprintf("from %s:%d to %s:%d: %d bytes",
		oob.SourceAddr, oob.SourcePort, oob.DestAddr, oob.DestPort, len(oob.Data))
}

// Marshal marshals a RouteOOBMessage to a []byte
func (rm *RouteOOBMessage) Marshal() ([]byte, error) {
	oob, err := (*OOBMessage)(rm).Marshal()
	if err != nil {
		return nil, err
	}
	oob[0] = byte(MessageTypeRouteOOB)
	return oob, nil
}

// unmarshalOOB unmarshals a RouteOOBMessage from a Message
func (m Message) unmarshalRouteOOB() (*RouteOOBMessage, error) {
	if len(m) < oobHeaderData {
		return nil, fmt.Errorf("message too short")
	}
	if m[0] != byte(MessageTypeRouteOOB) {
		return nil, fmt.Errorf("message is not a RouteOOBMessage")
	}
	return &RouteOOBMessage{
		Hops:       m[oobHeaderHops],
		SourceAddr: IP(m[oobHeaderSourceAddr : oobHeaderSourceAddr+16]),
		SourcePort: binary.BigEndian.Uint16(m[oobHeaderSourcePort : oobHeaderSourcePort+2]),
		DestAddr:   IP(m[oobHeaderDestAddr : oobHeaderDestAddr+16]),
		DestPort:   binary.BigEndian.Uint16(m[oobHeaderDestPort : oobHeaderDestPort+2]),
		Data:       m[oobHeaderData:],
	}, nil
}

// String produces a string representation of a RouteOOBMessage
func (rm *RouteOOBMessage) String() string {
	return (*OOBMessage)(rm).String()
}

func (ru *RoutingUpdate) String() string {
	return fmt.Sprintf("%s/%d/%d", ru.Origin.String(), ru.UpdateEpoch, ru.UpdateSequence)
}

//goland:noinspection GoMixedReceiverTypes
func (rc RoutingConnections) MarshalJSON() ([]byte, error) {
	m := make(map[string]float32)
	for k, v := range rc {
		m[k.String()] = v
	}
	return json.Marshal(m)
}

//goland:noinspection GoMixedReceiverTypes
func (rc *RoutingConnections) UnmarshalJSON(data []byte) error {
	m := make(map[string]float32)
	err := json.Unmarshal(data, &m)
	if err != nil {
		return err
	}
	newRc := make(RoutingConnections)
	for k, v := range m {
		var subnet Subnet
		_, subnet, err = ParseCIDR(k)
		if err != nil {
			return err
		}
		newRc[subnet] = v
	}
	*rc = newRc
	return nil
}
