package proxypool

import (
	"context"
	"crypto/tls"
	"errors"
	"sync"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v8/sdk/proxyutil"
	"golang.org/x/net/proxy"
)

// Probe checks an explicit tunnel to Amazon Quick and verifies the destination TLS certificate.
// It sends no Amazon Quick credential or application request.
func Probe(ctx context.Context, raw string) error {
	return probeTLS(ctx, raw, CheckHost+":443", &tls.Config{ServerName: CheckHost, MinVersion: tls.VersionTLS12})
}

func probeTLS(ctx context.Context, raw, address string, config *tls.Config) error {
	d, mode, err := proxyutil.BuildDialer(raw)
	if err != nil || mode != proxyutil.ModeProxy {
		return errors.New("invalid proxy for connectivity check")
	}
	dialer, ok := d.(proxy.ContextDialer)
	if !ok {
		return errors.New("proxy does not support cancellation")
	}
	conn, errDial := dialer.DialContext(ctx, "tcp", address)
	if errDial != nil {
		return errors.New("could not open Amazon Quick proxy tunnel")
	}
	defer func() { _ = conn.Close() }()
	if errTLS := tls.Client(conn, config).HandshakeContext(ctx); errTLS != nil {
		return errors.New("could not establish verified TLS through the proxy")
	}
	return nil
}

// Test performs a bounded number of concurrent checks, stopping on request cancellation.
func (p Pool) Test(ctx context.Context, probe func(context.Context, string) error) (Pool, error) {
	if probe == nil {
		probe = Probe
	}
	out := append([]Entry(nil), p.Proxies...)
	workers := min(8, len(out))
	var wg sync.WaitGroup
	for worker := 0; worker < workers; worker++ {
		wg.Go(func() {
			for i := worker; i < len(out) && ctx.Err() == nil; i += workers {
				start := time.Now()
				alive := probe(ctx, out[i].URL) == nil
				out[i].Check, out[i].Alive = CheckHost, alive
				out[i].LatencyMS = time.Since(start).Milliseconds()
				out[i].LastTested = time.Now().UTC().Format(time.RFC3339)
			}
		})
	}
	wg.Wait()
	if err := ctx.Err(); err != nil {
		return Pool{}, err
	}
	return Pool{Proxies: out}, nil
}

// MergeResults preserves entries imported during a check without publishing a stale snapshot.
func (p *Pool) MergeResults(checked Pool) {
	byURL := make(map[string]Entry, len(checked.Proxies))
	for _, e := range checked.Proxies {
		byURL[e.URL] = e
	}
	for i, e := range p.Proxies {
		if result, ok := byURL[e.URL]; ok {
			p.Proxies[i] = result
		}
	}
}
