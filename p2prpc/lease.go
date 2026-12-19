package p2prpc

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/url"
	"sync"
	"time"
)

// VRAMStatsProvider returns this node's current local GPU (totalBytes, freeBytes).
type VRAMStatsProvider func(ctx context.Context) (totalBytes uint64, freeBytes uint64)

// BeforeGrantHook is invoked before granting a peer VRAM lease (e.g. to unload
// idle local runners so the peer gets maximum contiguous VRAM).
type BeforeGrantHook func(ctx context.Context) error

// LocalLeaseManager guards this node's local GPU VRAM against concurrent
// single-client ggml-rpc collisions and local-vs-remote races.
type LocalLeaseManager struct {
	mu           sync.Mutex
	nodeID       string
	rpcListen    string
	defaultTTL   time.Duration
	vramProvider VRAMStatsProvider
	workerAlive  func() bool
	beforeGrant  BeforeGrantHook

	// Active remote lease state
	leaseID   string
	holderID  string
	modelName string
	expiresAt time.Time

	// Local inference state (prevents granting a remote lease while local node is actively loading/inferencing)
	localBusyCount int
	acquiringPeer  bool
}

// NewLocalLeaseManager constructs a lease coordinator for this node.
func NewLocalLeaseManager(
	nodeID string,
	rpcListen string,
	defaultTTL time.Duration,
	vramProvider VRAMStatsProvider,
	workerAlive func() bool,
	beforeGrant BeforeGrantHook,
) *LocalLeaseManager {
	if defaultTTL <= 0 {
		defaultTTL = 45 * time.Second
	}
	return &LocalLeaseManager{
		nodeID:       nodeID,
		rpcListen:    rpcListen,
		defaultTTL:   defaultTTL,
		vramProvider: vramProvider,
		workerAlive:  workerAlive,
		beforeGrant:  beforeGrant,
	}
}

func (m *LocalLeaseManager) expireIfNeededLocked(now time.Time) {
	if m.leaseID != "" && !now.Before(m.expiresAt) {
		slog.Info("p2p-rpc lease expired", "lease_id", m.leaseID, "holder", m.holderID)
		m.leaseID = ""
		m.holderID = ""
		m.modelName = ""
		m.expiresAt = time.Time{}
	}
}

// BeginLocalUse marks local inference activity.
// Returns an error if a remote peer currently holds an active VRAM lease.
func (m *LocalLeaseManager) BeginLocalUse() error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.expireIfNeededLocked(time.Now())
	if m.leaseID != "" {
		return fmt.Errorf("local GPU VRAM is currently leased to peer %s until %s", m.holderID, m.expiresAt.Format(time.RFC3339))
	}
	m.localBusyCount++
	return nil
}

// EndLocalUse marks one local inference session complete.
func (m *LocalLeaseManager) EndLocalUse() {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.localBusyCount > 0 {
		m.localBusyCount--
	}
}

// SetAcquiringPeer marks whether this node is currently attempting to acquire remote leases.
func (m *LocalLeaseManager) SetAcquiringPeer(v bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.acquiringPeer = v
}

// Status returns a snapshot of this node's VRAM and lease state.
func (m *LocalLeaseManager) Status(ctx context.Context) PeerStatus {
	var total, free uint64
	if m.vramProvider != nil {
		total, free = m.vramProvider(ctx)
	}
	alive := false
	if m.workerAlive != nil {
		alive = m.workerAlive()
	}

	m.mu.Lock()
	defer m.mu.Unlock()
	m.expireIfNeededLocked(time.Now())

	return PeerStatus{
		NodeID:         m.nodeID,
		RPCListen:      m.rpcListen,
		WorkerRunning:  alive,
		TotalVRAMBytes: total,
		FreeVRAMBytes:  free,
		Leased:         m.leaseID != "",
		LeaseHolder:    m.holderID,
		LeaseExpiresAt: m.expiresAt,
		LocalBusy:      m.localBusyCount > 0,
	}
}

// Acquire attempts to grant an exclusive VRAM lease to a requesting peer.
func (m *LocalLeaseManager) Acquire(ctx context.Context, req LeaseRequest) LeaseResponse {
	now := time.Now()
	ttl := time.Duration(req.TTLSeconds) * time.Second
	if ttl <= 0 {
		ttl = m.defaultTTL
	}
	if ttl > 5*time.Minute {
		ttl = 5 * time.Minute
	}

	m.mu.Lock()
	m.expireIfNeededLocked(now)

	if m.workerAlive != nil && !m.workerAlive() {
		m.mu.Unlock()
		return LeaseResponse{
			Granted:    false,
			PeerNodeID: m.nodeID,
			Reason:     "local ggml-rpc-server worker is not running",
		}
	}

	if req.HolderNodeID == "" || req.LeaseID == "" {
		m.mu.Unlock()
		return LeaseResponse{
			Granted:    false,
			PeerNodeID: m.nodeID,
			Reason:     "holder_node_id and lease_id are required",
		}
	}

	// Symmetric deadlock tie-breaking: if we are also actively trying to acquire peers,
	// yield only if our node ID is lexicographically greater than the remote requester.
	if m.acquiringPeer && !ShouldYieldTieBreak(m.nodeID, req.HolderNodeID) {
		m.mu.Unlock()
		return LeaseResponse{
			Granted:       false,
			PeerNodeID:    m.nodeID,
			Reason:        "symmetric lease contention; requester lost deterministic tie-break",
			TieBreakYield: true,
		}
	}

	if m.localBusyCount > 0 {
		m.mu.Unlock()
		return LeaseResponse{
			Granted:    false,
			PeerNodeID: m.nodeID,
			Reason:     "peer node is busy with local inference",
		}
	}

	if m.leaseID != "" && !(m.leaseID == req.LeaseID && m.holderID == req.HolderNodeID) {
		holder := m.holderID
		m.mu.Unlock()
		return LeaseResponse{
			Granted:    false,
			PeerNodeID: m.nodeID,
			Reason:     fmt.Sprintf("peer VRAM already leased to %s", holder),
		}
	}

	// Reserve optimistically while running beforeGrant hook (unload idle local models)
	m.leaseID = req.LeaseID
	m.holderID = req.HolderNodeID
	m.modelName = req.ModelName
	m.expiresAt = now.Add(ttl)
	m.mu.Unlock()

	if m.beforeGrant != nil {
		if err := m.beforeGrant(ctx); err != nil {
			m.Release(req.HolderNodeID, req.LeaseID)
			return LeaseResponse{
				Granted:    false,
				PeerNodeID: m.nodeID,
				Reason:     fmt.Sprintf("failed preparing local VRAM for peer: %v", err),
			}
		}
	}

	var total, free uint64
	if m.vramProvider != nil {
		total, free = m.vramProvider(ctx)
	}

	slog.Info("p2p-rpc lease granted",
		"lease_id", req.LeaseID,
		"holder", req.HolderNodeID,
		"model", req.ModelName,
		"free_vram_mib", free/(1024*1024),
		"ttl", ttl.String(),
	)

	return LeaseResponse{
		Granted:        true,
		LeaseID:        req.LeaseID,
		PeerNodeID:     m.nodeID,
		RPCAddr:        m.rpcListen,
		FreeVRAMBytes:  free,
		TotalVRAMBytes: total,
		ExpiresAt:      now.Add(ttl),
	}
}

// Heartbeat renews an existing lease held by holderID/leaseID.
func (m *LocalLeaseManager) Heartbeat(req HeartbeatRequest) LeaseResponse {
	now := time.Now()
	ttl := time.Duration(req.TTLSeconds) * time.Second
	if ttl <= 0 {
		ttl = m.defaultTTL
	}

	m.mu.Lock()
	defer m.mu.Unlock()
	m.expireIfNeededLocked(now)

	if m.leaseID == "" || m.leaseID != req.LeaseID || m.holderID != req.HolderNodeID {
		return LeaseResponse{
			Granted:    false,
			PeerNodeID: m.nodeID,
			Reason:     "lease not found or expired",
		}
	}

	m.expiresAt = now.Add(ttl)
	return LeaseResponse{
		Granted:    true,
		LeaseID:    m.leaseID,
		PeerNodeID: m.nodeID,
		RPCAddr:    m.rpcListen,
		ExpiresAt:  m.expiresAt,
	}
}

// Release frees the active lease if owned by holderID/leaseID.
func (m *LocalLeaseManager) Release(holderID, leaseID string) bool {
	m.mu.Lock()
	defer m.mu.Unlock()

	if m.leaseID != "" && m.leaseID == leaseID && m.holderID == holderID {
		slog.Info("p2p-rpc lease released", "lease_id", leaseID, "holder", holderID)
		m.leaseID = ""
		m.holderID = ""
		m.modelName = ""
		m.expiresAt = time.Time{}
		return true
	}
	return false
}

// PeerLease represents one remote peer actively leased by this node.
type PeerLease struct {
	Endpoint       PeerEndpoint
	LeaseID        string
	PeerNodeID     string
	FreeVRAMBytes  uint64
	TotalVRAMBytes uint64
}

// ActiveLeaseSet manages a group of remote peer leases and their background heartbeat loop.
type ActiveLeaseSet struct {
	client *PeerClient
	leases []PeerLease
	ttl    time.Duration
	cancel context.CancelFunc
	once   sync.Once
}

// Leases returns the leased peers in deterministic order.
func (s *ActiveLeaseSet) Leases() []PeerLease {
	if s == nil {
		return nil
	}
	out := make([]PeerLease, len(s.leases))
	copy(out, s.leases)
	return out
}

// RPCAddrs returns the host:port strings ready for llama-server --rpc.
func (s *ActiveLeaseSet) RPCAddrs() []string {
	if s == nil {
		return nil
	}
	addrs := make([]string, 0, len(s.leases))
	for _, l := range s.leases {
		addrs = append(addrs, l.Endpoint.RPCAddr)
	}
	return addrs
}

// Close stops background heartbeats and releases every leased peer immediately.
func (s *ActiveLeaseSet) Close() {
	if s == nil {
		return
	}
	s.once.Do(func() {
		if s.cancel != nil {
			s.cancel()
		}
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		for _, l := range s.leases {
			if err := s.client.releaseOne(ctx, l.Endpoint, l.LeaseID); err != nil {
				slog.Warn("p2p-rpc failed releasing peer lease", "peer", l.Endpoint.RPCAddr, "error", err)
			}
		}
	})
}

// PeerClient communicates with remote Ollama peers' /api/internal/rpc/* endpoints.
type PeerClient struct {
	nodeID     string
	secret     string
	httpClient *http.Client
	localMgr   *LocalLeaseManager
}

// NewPeerClient creates an HTTP client for peer status checks and VRAM leases.
func NewPeerClient(nodeID, secret string, timeout time.Duration, localMgr *LocalLeaseManager) *PeerClient {
	if timeout <= 0 {
		timeout = 3 * time.Second
	}
	return &PeerClient{
		nodeID:   nodeID,
		secret:   secret,
		localMgr: localMgr,
		httpClient: &http.Client{
			Timeout: timeout,
		},
	}
}

// FetchStatus queries GET /api/internal/rpc/status on a remote peer.
func (c *PeerClient) FetchStatus(ctx context.Context, ep PeerEndpoint) (PeerStatus, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, ep.HTTPBase+"/api/internal/rpc/status", nil)
	if err != nil {
		return PeerStatus{}, err
	}
	if c.secret != "" {
		req.Header.Set(SecretHeader, c.secret)
	}
	resp, err := c.httpClient.Do(req)
	if err != nil {
		return PeerStatus{}, err
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return PeerStatus{}, fmt.Errorf("peer status HTTP %d", resp.StatusCode)
	}
	var st PeerStatus
	if err := json.NewDecoder(resp.Body).Decode(&st); err != nil {
		return PeerStatus{}, err
	}
	return st, nil
}

// AcquirePeers leases VRAM from the specified peers (best-effort up to neededBytes,
// or all reachable peers if neededBytes == 0). Rolls back on total failure.
func (c *PeerClient) AcquirePeers(
	ctx context.Context,
	peers []PeerEndpoint,
	neededBytes uint64,
	ttl time.Duration,
	modelName string,
) (*ActiveLeaseSet, error) {
	if len(peers) == 0 {
		return nil, nil
	}
	if ttl <= 0 {
		ttl = 45 * time.Second
	}

	if c.localMgr != nil {
		c.localMgr.SetAcquiringPeer(true)
		defer c.localMgr.SetAcquiringPeer(false)
	}

	leaseID := newLeaseID()
	var acquired []PeerLease
	var gathered uint64

	rollback := func() {
		rctx, rcancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer rcancel()
		for _, l := range acquired {
			_ = c.releaseOne(rctx, l.Endpoint, l.LeaseID)
		}
	}

	for _, ep := range peers {
		resp, err := c.acquireWithRetry(ctx, ep, LeaseRequest{
			HolderNodeID:   c.nodeID,
			LeaseID:        leaseID,
			RequestedBytes: neededBytes,
			TTLSeconds:     int(ttl.Seconds()),
			ModelName:      modelName,
		})
		if err != nil {
			slog.Warn("p2p-rpc peer unreachable during lease acquire", "peer", ep.RPCAddr, "error", err)
			continue
		}
		if !resp.Granted {
			slog.Info("p2p-rpc peer declined lease", "peer", ep.RPCAddr, "reason", resp.Reason)
			continue
		}

		acquired = append(acquired, PeerLease{
			Endpoint:       ep,
			LeaseID:        leaseID,
			PeerNodeID:     resp.PeerNodeID,
			FreeVRAMBytes:  resp.FreeVRAMBytes,
			TotalVRAMBytes: resp.TotalVRAMBytes,
		})
		gathered += resp.FreeVRAMBytes
		if neededBytes > 0 && gathered >= neededBytes {
			break
		}
	}

	if len(acquired) == 0 {
		rollback()
		return nil, errors.New("no p2p-rpc peers granted a VRAM lease")
	}

	hbCtx, hbCancel := context.WithCancel(context.Background())
	set := &ActiveLeaseSet{
		client: c,
		leases: acquired,
		ttl:    ttl,
		cancel: hbCancel,
	}
	go set.heartbeatLoop(hbCtx)
	return set, nil
}

func (c *PeerClient) acquireWithRetry(ctx context.Context, ep PeerEndpoint, req LeaseRequest) (LeaseResponse, error) {
	for attempt := 0; attempt < 3; attempt++ {
		resp, err := c.acquireOne(ctx, ep, req)
		if err != nil {
			return LeaseResponse{}, err
		}
		if resp.Granted || !resp.TieBreakYield {
			return resp, nil
		}
		select {
		case <-ctx.Done():
			return LeaseResponse{}, ctx.Err()
		case <-time.After(time.Duration(200*(attempt+1)) * time.Millisecond):
		}
	}
	return LeaseResponse{Granted: false, Reason: "tie-break retries exhausted"}, nil
}

func (c *PeerClient) acquireOne(ctx context.Context, ep PeerEndpoint, payload LeaseRequest) (LeaseResponse, error) {
	body, err := json.Marshal(payload)
	if err != nil {
		return LeaseResponse{}, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, ep.HTTPBase+"/api/internal/rpc/lease", bytes.NewReader(body))
	if err != nil {
		return LeaseResponse{}, err
	}
	req.Header.Set("Content-Type", "application/json")
	if c.secret != "" {
		req.Header.Set(SecretHeader, c.secret)
	}
	resp, err := c.httpClient.Do(req)
	if err != nil {
		return LeaseResponse{}, err
	}
	defer resp.Body.Close()

	var lr LeaseResponse
	if err := json.NewDecoder(resp.Body).Decode(&lr); err != nil {
		return LeaseResponse{}, fmt.Errorf("peer lease HTTP %d: %w", resp.StatusCode, err)
	}
	return lr, nil
}

func (c *PeerClient) heartbeatOne(ctx context.Context, ep PeerEndpoint, leaseID string, ttl time.Duration) error {
	body, err := json.Marshal(HeartbeatRequest{
		HolderNodeID: c.nodeID,
		LeaseID:      leaseID,
		TTLSeconds:   int(ttl.Seconds()),
	})
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, ep.HTTPBase+"/api/internal/rpc/heartbeat", bytes.NewReader(body))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	if c.secret != "" {
		req.Header.Set(SecretHeader, c.secret)
	}
	resp, err := c.httpClient.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("heartbeat HTTP %d", resp.StatusCode)
	}
	return nil
}

func (c *PeerClient) releaseOne(ctx context.Context, ep PeerEndpoint, leaseID string) error {
	q := url.Values{}
	q.Set("holder", c.nodeID)
	q.Set("lease_id", leaseID)
	u := ep.HTTPBase + "/api/internal/rpc/lease?" + q.Encode()
	req, err := http.NewRequestWithContext(ctx, http.MethodDelete, u, nil)
	if err != nil {
		return err
	}
	if c.secret != "" {
		req.Header.Set(SecretHeader, c.secret)
	}
	resp, err := c.httpClient.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	return nil
}

func (s *ActiveLeaseSet) heartbeatLoop(ctx context.Context) {
	interval := s.ttl / 3
	if interval < 2*time.Second {
		interval = 2 * time.Second
	}
	ticker := time.NewTicker(interval)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			for _, l := range s.leases {
				hbCtx, cancel := context.WithTimeout(ctx, 3*time.Second)
				err := s.client.heartbeatOne(hbCtx, l.Endpoint, l.LeaseID, s.ttl)
				cancel()
				if err != nil {
					slog.Warn("p2p-rpc lease heartbeat failed", "peer", l.Endpoint.RPCAddr, "error", err)
				}
			}
		}
	}
}

func newLeaseID() string {
	b := make([]byte, 8)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}
