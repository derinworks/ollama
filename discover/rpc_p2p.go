package discover

import (
	"context"
	"log/slog"
	"sync"
	"time"

	"github.com/ollama/ollama/envconfig"
	"github.com/ollama/ollama/p2prpc"
)

// RemotePeerDevice describes a reachable peer GPU discovered over TCP + control-plane HTTP.
// Mapped into ml.DeviceInfo inside discover/runner.go (see patches/03-discover-hook.patch).
type RemotePeerDevice struct {
	Endpoint       p2prpc.PeerEndpoint
	PeerNodeID     string
	TotalVRAMBytes uint64
	FreeVRAMBytes  uint64
	RTT            time.Duration
	Available      bool
}

// ProbeRPCPeers probes all endpoints in OLLAMA_RPC_PEERS concurrently.
// Offline, suspended, or currently leased peers are skipped with a warning so
// node startup and single-node inference never block on sleeping peers.
func ProbeRPCPeers(ctx context.Context) []RemotePeerDevice {
	rawPeers := envconfig.RPCPeers()
	if len(rawPeers) == 0 {
		return nil
	}

	timeout := envconfig.RPCProbeTimeout()
	defaultHTTP := envconfig.RPCHTTPPort()
	client := p2prpc.NewPeerClient(envconfig.RPCNodeID(), envconfig.RPCSecret(), timeout, nil)

	var (
		wg      sync.WaitGroup
		mu      sync.Mutex
		results []RemotePeerDevice
	)

	for _, raw := range rawPeers {
		ep, err := p2prpc.ParsePeer(raw, defaultHTTP)
		if err != nil {
			slog.Warn("p2p-rpc ignoring invalid peer entry", "peer", raw, "error", err)
			continue
		}

		wg.Add(1)
		go func(ep p2prpc.PeerEndpoint) {
			defer wg.Done()

			probeCtx, cancel := context.WithTimeout(ctx, timeout)
			defer cancel()

			rtt, err := p2prpc.ProbeTCP(probeCtx, ep.RPCAddr, timeout)
			if err != nil {
				slog.Warn("p2p-rpc peer TCP unreachable (skipping)", "peer", ep.RPCAddr, "error", err)
				return
			}

			st, err := client.FetchStatus(probeCtx, ep)
			if err != nil {
				slog.Warn("p2p-rpc peer control-plane status failed (skipping)", "peer", ep.HTTPBase, "error", err)
				return
			}

			if !st.WorkerRunning {
				slog.Warn("p2p-rpc peer worker not running (skipping)", "peer", ep.RPCAddr, "node", st.NodeID)
				return
			}

			avail := !st.Leased && !st.LocalBusy && st.FreeVRAMBytes > 0
			dev := RemotePeerDevice{
				Endpoint:       ep,
				PeerNodeID:     st.NodeID,
				TotalVRAMBytes: st.TotalVRAMBytes,
				FreeVRAMBytes:  st.FreeVRAMBytes,
				RTT:            rtt,
				Available:      avail,
			}

			slog.Info("p2p-rpc discovered peer GPU",
				"peer", ep.RPCAddr,
				"node", st.NodeID,
				"free_mib", st.FreeVRAMBytes/(1024*1024),
				"total_mib", st.TotalVRAMBytes/(1024*1024),
				"rtt", rtt.Round(time.Microsecond).String(),
				"available", avail,
			)

			if avail {
				mu.Lock()
				results = append(results, dev)
				mu.Unlock()
			}
		}(ep)
	}

	wg.Wait()
	return results
}
