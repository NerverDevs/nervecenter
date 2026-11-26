package proxypool

import (
	"crypto/tls"
	"crypto/x509"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"sync/atomic"
	"testing"
)

func TestProxyProbeUsesCONNECTAndVerifiesDestinationTLS(t *testing.T) {
	var requests atomic.Int32
	backend := httptest.NewTLSServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		requests.Add(1)
	}))
	t.Cleanup(backend.Close)
	origin, err := url.Parse(backend.URL)
	if err != nil {
		t.Fatal(err)
	}
	var tunnels atomic.Int32
	proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodConnect || r.Host != origin.Host || r.Header.Get("Proxy-Authorization") == "" || r.Header.Get("Authorization") != "" {
			t.Error("invalid proxy tunnel request")
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		tunnels.Add(1)
		upstream, errDial := (&net.Dialer{}).DialContext(r.Context(), "tcp", origin.Host)
		if errDial != nil {
			t.Error(errDial)
			w.WriteHeader(http.StatusBadGateway)
			return
		}
		defer func() { _ = upstream.Close() }()
		client, rw, errHijack := w.(http.Hijacker).Hijack()
		if errHijack != nil {
			t.Error(errHijack)
			return
		}
		defer func() { _ = client.Close() }()
		if _, errWrite := rw.WriteString("HTTP/1.1 200 Connection established\r\n\r\n"); errWrite != nil || rw.Flush() != nil {
			return
		}
		done := make(chan struct{}, 2)
		go func() { _, _ = io.Copy(upstream, rw); done <- struct{}{} }()
		go func() { _, _ = io.Copy(client, upstream); done <- struct{}{} }()
		<-done
		_ = client.Close()
		_ = upstream.Close()
		<-done
	}))
	t.Cleanup(proxy.Close)
	proxyURL, err := url.Parse(proxy.URL)
	if err != nil {
		t.Fatal(err)
	}
	proxyURL.User = url.UserPassword("fixture", "fixture-secret")
	trusted := x509.NewCertPool()
	trusted.AddCert(backend.Certificate())
	ctx := t.Context()
	if err := probeTLS(ctx, proxyURL.String(), origin.Host, &tls.Config{RootCAs: trusted, ServerName: origin.Hostname()}); err != nil {
		t.Fatal(err)
	}
	if err := probeTLS(ctx, proxyURL.String(), origin.Host, &tls.Config{RootCAs: trusted, ServerName: "wrong.example.test"}); err == nil {
		t.Fatal("accepted a proxy tunnel with an invalid server identity")
	}
	if requests.Load() != 0 || tunnels.Load() != 2 {
		t.Fatal("liveness check must use a TLS tunnel but send no application request")
	}
}
