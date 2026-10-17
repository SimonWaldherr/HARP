package main

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"sync/atomic"
	"time"
)

// Probe off the registration/renewal path so slow upstreams cannot block leases.
func startGatewayHealth(ctx context.Context, endpoint string) (*atomic.Bool, error) {
	u, err := url.Parse(endpoint)
	if err != nil || u.Host == "" || (u.Scheme != "http" && u.Scheme != "https") {
		return nil, fmt.Errorf("healthCheckURL must be an absolute HTTP(S) URL")
	}
	ready := &atomic.Bool{}
	client := &http.Client{Timeout: 2 * time.Second, Transport: newUpstreamTransport(GatewayConfig{}), CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	go func() {
		defer client.CloseIdleConnections()
		ticker := time.NewTicker(time.Second)
		defer ticker.Stop()
		for {
			ready.Store(probeGatewayHealth(ctx, client, endpoint))
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
			}
		}
	}()
	return ready, nil
}

func probeGatewayHealth(ctx context.Context, client *http.Client, endpoint string) bool {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return false
	}
	resp, err := client.Do(req)
	if err != nil {
		return false
	}
	defer resp.Body.Close()
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
	return resp.StatusCode >= 200 && resp.StatusCode < 300
}
