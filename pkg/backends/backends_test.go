package backends

import (
	"context"
	"testing"
	"time"
)

type fakeBackendConn struct {
	closed chan struct{}
}

func (c *fakeBackendConn) MTU() int                         { return 1500 }
func (c *fakeBackendConn) WriteMessage([]byte) error        { return nil }
func (c *fakeBackendConn) ReadMessage() ([]byte, error)     { return nil, nil }
func (c *fakeBackendConn) Close() error                     { close(c.closed); return nil }
func (c *fakeBackendConn) SetReadDeadline(time.Time) error  { return nil }
func (c *fakeBackendConn) SetWriteDeadline(time.Time) error { return nil }
func (c *fakeBackendConn) IsServer() bool                   { return true }

type fakeProtocolRunner struct{}

func (fakeProtocolRunner) RunProtocol(context.Context, float32, BackendConnection) {}

func TestRunListenerClosesAcceptedConnOnCancellation(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	conn := &fakeBackendConn{closed: make(chan struct{})}
	RunListener(ctx, fakeProtocolRunner{}, 1.0, func() (BackendConnection, error) {
		cancel()
		return conn, nil
	})
	select {
	case <-conn.closed:
	default:
		t.Fatal("accepted connection was not closed")
	}
}
