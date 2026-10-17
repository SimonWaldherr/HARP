package harpserver

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"fmt"
	"log"
	"os"
	"time"

	pb "github.com/SimonWaldherr/HARP/harp"
	"google.golang.org/grpc"
	"google.golang.org/grpc/backoff"
	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/keepalive"
)

// serveWithFailover retains a ClientConn for each configured relay. Failed
// handshakes and disconnected streams advance to the next relay; requests and
// established WebSockets are never replayed or migrated by this layer.
func serveWithFailover(ctx context.Context, primary string, alternatives []string, tlsOptions *TLSOptions, identity *IdentityOptions, interval time.Duration, reconnect bool, serve func(context.Context, *grpc.ClientConn) (time.Duration, error)) error {
	if identity != nil {
		if identity.EnrollmentTokenFile != "" && tlsOptions == nil {
			return fmt.Errorf("enrollment requires verified TLS")
		}
		if _, err := pb.LoadIdentity(identity.PrivateKeyFile); err != nil {
			return fmt.Errorf("load identity: %w", err)
		}
	}
	targets := []string{}
	seen := map[string]bool{}
	for _, target := range append([]string{primary}, alternatives...) {
		if target != "" && !seen[target] {
			targets = append(targets, target)
			seen[target] = true
		}
	}
	if len(targets) == 0 {
		return fmt.Errorf("at least one proxy address is required")
	}
	conns := []*grpc.ClientConn{}
	defer func() {
		for _, conn := range conns {
			conn.Close()
		}
	}()
	for _, target := range targets {
		conn, err := newHarpClientConn(target, interval, tlsOptions)
		if err != nil {
			return err
		}
		conns = append(conns, conn)
	}
	retry := newReconnectBackoff(interval, primary)
	for attempt := 0; ; attempt++ {
		index := attempt % len(conns)
		connectedFor, err := serve(ctx, conns[index])
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if !reconnect {
			return err
		}
		if connectedFor >= stableConnectionDuration {
			retry.Reset()
		}
		delay := retry.Next()
		log.Printf("HARP relay %s disconnected: %v; retrying in %s", targets[index], err, delay)
		if err := waitForReconnect(ctx, delay); err != nil {
			return err
		}
	}
}

const (
	defaultReconnectInterval = 5 * time.Second
	maxReconnectDelay        = time.Minute
	stableConnectionDuration = 30 * time.Second
)

type reconnectBackoff struct {
	base    time.Duration
	current time.Duration
	max     time.Duration
	state   uint64
}

func newReconnectBackoff(base time.Duration, identity string) *reconnectBackoff {
	if base <= 0 {
		base = defaultReconnectInterval
	}
	state := uint64(time.Now().UnixNano())
	for i := range identity {
		state = state*1099511628211 ^ uint64(identity[i])
	}
	if state == 0 {
		state = 1
	}
	maxDelay := maxReconnectDelay
	if base > maxDelay {
		maxDelay = base
	}
	return &reconnectBackoff{base: base, current: base, max: maxDelay, state: state}
}

func (b *reconnectBackoff) Next() time.Duration {
	delay := b.current
	b.state ^= b.state << 13
	b.state ^= b.state >> 7
	b.state ^= b.state << 17
	// Apply ±20% jitter without using the globally locked math/rand source.
	jitterPermille := int64(b.state%401) - 200
	delay += time.Duration(int64(delay) * jitterPermille / 1000)

	if b.current < b.max {
		b.current *= 2
		if b.current > b.max || b.current < 0 {
			b.current = b.max
		}
	}
	return delay
}

func (b *reconnectBackoff) Reset() {
	b.current = b.base
}

func waitForReconnect(ctx context.Context, delay time.Duration) error {
	timer := time.NewTimer(delay)
	defer timer.Stop()
	select {
	case <-timer.C:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// TLSOptions enables verified TLS, optionally using a private CA and client certificate.
type TLSOptions struct {
	ServerName string `json:"serverName"`
	CAFile     string `json:"caFile"`
	CertFile   string `json:"certFile"`
	KeyFile    string `json:"keyFile"`
}

func newHarpClientConn(target string, reconnectInterval time.Duration, options ...*TLSOptions) (*grpc.ClientConn, error) {
	var transport credentials.TransportCredentials = insecure.NewCredentials()
	if len(options) > 0 && options[0] != nil {
		o := options[0]
		cfg := &tls.Config{MinVersion: tls.VersionTLS12, ServerName: o.ServerName}
		if o.CAFile != "" {
			data, err := os.ReadFile(o.CAFile)
			if err != nil {
				return nil, err
			}
			cfg.RootCAs = x509.NewCertPool()
			if !cfg.RootCAs.AppendCertsFromPEM(data) {
				return nil, fmt.Errorf("no CA certificates in %s", o.CAFile)
			}
		}
		if o.CertFile != "" || o.KeyFile != "" {
			cert, err := tls.LoadX509KeyPair(o.CertFile, o.KeyFile)
			if err != nil {
				return nil, err
			}
			cfg.Certificates = []tls.Certificate{cert}
		}
		transport = credentials.NewTLS(cfg)
	}
	baseDelay := reconnectInterval
	if baseDelay <= 0 || baseDelay > defaultReconnectInterval {
		baseDelay = defaultReconnectInterval
	}
	return grpc.NewClient(
		target,
		grpc.WithTransportCredentials(transport),
		grpc.WithKeepaliveParams(keepalive.ClientParameters{
			Time:                10 * time.Second,
			Timeout:             5 * time.Second,
			PermitWithoutStream: true,
		}),
		grpc.WithConnectParams(grpc.ConnectParams{
			Backoff: backoff.Config{
				BaseDelay:  baseDelay,
				Multiplier: 1.6,
				Jitter:     0.2,
				MaxDelay:   maxReconnectDelay,
			},
			MinConnectTimeout: 5 * time.Second,
		}),
	)
}
