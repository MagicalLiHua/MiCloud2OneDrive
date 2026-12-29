package netdial

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestValidateAndRecommendChunkBytes(t *testing.T) {
	if err := ValidateChunkSize(5 << 20); err != nil {
		t.Fatal(err)
	}
	if err := ValidateChunkSize((5 << 20) + 1); err == nil {
		t.Fatal("expected alignment error")
	}
	if err := ValidateChunkSize(12 << 20); err == nil {
		t.Fatal("expected ceiling error")
	}
	for _, rtt := range []int64{80, 200, 450, 950} {
		if err := ValidateChunkSize(RecommendedChunkBytes(rtt)); err != nil {
			t.Fatalf("recommended chunk for %dms invalid: %v", rtt, err)
		}
	}
}

type dnsHandler http.HandlerFunc

func (h dnsHandler) RoundTrip(r *http.Request) (*http.Response, error) {
	w := httptest.NewRecorder()
	h(w, r)
	return w.Result(), nil
}

func testDoHDialer(t *testing.T, handler dnsHandler) *Dialer {
	t.Helper()
	d, err := New(Options{DoHURL: "https://dns.test/query"})
	if err != nil {
		t.Fatal(err)
	}
	d.dohClient.Transport = handler
	return d
}

func TestDoHRejectsPrivateIPsAndAcceptsPublic(t *testing.T) {
	d := testDoHDialer(t, func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{
			"Status": 0,
			"Answer": []map[string]any{
				{"type": 1, "data": "127.0.0.1"},
				{"type": 1, "data": "10.0.0.1"},
				{"type": 1, "data": "13.107.42.12"},
			},
		})
	})
	ips, err := d.ResolveDoH(context.Background(), "graph.microsoft.com")
	if err != nil {
		t.Fatal(err)
	}
	if len(ips) != 1 || ips[0].String() != "13.107.42.12" {
		t.Fatalf("expected only public IP, got %v", ips)
	}
}

func TestNewRejectsPrivateCandidateIP(t *testing.T) {
	if _, err := New(Options{CandidateIPs: map[string][]string{"graph.microsoft.com": {"192.168.1.1"}}}); err == nil {
		t.Fatal("expected private candidate IP rejection")
	}
}
