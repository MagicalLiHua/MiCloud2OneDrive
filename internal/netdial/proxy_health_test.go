package netdial

import (
	"crypto/x509"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestProbeProxyHealthUnconfiguredAndInvalid(t *testing.T) {
	if got := ProbeProxyHealth(t.Context(), ProxyHealthOptions{}); got.Status != "unconfigured" || got.ErrorCode != "missing_proxy" || got.Reachable {
		t.Fatalf("unconfigured result: %+v", got)
	}
	got := ProbeProxyHealth(t.Context(), ProxyHealthOptions{ProxyURL: "not a URL"})
	if got.Status != "unreachable" || got.ErrorCode != "invalid_url" {
		t.Fatalf("invalid result: %+v", got)
	}
}

func TestProbeProxyHealthWithPrivateTLSRoot(t *testing.T) {
	data := strings.Repeat("x", 64<<10)
	srv := newTLSServerOrSkip(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/probe":
			w.WriteHeader(http.StatusNoContent)
		case "/sample":
			w.WriteHeader(http.StatusPartialContent)
			_, _ = io.WriteString(w, data)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()
	pool := x509.NewCertPool()
	pool.AddCert(srv.Certificate())
	tr := srv.Client().Transport.(*http.Transport).Clone()
	tr.TLSClientConfig = tr.TLSClientConfig.Clone()
	tr.TLSClientConfig.RootCAs = pool
	tr.Proxy = nil
	tr.DisableKeepAlives = true
	got := probeProxyHealth(t.Context(), ProxyHealthOptions{
		ProxyURL:          "http://proxy.invalid:17890",
		ProbeURL:          srv.URL + "/probe",
		SampleURL:         srv.URL + "/sample",
		MaxSampleBytes:    32 << 10,
		Timeout:           time.Second,
		SlowThresholdKBps: 100000,
	}, tr)
	if !got.Reachable || got.Status != "slow" || got.HTTPStatus != http.StatusNoContent || got.SampledBytes != 32<<10 || got.ErrorCode != "" {
		t.Fatalf("health result: %+v", got)
	}
	if got.DownloadKBps <= 0 || got.RTTMs < 0 || got.TTFBMs < 0 {
		t.Fatalf("missing timings: %+v", got)
	}
}

func newTLSServerOrSkip(t *testing.T, h http.Handler) (srv *httptest.Server) {
	t.Helper()
	defer func() {
		if recover() != nil {
			t.Skip("loopback listeners unavailable in this environment")
		}
	}()
	return httptest.NewTLSServer(h)
}

func TestProbeProxyHealthRejectsRedirectAndHTTPURL(t *testing.T) {
	got := ProbeProxyHealth(t.Context(), ProxyHealthOptions{ProxyURL: "http://127.0.0.1:17890", ProbeURL: "http://example.invalid"})
	if got.ErrorCode != "invalid_url" {
		t.Fatalf("expected invalid URL: %+v", got)
	}
}

func TestProbeProxyHealthAcceptsSocksAndAuthSchemes(t *testing.T) {
	for _, proxyURL := range []string{
		"socks5://127.0.0.1:1",
		"socks5h://127.0.0.1:1",
		"http://user:pass@127.0.0.1:1",
	} {
		got := ProbeProxyHealth(t.Context(), ProxyHealthOptions{
			ProxyURL: proxyURL,
			Timeout:  300 * time.Millisecond,
		})
		if got.ErrorCode == "invalid_url" {
			t.Fatalf("expected scheme to be accepted for %q, got %+v", proxyURL, got)
		}
		if got.Reachable || got.Status != "unreachable" {
			t.Fatalf("unexpected reachable result: %+v", got)
		}
	}
}
