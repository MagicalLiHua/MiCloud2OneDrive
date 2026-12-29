package netdial

import (
	"bufio"
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"io"
	"net"
	"net/http"
	"net/netip"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"
)

func TestDirectTLSOffersHTTP2(t *testing.T) {
	d, err := New(Options{})
	if err != nil {
		t.Fatal(err)
	}
	want := []string{"h2", "http/1.1"}
	tr := d.Transport()
	if !tr.ForceAttemptHTTP2 || !slices.Equal(tr.TLSClientConfig.NextProtos, want) {
		t.Fatalf("unexpected transport protocols: %v", tr.TLSClientConfig.NextProtos)
	}

	// Inspect the actual ClientHello without trusting an extra root certificate.
	hello := make(chan []string, 1)
	d.dialContext = func(ctx context.Context, network, addr string) (net.Conn, error) {
		client, server := net.Pipe()
		go func() {
			defer server.Close()
			peer := tls.Server(server, &tls.Config{GetConfigForClient: func(h *tls.ClientHelloInfo) (*tls.Config, error) {
				hello <- slices.Clone(h.SupportedProtos)
				return nil, errors.New("stop after ClientHello")
			}})
			_ = peer.HandshakeContext(ctx)
		}()
		return client, nil
	}
	if conn, err := tr.DialTLSContext(t.Context(), "tcp", "example.test:443"); err == nil {
		conn.Close()
		t.Fatal("expected interrupted handshake")
	}
	select {
	case got := <-hello:
		if !slices.Equal(got, want) {
			t.Fatalf("offered %v", got)
		}
	default:
		t.Fatal("missing ClientHello")
	}
}

func TestResolveDoHDualStack(t *testing.T) {
	v4 := netip.MustParseAddr("13.107.42.12")
	v6 := netip.MustParseAddr("2606:4700:4700::1111")
	for _, tc := range []struct {
		fail string
		want []netip.Addr
	}{
		{"none", []netip.Addr{v4, v6}},
		{"AAAA", []netip.Addr{v4}},
		{"A", []netip.Addr{v6}},
		{"both", nil},
	} {
		t.Run(tc.fail, func(t *testing.T) {
			var calls atomic.Int32
			d := testDoHDialer(t, func(w http.ResponseWriter, r *http.Request) {
				calls.Add(1)
				family := r.URL.Query().Get("type")
				if tc.fail == "both" || tc.fail == family {
					w.WriteHeader(http.StatusServiceUnavailable)
					return
				}
				switch family {
				case "A":
					io.WriteString(w, `{"Answer":[{"type":1,"data":"13.107.42.12"},{"type":1,"data":"10.0.0.1"}]}`)
				case "AAAA":
					io.WriteString(w, `{"Answer":[{"type":28,"data":"::1"},{"type":28,"data":"fd00::1"},{"type":28,"data":"2606:4700:4700::1111"}]}`)
				default:
					t.Errorf("unexpected family %q", family)
				}
			})
			got, err := d.ResolveDoH(t.Context(), "example.test")
			if calls.Load() != 2 || !slices.Equal(got, tc.want) || (err != nil) != (tc.want == nil) {
				t.Fatalf("got %v, err=%v, requests=%d", got, err, calls.Load())
			}
		})
	}
}

func TestProbeUsesConfiguredProxy(t *testing.T) {
	var calls atomic.Int32
	d, err := New(Options{ProxyURL: "http://proxy.test:8080"})
	if err != nil {
		t.Fatal(err)
	}
	d.dialContext = func(_ context.Context, _, addr string) (net.Conn, error) {
		if addr != "proxy.test:8080" {
			return nil, errors.New("not the configured proxy")
		}
		client, server := net.Pipe()
		go func() {
			defer server.Close()
			r, err := http.ReadRequest(bufio.NewReader(server))
			if err == nil && r.Method == http.MethodConnect && r.Host == "example.test:443" {
				calls.Add(1)
			}
			io.WriteString(server, "HTTP/1.1 407 Proxy Authentication Required\r\nContent-Length: 0\r\n\r\n")
		}()
		return client, nil
	}
	got := d.Probe(t.Context(), []string{"example.test"})[0]
	if calls.Load() != 1 || got.Mode != "proxy" || got.OK || got.ErrorCode != "CONNECT_FAILED" {
		t.Fatalf("proxy calls=%d result=%+v", calls.Load(), got)
	}
}

// Use a trusted, in-memory TLS peer without changing system trust or disabling verification.
func trustedPeer(t *testing.T, d *Dialer, host string) func() net.Conn {
	t.Helper()
	cert := selfSignedCert(t, host)
	leaf, err := x509.ParseCertificate(cert.Certificate[0])
	if err != nil {
		t.Fatal(err)
	}
	d.tlsBase.RootCAs = x509.NewCertPool()
	d.tlsBase.RootCAs.AddCert(leaf)
	cfg := &tls.Config{Certificates: []tls.Certificate{cert}, MaxVersion: tls.VersionTLS12}
	return func() net.Conn {
		client, server := net.Pipe()
		go func() {
			defer server.Close()
			if tls.Server(server, cfg).Handshake() == nil {
				_, _ = io.Copy(io.Discard, server)
			}
		}()
		return client
	}
}

func TestH1CooldownAndResumption(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const host = "download.example.test"
		d, err := New(Options{CandidateIPs: map[string][]string{host: {"203.0.113.1", "203.0.113.2"}}, ProbeTimeout: 100 * time.Millisecond})
		if err != nil {
			t.Fatal(err)
		}
		peer := trustedPeer(t, d, host)
		h1 := d.TransportH1()
		cache := h1.TLSClientConfig.ClientSessionCache
		if cache == nil || cache != d.Transport().TLSClientConfig.ClientSessionCache || h1.ReadBufferSize != 64<<10 || h1.WriteBufferSize != 64<<10 {
			t.Fatal("missing shared session cache or H1 buffers")
		}
		var attempts []string
		d.dialContext = func(ctx context.Context, _, addr string) (net.Conn, error) {
			attempts = append(attempts, addr)
			if len(attempts) == 1 {
				<-ctx.Done()
				return nil, ctx.Err()
			}
			return peer(), nil
		}
		start := time.Now()
		for i := range 3 {
			conn, err := h1.DialTLSContext(t.Context(), "tcp", host+":443")
			if err != nil {
				t.Fatal(err)
			}
			resumed := conn.(*tls.Conn).ConnectionState().DidResume
			conn.Close()
			if resumed != (i > 0) {
				t.Fatalf("dial %d: resumed=%v", i, resumed)
			}
		}
		want := []string{"203.0.113.1:443", "203.0.113.2:443", "203.0.113.2:443", "203.0.113.2:443"}
		if !slices.Equal(attempts, want) || time.Since(start) != d.opts.ProbeTimeout {
			t.Fatalf("attempts %v in %v", attempts, time.Since(start))
		}
		if ip, ok := d.getCached(host); !ok || ip.String() != "203.0.113.2" {
			t.Fatalf("wrong cached endpoint: %v", ip)
		}
	})
}

func TestManualHandshakeDeadline(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		d, err := New(Options{})
		if err != nil {
			t.Fatal(err)
		}
		client, server := net.Pipe()
		defer server.Close()
		d.dialContext = func(context.Context, string, string) (net.Conn, error) { return client, nil }
		start := time.Now()
		_, err = d.DialTLSContext(t.Context(), "tcp", "example.test:443")
		if !errors.Is(err, context.DeadlineExceeded) || !strings.Contains(err.Error(), "TLS handshake") || time.Since(start) != 10*time.Second {
			t.Fatalf("handshake took %v: %v", time.Since(start), err)
		}
		if _, err := server.Read(make([]byte, 1)); err != io.EOF {
			t.Fatalf("raw connection not closed: %v", err)
		}
		d.dialContext = func(context.Context, string, string) (net.Conn, error) { return nil, context.DeadlineExceeded }
		_, err = d.DialTLSContext(t.Context(), "tcp", "example.test:443")
		if !errors.Is(err, context.DeadlineExceeded) || !strings.Contains(err.Error(), "TCP dial") {
			t.Fatalf("TCP timeout: %v", err)
		}
	})
}

func TestDoHCoalescingAndBackoff(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var requests atomic.Int32
		d := testDoHDialer(t, func(w http.ResponseWriter, req *http.Request) {
			requests.Add(1)
			time.Sleep(time.Millisecond)
			w.WriteHeader(http.StatusServiceUnavailable)
		})
		const host = "example.test"
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		go d.ResolveDoH(ctx, host)
		synctest.Wait()
		for range 16 {
			go func() {
				if _, err := d.ResolveDoH(t.Context(), host); err == nil || errors.Is(err, context.Canceled) {
					t.Errorf("unexpected lookup error: %v", err)
				}
			}()
		}
		synctest.Wait()
		cancel()
		time.Sleep(time.Second)
		_, _ = d.ResolveDoH(t.Context(), host)
		if n := requests.Load(); n != 2 {
			t.Fatalf("want one A/AAAA pair including immediate retry, got %d requests", n)
		}
		_, _ = d.ResolveDoHFrom(t.Context(), host, "https://other.test/query")
		_, _ = d.ResolveDoH(t.Context(), "another.test")
		time.Sleep(15 * time.Second)
		_, _ = d.ResolveDoH(t.Context(), host)
		if n := requests.Load(); n != 8 {
			t.Fatalf("wrong key isolation or expiry, got %d requests", n)
		}
	})
}

func TestDoHDeadlineBackoffAndExplicitCancel(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var requests atomic.Int32
		d := testDoHDialer(t, func(w http.ResponseWriter, r *http.Request) {
			requests.Add(1)
			<-r.Context().Done()
			w.WriteHeader(http.StatusGatewayTimeout)
		})
		const host = "timeout.test"
		ctx, cancel := context.WithCancel(t.Context())
		done := make(chan error, 1)
		go func() { _, err := d.ResolveDoH(ctx, host); done <- err }()
		synctest.Wait()
		cancel()
		if err := <-done; !errors.Is(err, context.Canceled) {
			t.Fatal(err)
		}
		synctest.Wait()

		// Discovery can expire just before the shared resolver's own timeout.
		ctx, stop := context.WithTimeout(t.Context(), d.opts.ProbeTimeout-time.Millisecond)
		defer stop()
		if _, err := d.ResolveDoH(ctx, host); !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("explicit cancellation was cached: %v", err)
		}
		time.Sleep(2 * time.Millisecond)
		synctest.Wait()
		if _, err := d.ResolveDoH(t.Context(), host); err == nil || requests.Load() != 4 {
			t.Fatalf("timeout not cached: requests=%d err=%v", requests.Load(), err)
		}
		time.Sleep(15 * time.Second)
		_, _ = d.ResolveDoH(t.Context(), host)
		if requests.Load() != 6 {
			t.Fatal("negative backoff did not expire")
		}
	})
}
