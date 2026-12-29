package netdial

import (
	"bufio"
	"context"
	"crypto/tls"
	"errors"
	"io"
	"net"
	"net/http"
	"net/netip"
	"slices"
	"sync/atomic"
	"testing"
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
