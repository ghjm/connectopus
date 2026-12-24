package proto

import (
	"gvisor.dev/gvisor/pkg/tcpip"
	"gvisor.dev/gvisor/pkg/tcpip/header"
	"net"
	"reflect"
	"testing"
)

func TestType(t *testing.T) {
	b := make([]byte, header.IPv6MinimumSize)
	header.IPv6(b).Encode(&header.IPv6Fields{
		TrafficClass:      0xff,
		FlowLabel:         0xff,
		PayloadLength:     0,
		TransportProtocol: 0,
		HopLimit:          0,
		SrcAddr:           tcpip.AddrFromSlice(net.IPv6loopback),
		DstAddr:           tcpip.AddrFromSlice(net.IPv6loopback),
		ExtensionHeaders:  nil,
	})
	if Message(b).Type() != MessageTypeData {
		t.Errorf("ipv6 header not detected as data")
	}
	for mt, want := range []MessageType{MessageTypeData, MessageTypeInit, MessageTypeRouteOOB, MessageTypeOOB, MessageTypeKeepalive, MessageTypeKeepaliveReply, MessageTypeActivate, MessageTypeProxy} {
		b[0] = byte(mt)
		if Message(b).Type() != want {
			t.Errorf("message type %d detected wrong", mt)
		}
	}
	b[0] = byte(MaxMessageType + 1)
	if Message(b).Type() != MessageTypeError {
		t.Errorf("invalid message type did not produce error")
	}
}

func TestInitMessage(t *testing.T) {
	im := &InitMessage{MyAddr: ParseIP("FE00::1")}
	b, err := im.Marshal()
	if err != nil {
		t.Errorf("error marshaling InitMessage: %s", err)
	}
	im2, err := Message(b).Unmarshal()
	if err != nil {
		t.Errorf("error unmarshaling InitMessage: %s", err)
	}
	if !reflect.DeepEqual(im, im2) {
		t.Errorf("round trip error marshaling/unmarshaling InitMessage")
	}
}
