package envconfig

import (
	"os"
	"strconv"
	"strings"
	"time"
)

// RPCPeers returns the configured peer-to-peer RPC endpoints from OLLAMA_RPC_PEERS.
// Format: comma-separated list of "host:rpc_port" or "host:rpc_port@http_port",
// e.g. "192.168.1.11:50052,192.168.1.12:50052@11434".
func RPCPeers() []string {
	raw := strings.TrimSpace(os.Getenv("OLLAMA_RPC_PEERS"))
	if raw == "" {
		return nil
	}
	parts := strings.Split(raw, ",")
	peers := make([]string, 0, len(parts))
	for _, p := range parts {
		p = strings.TrimSpace(p)
		if p != "" {
			peers = append(peers, p)
		}
	}
	return peers
}

// RPCListen returns the TCP host:port on which this node exposes its local
// ggml-rpc-server worker (e.g. "192.168.1.10:50052"). Empty disables the worker.
func RPCListen() string {
	return strings.TrimSpace(os.Getenv("OLLAMA_RPC_LISTEN"))
}

// RPCSecret returns the pre-shared key used to authenticate internal peer
// control-plane HTTP calls (/api/internal/rpc/*).
func RPCSecret() string {
	return strings.TrimSpace(os.Getenv("OLLAMA_RPC_SECRET"))
}

// RPCRequireSecret enforces that a non-empty OLLAMA_RPC_SECRET is set before
// accepting non-loopback control-plane calls (default: true).
func RPCRequireSecret() bool {
	return rpcBoolEnv("OLLAMA_RPC_REQUIRE_SECRET", true)
}

// RPCCache enables disk tensor caching (-c) on the local ggml-rpc-server worker
// so repeated model loads avoid re-streaming full weights over TCP (default: true).
func RPCCache() bool {
	return rpcBoolEnv("OLLAMA_RPC_CACHE", true)
}

// RPCCacheDir overrides the directory passed via LLAMA_CACHE to the local RPC worker.
func RPCCacheDir() string {
	return strings.TrimSpace(os.Getenv("OLLAMA_RPC_CACHE_DIR"))
}

// RPCDevices optionally restricts which local devices the RPC worker exposes
// (passed as -d / --device, e.g. "CUDA0").
func RPCDevices() string {
	return strings.TrimSpace(os.Getenv("OLLAMA_RPC_DEVICES"))
}

// RPCNodeID returns a stable node identifier used for lease ownership and
// deterministic anti-deadlock tie-breaking. Defaults to the system hostname.
func RPCNodeID() string {
	if id := strings.TrimSpace(os.Getenv("OLLAMA_RPC_NODE_ID")); id != "" {
		return id
	}
	host, err := os.Hostname()
	if err != nil || strings.TrimSpace(host) == "" {
		return "ollama-node-unknown"
	}
	return host
}

// RPCHTTPPort returns the default Ollama HTTP API port used to contact peers'
// /api/internal/rpc/* lease endpoints when not explicitly specified with @port.
func RPCHTTPPort() int {
	raw := strings.TrimSpace(os.Getenv("OLLAMA_RPC_HTTP_PORT"))
	if raw == "" {
		return 11434
	}
	v, err := strconv.Atoi(raw)
	if err != nil || v <= 0 || v > 65535 {
		return 11434
	}
	return v
}

// RPCLeaseTTL returns the duration of a remote peer VRAM lease before automatic expiry.
func RPCLeaseTTL() time.Duration {
	return rpcDurationEnv("OLLAMA_RPC_LEASE_TTL", 45*time.Second)
}

// RPCProbeTimeout returns the per-peer TCP/HTTP probe timeout during discovery.
func RPCProbeTimeout() time.Duration {
	return rpcDurationEnv("OLLAMA_RPC_PROBE_TIMEOUT", 2*time.Second)
}

// RPCPeerEnabled reports whether either peer client or local worker mode is configured.
func RPCPeerEnabled() bool {
	return len(RPCPeers()) > 0 || RPCListen() != ""
}

func rpcBoolEnv(key string, def bool) bool {
	raw := strings.TrimSpace(os.Getenv(key))
	if raw == "" {
		return def
	}
	v, err := strconv.ParseBool(raw)
	if err != nil {
		return def
	}
	return v
}

func rpcDurationEnv(key string, def time.Duration) time.Duration {
	raw := strings.TrimSpace(os.Getenv(key))
	if raw == "" {
		return def
	}
	d, err := time.ParseDuration(raw)
	if err != nil || d <= 0 {
		return def
	}
	return d
}
