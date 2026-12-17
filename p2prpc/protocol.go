package p2prpc

import (
	"context"
	"crypto/subtle"
	"fmt"
	"net"
	"strconv"
	"strings"
	"time"
)

const (
	// SecretHeader carries the shared secret for /api/internal/rpc/* control calls.
	SecretHeader = "X-Ollama-RPC-Secret"
)

// PeerEndpoint represents a remote peer's ggml-rpc TCP address and its Ollama HTTP control URL.
type PeerEndpoint struct {
	Raw      string `json:"raw"`
	Host     string `json:"host"`
	RPCPort  int    `json:"rpc_port"`
	HTTPPort int    `json:"http_port"`
	RPCAddr  string `json:"rpc_addr"`
	HTTPBase string `json:"http_base"`
}

// ParsePeer parses "host:rpc_port" or "host:rpc_port@http_port" (supports IPv6 in brackets).
func ParsePeer(raw string, defaultHTTPPort int) (PeerEndpoint, error) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return PeerEndpoint{}, fmt.Errorf("empty peer endpoint")
	}

	httpPort := defaultHTTPPort
	if httpPort <= 0 || httpPort > 65535 {
		httpPort = 11434
	}

	rpcPart := s
	if idx := strings.LastIndex(s, "@"); idx != -1 {
		portStr := strings.TrimSpace(s[idx+1:])
		p, err := strconv.Atoi(portStr)
		if err != nil || p <= 0 || p > 65535 {
			return PeerEndpoint{}, fmt.Errorf("invalid http port in peer %q", raw)
		}
		httpPort = p
		rpcPart = strings.TrimSpace(s[:idx])
	}

	host, rpcPortStr, err := net.SplitHostPort(rpcPart)
	if err != nil {
		return PeerEndpoint{}, fmt.Errorf("invalid host:port in peer %q: %w", raw, err)
	}
	rpcPort, err := strconv.Atoi(rpcPortStr)
	if err != nil || rpcPort <= 0 || rpcPort > 65535 {
		return PeerEndpoint{}, fmt.Errorf("invalid rpc port in peer %q", raw)
	}

	rpcAddr := net.JoinHostPort(host, strconv.Itoa(rpcPort))
	httpHostPort := net.JoinHostPort(host, strconv.Itoa(httpPort))
	return PeerEndpoint{
		Raw:      raw,
		Host:     host,
		RPCPort:  rpcPort,
		HTTPPort: httpPort,
		RPCAddr:  rpcAddr,
		HTTPBase: "http://" + httpHostPort,
	}, nil
}

// PeerStatus is returned by GET /api/internal/rpc/status.
type PeerStatus struct {
	NodeID         string    `json:"node_id"`
	RPCListen      string    `json:"rpc_listen"`
	WorkerRunning  bool      `json:"worker_running"`
	TotalVRAMBytes uint64    `json:"total_vram_bytes"`
	FreeVRAMBytes  uint64    `json:"free_vram_bytes"`
	Leased         bool      `json:"leased"`
	LeaseHolder    string    `json:"lease_holder,omitempty"`
	LeaseExpiresAt time.Time `json:"lease_expires_at,omitempty"`
	LocalBusy      bool      `json:"local_busy"`
}

// LeaseRequest asks a peer for exclusive use of its ggml-rpc-server VRAM.
type LeaseRequest struct {
	HolderNodeID   string `json:"holder_node_id"`
	LeaseID        string `json:"lease_id"`
	RequestedBytes uint64 `json:"requested_bytes"`
	TTLSeconds     int    `json:"ttl_seconds"`
	ModelName      string `json:"model_name,omitempty"`
}

// LeaseResponse reports whether the peer granted or denied the lease.
type LeaseResponse struct {
	Granted        bool      `json:"granted"`
	LeaseID        string    `json:"lease_id,omitempty"`
	PeerNodeID     string    `json:"peer_node_id"`
	RPCAddr        string    `json:"rpc_addr,omitempty"`
	FreeVRAMBytes  uint64    `json:"free_vram_bytes"`
	TotalVRAMBytes uint64    `json:"total_vram_bytes"`
	ExpiresAt      time.Time `json:"expires_at,omitempty"`
	Reason         string    `json:"reason,omitempty"`
	TieBreakYield  bool      `json:"tie_break_yield,omitempty"`
}

// HeartbeatRequest renews an active lease before TTL expiry.
type HeartbeatRequest struct {
	HolderNodeID string `json:"holder_node_id"`
	LeaseID      string `json:"lease_id"`
	TTLSeconds   int    `json:"ttl_seconds"`
}

// ProbeTCP verifies that a peer's ggml-rpc TCP socket is reachable and immediately
// closes the connection so the single-threaded ggml-rpc-server accept loop is never held.
func ProbeTCP(ctx context.Context, rpcAddr string, timeout time.Duration) (time.Duration, error) {
	if timeout <= 0 {
		timeout = 2 * time.Second
	}
	dialer := &net.Dialer{Timeout: timeout}
	start := time.Now()
	conn, err := dialer.DialContext(ctx, "tcp", rpcAddr)
	if err != nil {
		return 0, err
	}
	rtt := time.Since(start)
	_ = conn.Close()
	return rtt, nil
}

// ConstantTimeSecretMatch safely compares a configured PSK against a request header value.
func ConstantTimeSecretMatch(expected, provided string) bool {
	if expected == "" {
		return false
	}
	return subtle.ConstantTimeCompare([]byte(expected), []byte(provided)) == 1
}

// ShouldYieldTieBreak breaks symmetric deadlocks when two peers request leases
// from each other simultaneously: the lexicographically smaller node ID wins.
func ShouldYieldTieBreak(localNodeID, remoteNodeID string) bool {
	return localNodeID > remoteNodeID
}
