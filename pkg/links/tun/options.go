package tun

import "github.com/ghjm/connectopus/pkg/links"

type Options struct {
	SetUser        bool
	UID, GID       uint
	Persist, Check bool
}

var _ links.Link = (*Link)(nil)

func (l *Link) SubscribePackets() <-chan []byte     { return l.publisher.SubscribePackets() }
func (l *Link) UnsubscribePackets(ch <-chan []byte) { l.publisher.UnsubscribePackets(ch) }
