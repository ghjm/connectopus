package backend_pair

import (
	"context"
	"fmt"
	"github.com/ghjm/connectopus/pkg/backends"
	"github.com/ghjm/golib/pkg/syncro"
	"os"
	"sync"
	"time"
)

// implements BackendConnection
type pairBackend struct {
	ctx           context.Context
	cancel        context.CancelFunc
	mtu           uint16
	readChan      chan []byte
	readDeadline  syncro.Var[time.Time]
	sendChan      chan []byte
	writeDeadline syncro.Var[time.Time]
	isServer      bool
}

func (b *pairBackend) MTU() uint16 {
	return b.mtu
}

func (b *pairBackend) WriteMessage(data []byte) error {
	if len(data) > int(b.mtu) {
		return fmt.Errorf("exceeds MTU")
	}
	wd := b.writeDeadline.Get()
	var timeChan <-chan time.Time
	if !wd.IsZero() {
		timer := time.NewTimer(time.Until(wd))
		defer timer.Stop()
		timeChan = timer.C
	}
	select {
	case b.sendChan <- data:
	case <-b.ctx.Done():
		return os.ErrClosed
	case <-timeChan:
		return os.ErrDeadlineExceeded
	}
	return nil
}

func (b *pairBackend) ReadMessage() ([]byte, error) {
	rd := b.readDeadline.Get()
	var timeChan <-chan time.Time
	if !rd.IsZero() {
		timer := time.NewTimer(time.Until(rd))
		defer timer.Stop()
		timeChan = timer.C
	}
	var data []byte
	select {
	case data = <-b.readChan:
	case <-b.ctx.Done():
		return nil, fmt.Errorf("operation cancelled")
	case <-timeChan:
		return nil, os.ErrDeadlineExceeded
	}
	return data, nil
}

func (b *pairBackend) Close() error {
	b.cancel()
	return nil
}

func (b *pairBackend) SetReadDeadline(t time.Time) error {
	b.readDeadline.Set(t)
	return nil
}

func (b *pairBackend) SetWriteDeadline(t time.Time) error {
	b.writeDeadline.Set(t)
	return nil
}

func (b *pairBackend) IsServer() bool {
	return b.isServer
}

func RunPair(ctx context.Context, pr1 backends.ProtocolRunner, pr2 backends.ProtocolRunner, mtu uint16) error {
	go func() {
		for {
			if ctx.Err() != nil {
				return
			}
			pairCtx, pairCancel := context.WithCancel(ctx)
			pair1to2chan := make(chan []byte)
			pair2to1chan := make(chan []byte)
			pair1 := &pairBackend{
				ctx:      pairCtx,
				cancel:   pairCancel,
				mtu:      mtu,
				readChan: pair2to1chan,
				sendChan: pair1to2chan,
				isServer: true,
			}
			pair2 := &pairBackend{
				ctx:      pairCtx,
				cancel:   pairCancel,
				mtu:      mtu,
				readChan: pair1to2chan,
				sendChan: pair2to1chan,
				isServer: false,
			}
			var wg sync.WaitGroup
			wg.Add(2)
			go func() {
				defer wg.Done()
				pr1.RunProtocol(pairCtx, 1.0, pair1)
			}()
			go func() {
				defer wg.Done()
				pr2.RunProtocol(pairCtx, 1.0, pair2)
			}()
			wg.Wait()
			pairCancel()
			select {
			case <-ctx.Done():
				return
			case <-time.After(100 * time.Millisecond):
			}
		}
	}()
	return nil
}
