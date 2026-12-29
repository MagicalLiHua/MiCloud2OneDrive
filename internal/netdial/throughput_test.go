package netdial

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/json"
	"errors"
	"math/big"
	"net"
	"net/netip"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
)

func selfSignedCert(t *testing.T, dnsName string) tls.Certificate {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(1),
		Subject:      pkix.Name{CommonName: dnsName},
		DNSNames:     []string{dnsName},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(time.Hour),
		KeyUsage:     x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	return tls.Certificate{Certificate: [][]byte{der}, PrivateKey: key}
}

func TestProbeThroughputStrictTLSAndSNI(t *testing.T) {
	host := "download.example.test"
	cert := selfSignedCert(t, host)

	d, err := New(Options{ProbeTimeout: 2 * time.Second})
	if err != nil {
		t.Fatal(err)
	}

	client, conn := net.Pipe()
	defer client.Close()

	var mu sync.Mutex
	var gotSNI string
	var gotProtos []string
	done := make(chan struct{})
	go func() {
		defer close(done)
		defer conn.Close()
		sc := tls.Server(conn, &tls.Config{
			MaxVersion:   tls.VersionTLS12, // Avoid overlapping TLS 1.3 writes on net.Pipe.
			Certificates: []tls.Certificate{cert},
			GetConfigForClient: func(h *tls.ClientHelloInfo) (*tls.Config, error) {
				mu.Lock()
				gotSNI = h.ServerName
				gotProtos = slices.Clone(h.SupportedProtos)
				mu.Unlock()
				return nil, nil
			},
		})
		_ = sc.Handshake()
	}()

	d.dialContext = func(ctx context.Context, network, addr string) (net.Conn, error) {
		if addr != "203.0.113.10:443" {
			t.Errorf("unexpected dialed addr: %s", addr)
		}
		return client, nil
	}

	res := d.ProbeThroughput(t.Context(), "https://"+host+"/sample.bin", host, []netip.Addr{
		netip.MustParseAddr("203.0.113.10"),
	})
	<-done
	if len(res) != 1 || res[0].OK || res[0].ErrorCode != "CONNECT_FAILED" {
		t.Fatalf("expected strict TLS rejection of self-signed cert, got %+v", res)
	}
	mu.Lock()
	defer mu.Unlock()
	if gotSNI != host {
		t.Fatalf("expected SNI %q, got %q", host, gotSNI)
	}
	if !slices.Equal(gotProtos, []string{"http/1.1"}) {
		t.Fatalf("expected HTTP/1.1 ALPN only, got %v", gotProtos)
	}
}

func TestProbeThroughputRejectsPrivateIPsAndInvalidURL(t *testing.T) {
	d, err := New(Options{ProbeTimeout: time.Second})
	if err != nil {
		t.Fatal(err)
	}
	dialed := false
	d.dialContext = func(_ context.Context, _, _ string) (net.Conn, error) {
		dialed = true
		return nil, errors.New("must not dial")
	}

	// Private, loopback, and link-local candidates must be rejected without dialing.
	res := d.ProbeThroughput(t.Context(), "https://cdn.example.test/file", "cdn.example.test", []netip.Addr{
		netip.MustParseAddr("10.0.0.1"),
		netip.MustParseAddr("127.0.0.1"),
		netip.MustParseAddr("169.254.1.1"),
		netip.MustParseAddr("192.168.1.5"),
		netip.MustParseAddr("fe80::1"),
	})
	if dialed {
		t.Fatal("dialContext was called for disallowed IP")
	}
	for i, r := range res {
		if r.OK || r.ErrorCode != "DISALLOWED_IP" {
			t.Fatalf("candidate %d expected DISALLOWED_IP, got %+v", i, r)
		}
	}

	// Non-HTTPS URLs must be rejected immediately.
	bad := d.ProbeThroughput(t.Context(), "http://cdn.example.test/file", "cdn.example.test", []netip.Addr{
		netip.MustParseAddr("203.0.113.5"),
	})
	if dialed || len(bad) != 1 || bad[0].OK || bad[0].ErrorCode != "INVALID_URL" {
		t.Fatalf("expected INVALID_URL rejection without dialing, got %+v", bad)
	}
}

func TestProbeThroughputJSONRedactsIPAndRankOrder(t *testing.T) {
	rawResults := []ThroughputResult{
		{IP: netip.MustParseAddr("203.0.113.1"), Host: "cdn.example.test", OK: false, ErrorCode: "CONNECT_FAILED"},
		{IP: netip.MustParseAddr("203.0.113.2"), Host: "cdn.example.test", OK: true, BytesRead: 524288, ElapsedMs: 200, BytesPerSec: 2_621_440},
		{IP: netip.MustParseAddr("203.0.113.3"), Host: "cdn.example.test", OK: true, BytesRead: 524288, ElapsedMs: 100, BytesPerSec: 5_242_880},
		{IP: netip.MustParseAddr("203.0.113.4"), Host: "cdn.example.test", OK: true, BytesRead: 524288, ElapsedMs: 90, BytesPerSec: 5_242_880},
	}

	ranked := RankByThroughput(rawResults)
	// Original slice must not be mutated.
	if rawResults[0].OK {
		t.Fatal("RankByThroughput mutated input slice")
	}
	wantOrder := []string{"203.0.113.4", "203.0.113.3", "203.0.113.2", "203.0.113.1"}
	for i, want := range wantOrder {
		if ranked[i].IP.String() != want {
			t.Fatalf("rank[%d] got %s want %s", i, ranked[i].IP, want)
		}
	}

	b, err := json.Marshal(ranked)
	if err != nil {
		t.Fatal(err)
	}
	js := string(b)
	for _, ip := range wantOrder {
		if strings.Contains(js, ip) {
			t.Fatalf("ThroughputResult JSON leaked IP %s: %s", ip, js)
		}
	}
}

func TestTransportH1RoundRobinStripingAndFallback(t *testing.T) {
	host := "storage.example.test"
	ips := []string{"203.0.113.1", "203.0.113.2", "203.0.113.3"}
	d, err := New(Options{
		CandidateIPs: map[string][]string{host: ips},
		ProbeTimeout: time.Second,
	})
	if err != nil {
		t.Fatal(err)
	}

	var mu sync.Mutex
	var dialed []string
	var failSet = map[string]bool{}
	var seenProtos [][]string

	d.dialContext = func(ctx context.Context, _, addr string) (net.Conn, error) {
		mu.Lock()
		dialed = append(dialed, addr)
		shouldFail := failSet[addr]
		mu.Unlock()
		if shouldFail {
			return nil, errors.New("simulated candidate failure")
		}
		client, server := net.Pipe()
		go func() {
			defer server.Close()
			sc := tls.Server(server, &tls.Config{
				GetConfigForClient: func(h *tls.ClientHelloInfo) (*tls.Config, error) {
					mu.Lock()
					seenProtos = append(seenProtos, slices.Clone(h.SupportedProtos))
					mu.Unlock()
					return nil, errors.New("stop after ClientHello")
				},
			})
			_ = sc.HandshakeContext(ctx)
		}()
		return client, nil
	}

	tr := d.TransportH1()
	// Expire the cooldown between rounds so all three IPs are eligible again.
	now := time.Now()
	d.now = func() time.Time { return now }
	for range 6 {
		now = now.Add(2 * time.Minute)
		if c, err := tr.DialTLSContext(t.Context(), "tcp", net.JoinHostPort(host, "443")); err == nil {
			_ = c.Close()
			t.Fatal("expected handshake stop error")
		}
	}

	// Without advancing time, all candidates are cooling; only DNS should be tried.
	if c, err := tr.DialTLSContext(t.Context(), "tcp", host+":443"); err == nil {
		c.Close()
		t.Fatal("expected handshake stop error")
	}
	mu.Lock()
	defer mu.Unlock()
	if len(dialed) != 6*4+1 || dialed[24] != host+":443" {
		t.Fatalf("expected six full rounds then only DNS, got %v", dialed)
	}
	// First IP attempted on each of the 6 calls must stripe 1,2,3,1,2,3.
	for i := range 6 {
		wantFirst := net.JoinHostPort(ips[i%3], "443")
		gotFirst := dialed[i*4]
		if gotFirst != wantFirst {
			t.Fatalf("call %d started at %s, want %s (all=%v)", i, gotFirst, wantFirst, dialed)
		}
		wantFallback := net.JoinHostPort(host, "443")
		if gotFallback := dialed[i*4+3]; gotFallback != wantFallback {
			t.Fatalf("call %d fallback dialed %s, want %s", i, gotFallback, wantFallback)
		}
	}
	for i, protos := range seenProtos {
		if !slices.Equal(protos, []string{"http/1.1"}) {
			t.Fatalf("dial %d offered ALPN %v, want [http/1.1]", i, protos)
		}
	}

	// Verify nextRRIndex alone distributes evenly across N candidates.
	counts := make([]int, 3)
	for range 30 {
		counts[d.nextRRIndex("rr.test", 3)]++
	}
	if counts[0] != 10 || counts[1] != 10 || counts[2] != 10 {
		t.Fatalf("uneven round-robin distribution: %v", counts)
	}
}

func TestOptimizeWithOptionsSampleURLHostMismatch(t *testing.T) {
	d, err := New(Options{
		CandidateIPs: map[string][]string{"graph.microsoft.com": {"203.0.113.9"}},
		ProbeTimeout: 500 * time.Millisecond,
	})
	if err != nil {
		t.Fatal(err)
	}
	d.dialContext = func(_ context.Context, _, _ string) (net.Conn, error) {
		return nil, errors.New("offline")
	}
	if sampleMatchesHost("https://other.example.com/sample", "graph.microsoft.com") {
		t.Fatal("mismatched host must not match")
	}
	if !sampleMatchesHost("https://graph.microsoft.com/sample", "GRAPH.MICROSOFT.COM") {
		t.Fatal("case-insensitive host should match")
	}
	res := d.OptimizeWithOptions(t.Context(), []string{"graph.microsoft.com"}, nil, OptimizeOptions{
		SampleURL: "https://other.example.com/sample",
	})
	if len(res) != 1 || res[0].ErrorCode != "CONNECT_FAILED" {
		t.Fatalf("unexpected optimize result: %+v", res)
	}
}
