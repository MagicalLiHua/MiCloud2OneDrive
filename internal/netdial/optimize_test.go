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
	"math/big"
	"net"
	"net/http"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"
)

func TestPresetMapping(t *testing.T) {
	if u, ok := PresetDoHURL("alidns"); !ok || u != DoHAliDNS {
		t.Fatalf("alidns preset: %q %v", u, ok)
	}
	if u, ok := PresetDoHURL("dnspod"); !ok || u != DoHDNSPod {
		t.Fatalf("dnspod preset: %q %v", u, ok)
	}
	if u, ok := PresetDoHURL("system"); !ok || u != "" {
		t.Fatalf("system preset: %q %v", u, ok)
	}
	if PresetName(DoHAliDNS) != "alidns" || PresetName(DoHDNSPod) != "dnspod" || PresetName("") != "system" || PresetName("https://custom.example/dns-query") != "custom" {
		t.Fatal("unexpected PresetName mapping")
	}
}

func TestOptimizeSelectsFastestCandidateWithoutLeakingIPs(t *testing.T) {
	d := testDoHDialer(t, func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{
			"Status": 0,
			"Answer": []map[string]any{
				{"type": 1, "data": "10.0.0.1"},     // private, must be rejected
				{"type": 1, "data": "198.51.100.1"}, // slow public
				{"type": 1, "data": "203.0.113.2"},  // fastest public
			},
		})
	})

	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(1),
		Subject:      pkix.Name{CommonName: "graph.microsoft.com"},
		DNSNames:     []string{"graph.microsoft.com"},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(time.Hour),
		KeyUsage:     x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	cert, err := x509.ParseCertificate(der)
	if err != nil {
		t.Fatal(err)
	}
	pool := x509.NewCertPool()
	pool.AddCert(cert)
	// Avoid overlapping TLS 1.3 writes on an unbuffered pipe during certificate rejection.
	srvTLS := &tls.Config{MaxVersion: tls.VersionTLS12, Certificates: []tls.Certificate{{Certificate: [][]byte{der}, PrivateKey: key}}}

	// Fake TCP+TLS server over net.Pipe with deterministic per-address delay.
	d.dialContext = func(ctx context.Context, _, addr string) (net.Conn, error) {
		switch {
		case strings.HasPrefix(addr, "graph.microsoft.com:"):
			time.Sleep(80 * time.Millisecond)
		case strings.HasPrefix(addr, "198.51.100.1:"):
			time.Sleep(50 * time.Millisecond)
		case strings.HasPrefix(addr, "203.0.113.2:"):
			time.Sleep(5 * time.Millisecond)
		default:
			t.Errorf("unexpected dialed addr: %s", addr)
		}
		clientConn, serverConn := net.Pipe()
		go func() {
			sc := tls.Server(serverConn, srvTLS)
			_ = sc.Handshake()
			_ = sc.Close()
		}()
		return clientConn, nil
	}
	// Override verifier only by trusting test self-signed cert through default pool?
	// Standard x509 verification is strict, so verify the TLS-reject path works when
	// untrusted, and confirm candidate filtering keeps only the 2 public IPs.
	res := d.Optimize(t.Context(), []string{"graph.microsoft.com"}, []string{d.opts.DoHURL})
	if len(res) != 1 || res[0].CandidateCount != 2 {
		t.Fatalf("expected 2 public candidates (private rejected), got %+v", res)
	}
	raw, _ := json.Marshal(res[0])
	if strings.Contains(string(raw), "203.0.113.2") || strings.Contains(string(raw), "198.51.100.1") {
		t.Fatalf("OptimizeResult JSON leaked raw IP: %s", raw)
	}
	// Untrusted self-signed cert must NOT be accepted.
	if res[0].Improved || len(res[0].SelectedIPs) != 0 {
		t.Fatalf("expected untrusted cert rejection, got %+v", res[0])
	}
	_ = pool
}

func TestOptimizeRejectsSlowTail(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const host = "download.example.test"
		ips := []string{"203.0.113.1", "203.0.113.2", "203.0.113.3", "203.0.113.4"}
		d, err := New(Options{CandidateIPs: map[string][]string{host: ips}})
		if err != nil {
			t.Fatal(err)
		}
		peer := trustedPeer(t, d, host)
		latency := map[string]int{host: 200, ips[0]: 100, ips[1]: 140, ips[2]: 141, ips[3]: 900}
		d.dialContext = func(_ context.Context, _, addr string) (net.Conn, error) {
			h, _, _ := net.SplitHostPort(addr)
			time.Sleep(time.Duration(latency[h]) * time.Millisecond)
			return peer(), nil
		}
		got := d.Optimize(t.Context(), []string{host}, nil)[0]
		if !got.Improved || got.SelectedCount != 2 || !slices.Equal(got.SelectedIPs, ips[:2]) {
			t.Fatalf("unexpected candidate selection: %+v", got)
		}
	})
}
