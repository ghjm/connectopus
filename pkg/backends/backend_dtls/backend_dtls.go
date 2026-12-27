package backend_dtls

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"fmt"
	"github.com/ghjm/connectopus/pkg/backends"
	"github.com/ghjm/connectopus/pkg/config"
	"github.com/ghjm/connectopus/pkg/proto"
	"github.com/pion/dtls/v3"
	log "github.com/sirupsen/logrus"
	"net"
	"strconv"
	"time"
)

// implements BackendConnection
type dtlsBackend struct {
	conn     net.Conn
	isServer bool
}

// MTU reserves IPv6, UDP and DTLS 1.2 AES-GCM overhead (record header, explicit nonce, tag).
const MTU = 1500 - 40 - 8 - (13 + 8 + 16)

func (b *dtlsBackend) MTU() uint16 {
	return MTU
}

func (b *dtlsBackend) WriteMessage(data []byte) error {
	if len(data) > MTU {
		return backends.ErrExceedsMTU
	}
	n, err := b.conn.Write(data)
	if err != nil {
		return err
	}
	if n != len(data) {
		return fmt.Errorf("expected to write %d bytes but only wrote %d", n, len(data))
	}
	return nil
}

func (b *dtlsBackend) ReadMessage() ([]byte, error) {
	p := make([]byte, MTU)
	n, err := b.conn.Read(p)
	return p[:n], err
}

func (b *dtlsBackend) Close() error {
	return b.conn.Close()
}

func (b *dtlsBackend) SetReadDeadline(t time.Time) error {
	return b.conn.SetReadDeadline(t)
}

func (b *dtlsBackend) SetWriteDeadline(t time.Time) error {
	return b.conn.SetWriteDeadline(t)
}

func (b *dtlsBackend) IsServer() bool {
	return b.isServer
}

type Dialer struct {
	DestAddr           proto.IP
	DestPort           uint16
	Cost               float32
	PSK                string
	InsecureSkipVerify bool
	RootCAs            *x509.CertPool
	ClientCert         *tls.Certificate
}

func (d *Dialer) options() []dtls.ClientOption {
	if d.PSK != "" {
		return []dtls.ClientOption{
			dtls.WithCipherSuites(dtls.TLS_PSK_WITH_AES_128_GCM_SHA256),
			dtls.WithExtendedMasterSecret(dtls.RequireExtendedMasterSecret),
			dtls.WithPSK(func([]byte) ([]byte, error) { return []byte(d.PSK), nil }),
			dtls.WithPSKIdentityHint([]byte("Connectopus DTLS")),
		}
	}
	opts := []dtls.ClientOption{
		dtls.WithInsecureSkipVerify(d.InsecureSkipVerify),
		dtls.WithRootCAs(d.RootCAs),
	}
	if d.ClientCert != nil {
		opts = append(opts, dtls.WithCertificates(*d.ClientCert))
	}
	return opts
}

func handshake(ctx context.Context, conn *dtls.Conn) error {
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	if err := conn.HandshakeContext(ctx); err != nil {
		_ = conn.Close()
		return err
	}
	return nil
}

func (d *Dialer) Run(ctx context.Context, pr backends.ProtocolRunner) error {
	addr := &net.UDPAddr{IP: net.IP(d.DestAddr), Port: int(d.DestPort)}
	opts := d.options()
	go backends.RunDialer(ctx, pr, d.Cost, func() (backends.BackendConnection, error) {
		log.Debugf("dtls dialing %s", addr)
		conn, err := dtls.DialWithOptions("udp", addr, opts...)
		if err != nil {
			return nil, err
		}
		if err := handshake(ctx, conn); err != nil {
			return nil, err
		}
		return &dtlsBackend{
			conn:     conn,
			isServer: false,
		}, nil
	})
	return nil
}

// RunDialerFromConfig runs a dialer from settings in a config.Params
func RunDialerFromConfig(ctx context.Context, pr backends.ProtocolRunner, cost float32, params config.Params) error {
	peer, err := params.RequireHostPort("peer")
	if err != nil {
		return err
	}
	endpoint, err := peer.Resolve(ctx)
	if err != nil {
		return fmt.Errorf("error parsing peer: %w", err)
	}
	d := &Dialer{
		DestAddr: endpoint.IP,
		DestPort: endpoint.Port,
		Cost:     cost,
	}
	psk, ok := params["psk"]
	if ok {
		d.PSK = psk
		for _, p := range []string{"insecure_skip_verify", "root_ca", "client_cert", "client_cert_key"} {
			_, ok := params[p]
			if ok {
				return fmt.Errorf("cannot use certificate setting %s with PSK", p)
			}
		}
	} else {
		isv, ok := params["insecure_skip_verify"]
		if ok {
			d.InsecureSkipVerify, err = strconv.ParseBool(isv)
			if err != nil {
				return fmt.Errorf("error parsing insecure_skip_verify: %w", err)
			}
		}
		rootCA, ok := params["root_ca"]
		if ok {
			pool := x509.NewCertPool()
			ok := pool.AppendCertsFromPEM([]byte(rootCA))
			if !ok {
				return fmt.Errorf("failed to parse any certificataes from root_ca")
			}
			d.RootCAs = pool
		}
		clientCert, ok := params["client_cert"]
		if ok {
			clientKey, ok := params["client_key"]
			if !ok {
				return fmt.Errorf("must supply client_key with client_cert")
			}
			cert, err := tls.X509KeyPair([]byte(clientCert), []byte(clientKey))
			if err != nil {
				return fmt.Errorf("error parsing client certificate: %w", err)
			}
			d.ClientCert = &cert
		}
	}
	return d.Run(ctx, pr)
}

type Listener struct {
	ListenAddr        proto.IP
	ListenPort        uint16
	Cost              float32
	PSK               string
	RequireClientCert bool
	ClientCAs         *x509.CertPool
	Certificate       tls.Certificate
}

func (l *Listener) options() []dtls.ServerOption {
	if l.PSK != "" {
		return []dtls.ServerOption{
			dtls.WithCipherSuites(dtls.TLS_PSK_WITH_AES_128_GCM_SHA256),
			dtls.WithExtendedMasterSecret(dtls.RequireExtendedMasterSecret),
			dtls.WithPSK(func([]byte) ([]byte, error) { return []byte(l.PSK), nil }),
			dtls.WithPSKIdentityHint([]byte("Connectopus DTLS")),
		}
	}
	opts := []dtls.ServerOption{
		dtls.WithCertificates(l.Certificate),
		dtls.WithClientCAs(l.ClientCAs),
	}
	if l.RequireClientCert {
		opts = append(opts, dtls.WithClientAuth(dtls.RequireAndVerifyClientCert))
	}
	return opts
}

func (l *Listener) Run(ctx context.Context, pr backends.ProtocolRunner) (net.Addr, error) {
	addr := &net.UDPAddr{IP: net.IP(l.ListenAddr), Port: int(l.ListenPort)}
	li, err := dtls.ListenWithOptions("udp", addr, l.options()...)
	if err != nil {
		return nil, err
	}
	go func() {
		<-ctx.Done()
		_ = li.Close()
	}()
	type acceptResult struct {
		conn net.Conn
		err  error
	}
	resChan := make(chan acceptResult, 16)
	go func() {
		sem := make(chan struct{}, 16)
		for {
			conn, err := li.Accept()
			if err != nil {
				select {
				case resChan <- acceptResult{err: err}:
				case <-ctx.Done():
				}
				return
			}
			sem <- struct{}{}
			go func(conn net.Conn) {
				defer func() {
					<-sem
				}()
				if err := handshake(ctx, conn.(*dtls.Conn)); err != nil {
					log.Debugf("dtls handshake failed: %v", err)
					_ = conn.Close()
					return
				}
				log.Debugf("dtls connection from %s", conn.RemoteAddr().String())
				select {
				case resChan <- acceptResult{conn: conn}:
				case <-ctx.Done():
					_ = conn.Close()
				}
			}(conn)
		}
	}()
	go backends.RunListener(ctx, pr, l.Cost, func() (backends.BackendConnection, error) {
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case res := <-resChan:
			if res.err != nil {
				return nil, res.err
			}
			return &dtlsBackend{
				conn:     res.conn,
				isServer: true,
			}, nil
		}
	})
	return li.Addr(), nil
}

// RunListenerFromConfig runs a listener from settings in a config.Params
func RunListenerFromConfig(ctx context.Context, pr backends.ProtocolRunner, cost float32, params config.Params) error {
	listenPort, err := params.RequirePort("port")
	if err != nil {
		return fmt.Errorf("invalid port number in listener: %w", err)
	}
	listenIP, err := params.IPOrDefault("listen_ip", "")
	if err != nil {
		return err
	}
	l := &Listener{
		ListenAddr: listenIP,
		ListenPort: listenPort,
		Cost:       cost,
	}
	psk, ok := params["psk"]
	if ok {
		l.PSK = psk
		for _, p := range []string{"server_cert", "server_cert_key", "require_client_cert", "client_ca"} {
			_, ok := params[p]
			if ok {
				return fmt.Errorf("cannot use certificate setting %s with PSK", p)
			}
		}
	} else {
		serverCert, ok := params["server_cert"]
		if !ok {
			return fmt.Errorf("non-PSK listener requires server_cert")
		}
		serverKey, ok := params["server_key"]
		if !ok {
			return fmt.Errorf("non-PSK listener requires server_key")
		}
		cert, err := tls.X509KeyPair([]byte(serverCert), []byte(serverKey))
		if err != nil {
			return fmt.Errorf("error parsing server certificate: %w", err)
		}
		l.Certificate = cert
		rcc, ok := params["require_client_cert"]
		if ok {
			l.RequireClientCert, err = strconv.ParseBool(rcc)
			if err != nil {
				return fmt.Errorf("error parsing require_client_cert: %w", err)
			}
		}
		clientCA, ok := params["client_ca"]
		if ok {
			pool := x509.NewCertPool()
			ok := pool.AppendCertsFromPEM([]byte(clientCA))
			if !ok {
				return fmt.Errorf("failed to parse any certificataes from client_ca")
			}
			l.ClientCAs = pool
		}
	}
	_, err = l.Run(ctx, pr)
	return err
}
