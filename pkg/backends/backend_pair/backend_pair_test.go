package backend_pair

import (
	"context"
	"github.com/ghjm/connectopus/pkg/backends/channel_runner"
	"go.uber.org/goleak"
	"sync"
	"testing"
	"time"
)

func TestBackendPair(t *testing.T) {
	defer goleak.VerifyNone(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	n1 := channel_runner.NewChannelRunner()
	n2 := channel_runner.NewChannelRunner()
	err := RunPair(ctx, n1, n2, 1500)
	if err != nil {
		t.Fatalf("pair backend error %s", err)
	}
	go func() {
		n1.WriteChan() <- []byte("hello")
	}()
	data := <-n2.ReadChan()
	if string(data) != "hello" {
		t.Fatalf("incorrect data received")
	}
}

func TestPairDeadlinesConcurrent(t *testing.T) {
	defer goleak.VerifyNone(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	b := &pairBackend{
		ctx:      ctx,
		cancel:   cancel,
		mtu:      1500,
		readChan: make(chan []byte),
		sendChan: make(chan []byte),
	}
	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		for ctx.Err() == nil {
			_ = b.SetReadDeadline(time.Now().Add(5 * time.Millisecond))
			_ = b.SetWriteDeadline(time.Now().Add(5 * time.Millisecond))
		}
	}()
	go func() {
		defer wg.Done()
		for ctx.Err() == nil {
			_, _ = b.ReadMessage()
			_ = b.WriteMessage([]byte("x"))
		}
	}()
	time.Sleep(100 * time.Millisecond)
	cancel()
	wg.Wait()
}
