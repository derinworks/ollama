package p2prpc

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"testing"
	"time"
)

func TestParsePeer(t *testing.T) {
	ep, err := ParsePeer("192.168.1.20:50052", 11434)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if ep.RPCAddr != "192.168.1.20:50052" || ep.HTTPBase != "http://192.168.1.20:11434" {
		t.Fatalf("unexpected parsed endpoint: %+v", ep)
	}

	ep2, err := ParsePeer("10.0.0.5:50055@11435", 11434)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if ep2.RPCAddr != "10.0.0.5:50055" || ep2.HTTPBase != "http://10.0.0.5:11435" {
		t.Fatalf("unexpected parsed endpoint with custom http port: %+v", ep2)
	}
}

func TestLocalLeaseExclusivityAndExpiry(t *testing.T) {
	const vram16G = uint64(16) << 30
	mgr := NewLocalLeaseManager(
		"node-b",
		"192.168.1.20:50052",
		2*time.Second,
		func(context.Context) (uint64, uint64) { return vram16G, vram16G },
		func() bool { return true },
		nil,
	)

	res1 := mgr.Acquire(context.Background(), LeaseRequest{
		HolderNodeID: "node-a",
		LeaseID:      "lease-1",
		TTLSeconds:   1,
	})
	if !res1.Granted {
		t.Fatalf("expected initial lease to be granted, got %+v", res1)
	}

	res2 := mgr.Acquire(context.Background(), LeaseRequest{
		HolderNodeID: "node-c",
		LeaseID:      "lease-2",
		TTLSeconds:   5,
	})
	if res2.Granted {
		t.Fatalf("expected second holder to be rejected while leased")
	}

	if err := mgr.BeginLocalUse(); err == nil {
		t.Fatalf("expected BeginLocalUse to fail while VRAM is leased")
	}

	time.Sleep(1100 * time.Millisecond)

	res3 := mgr.Acquire(context.Background(), LeaseRequest{
		HolderNodeID: "node-c",
		LeaseID:      "lease-2",
		TTLSeconds:   5,
	})
	if !res3.Granted {
		t.Fatalf("expected lease after expiry to succeed, got %+v", res3)
	}
}

func TestTieBreakDeterministic(t *testing.T) {
	if ShouldYieldTieBreak("node-a", "node-b") {
		t.Fatalf("node-a should win tie-break over node-b")
	}
	if !ShouldYieldTieBreak("node-b", "node-a") {
		t.Fatalf("node-b should yield tie-break to node-a")
	}
}

func TestPeerClientHTTPFlow(t *testing.T) {
	const secret = "test-shared-secret"
	mgr := NewLocalLeaseManager(
		"node-b",
		"127.0.0.1:50052",
		10*time.Second,
		func(context.Context) (uint64, uint64) { return 16 << 30, 14 << 30 },
		func() bool { return true },
		nil,
	)

	mux := http.NewServeMux()
	mux.HandleFunc("/api/internal/rpc/lease", func(w http.ResponseWriter, r *http.Request) {
		if !ConstantTimeSecretMatch(secret, r.Header.Get(SecretHeader)) {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		switch r.Method {
		case http.MethodPost:
			var req LeaseRequest
			_ = json.NewDecoder(r.Body).Decode(&req)
			_ = json.NewEncoder(w).Encode(mgr.Acquire(r.Context(), req))
		case http.MethodDelete:
			mgr.Release(r.URL.Query().Get("holder"), r.URL.Query().Get("lease_id"))
			w.WriteHeader(http.StatusNoContent)
		}
	})
	mux.HandleFunc("/api/internal/rpc/heartbeat", func(w http.ResponseWriter, r *http.Request) {
		if !ConstantTimeSecretMatch(secret, r.Header.Get(SecretHeader)) {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		var req HeartbeatRequest
		_ = json.NewDecoder(r.Body).Decode(&req)
		_ = json.NewEncoder(w).Encode(mgr.Heartbeat(req))
	})

	ts := httptest.NewServer(mux)
	defer ts.Close()

	u, _ := url.Parse(ts.URL)
	port, _ := strconv.Atoi(u.Port())
	ep := PeerEndpoint{
		Host:     u.Hostname(),
		RPCPort:  50052,
		HTTPPort: port,
		RPCAddr:  u.Hostname() + ":50052",
		HTTPBase: ts.URL,
	}

	client := NewPeerClient("node-a", secret, 2*time.Second, nil)
	set, err := client.AcquirePeers(context.Background(), []PeerEndpoint{ep}, 10<<30, 10*time.Second, "gemma4:26b")
	if err != nil {
		t.Fatalf("AcquirePeers failed: %v", err)
	}
	if len(set.Leases()) != 1 {
		t.Fatalf("expected 1 leased peer, got %d", len(set.Leases()))
	}
	set.Close()

	st := mgr.Status(context.Background())
	if st.Leased {
		t.Fatalf("expected lease to be released after Close()")
	}
}
