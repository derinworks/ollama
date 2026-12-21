package server

import (
	"context"
	"log/slog"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"

	"github.com/gin-gonic/gin"

	"github.com/ollama/ollama/discover"
	"github.com/ollama/ollama/envconfig"
	"github.com/ollama/ollama/llm"
	"github.com/ollama/ollama/p2prpc"
)

// EstimateModelVRAM estimates required VRAM from the on-disk GGUF file size
// plus a 20% KV-cache/overhead margin so scheduler hooks do not rely on
// internal Model struct field names across Ollama releases.
func EstimateModelVRAM(modelPath string) uint64 {
	if modelPath == "" {
		return 0
	}
	info, err := os.Stat(modelPath)
	if err != nil || info.Size() <= 0 {
		return 0
	}
	sz := uint64(info.Size())
	return sz + sz/5
}

// RPCCoordinator integrates local worker supervision, peer lease HTTP endpoints,
// and scheduler-level peer acquisition into the Ollama server daemon.
type RPCCoordinator struct {
	localMgr   *p2prpc.LocalLeaseManager
	peerClient *p2prpc.PeerClient
	supervisor *p2prpc.Supervisor
}

// NewRPCCoordinator initializes the peer-to-peer RPC coordinator if OLLAMA_RPC_LISTEN
// or OLLAMA_RPC_PEERS is configured. Returns nil when P2P RPC is disabled.
func NewRPCCoordinator(
	vramProvider p2prpc.VRAMStatsProvider,
	unloadIdleLocalModels p2prpc.BeforeGrantHook,
) *RPCCoordinator {
	if !envconfig.RPCPeerEnabled() {
		return nil
	}

	var sup *p2prpc.Supervisor
	if listen := envconfig.RPCListen(); listen != "" {
		cacheDir := envconfig.RPCCacheDir()
		if cacheDir == "" && envconfig.RPCCache() {
			cacheDir = filepath.Join(envconfig.Models(), "rpc-cache")
		}
		var err error
		sup, err = p2prpc.NewSupervisor(p2prpc.WorkerConfig{
			ListenAddr: listen,
			Cache:      envconfig.RPCCache(),
			CacheDir:   cacheDir,
			Devices:    envconfig.RPCDevices(),
		})
		if err != nil {
			slog.Warn("p2p-rpc local worker disabled (binary not found)", "error", err)
		}
	}

	workerAlive := func() bool {
		return sup != nil && sup.Running()
	}

	localMgr := p2prpc.NewLocalLeaseManager(
		envconfig.RPCNodeID(),
		envconfig.RPCListen(),
		envconfig.RPCLeaseTTL(),
		vramProvider,
		workerAlive,
		unloadIdleLocalModels,
	)

	peerClient := p2prpc.NewPeerClient(
		envconfig.RPCNodeID(),
		envconfig.RPCSecret(),
		envconfig.RPCProbeTimeout(),
		localMgr,
	)

	return &RPCCoordinator{
		localMgr:   localMgr,
		peerClient: peerClient,
		supervisor: sup,
	}
}

// Start launches the supervised local ggml-rpc-server child process if configured.
func (c *RPCCoordinator) Start(ctx context.Context) error {
	if c == nil || c.supervisor == nil {
		return nil
	}
	return c.supervisor.Start(ctx)
}

// Stop shuts down the supervised local ggml-rpc-server child process.
func (c *RPCCoordinator) Stop() {
	if c == nil || c.supervisor == nil {
		return
	}
	c.supervisor.Stop()
}

// RegisterRoutes mounts /api/internal/rpc/* endpoints on Ollama's Gin router.
func (c *RPCCoordinator) RegisterRoutes(r *gin.Engine) {
	if c == nil || r == nil {
		return
	}
	grp := r.Group("/api/internal/rpc", c.authMiddleware())
	{
		grp.GET("/status", c.handleStatus)
		grp.POST("/lease", c.handleAcquireLease)
		grp.POST("/heartbeat", c.handleHeartbeat)
		grp.DELETE("/lease", c.handleReleaseLease)
	}
}

// AcquirePlanForModel checks whether the model needs remote peer VRAM (either because
// requiredVRAM exceeds localFreeVRAM or OLLAMA_SCHED_SPREAD=1 is set) and acquires leases.
func (c *RPCCoordinator) AcquirePlanForModel(
	ctx context.Context,
	modelName string,
	requiredVRAMBytes uint64,
	localFreeVRAMBytes uint64,
) (*llm.RPCPlan, error) {
	if c == nil || len(envconfig.RPCPeers()) == 0 {
		return nil, nil
	}

	needsRemote := envconfig.SchedSpread() || requiredVRAMBytes > localFreeVRAMBytes
	if !needsRemote {
		return nil, nil
	}

	discovered := discover.ProbeRPCPeers(ctx)
	if len(discovered) == 0 {
		return nil, nil
	}

	eps := make([]p2prpc.PeerEndpoint, 0, len(discovered))
	for _, d := range discovered {
		eps = append(eps, d.Endpoint)
	}

	var shortfall uint64
	if requiredVRAMBytes > localFreeVRAMBytes {
		shortfall = requiredVRAMBytes - localFreeVRAMBytes
	}

	// Acquire remote peer leases BEFORE marking localBusy so symmetric tie-breaking
	// in LocalLeaseManager.Acquire can yield cleanly without mutual denial.
	leaseSet, err := c.peerClient.AcquirePeers(ctx, eps, shortfall, envconfig.RPCLeaseTTL(), modelName)
	if err != nil {
		slog.Warn("p2p-rpc proceeding with local hardware only", "model", modelName, "error", err)
		return nil, nil
	}

	if err := c.localMgr.BeginLocalUse(); err != nil {
		leaseSet.Close()
		return nil, err
	}

	return &llm.RPCPlan{
		LocalFreeVRAMBytes: localFreeVRAMBytes,
		LeaseSet:           leaseSet,
	}, nil
}

// ReleasePlan frees remote peer leases and clears local busy accounting when a runner unloads.
func (c *RPCCoordinator) ReleasePlan(plan *llm.RPCPlan) {
	if c == nil || plan == nil {
		return
	}
	if plan.LeaseSet != nil {
		plan.LeaseSet.Close()
	}
	c.localMgr.EndLocalUse()
}

func (c *RPCCoordinator) authMiddleware() gin.HandlerFunc {
	return func(ctx *gin.Context) {
		secret := envconfig.RPCSecret()
		if secret == "" {
			if envconfig.RPCRequireSecret() && !isLoopbackRequest(ctx.Request) {
				ctx.AbortWithStatusJSON(http.StatusForbidden, gin.H{
					"error": "OLLAMA_RPC_SECRET must be set for non-loopback peer RPC control calls",
				})
				return
			}
			ctx.Next()
			return
		}

		provided := ctx.GetHeader(p2prpc.SecretHeader)
		if !p2prpc.ConstantTimeSecretMatch(secret, provided) {
			ctx.AbortWithStatusJSON(http.StatusUnauthorized, gin.H{
				"error": "invalid or missing " + p2prpc.SecretHeader,
			})
			return
		}
		ctx.Next()
	}
}

func (c *RPCCoordinator) handleStatus(ctx *gin.Context) {
	ctx.JSON(http.StatusOK, c.localMgr.Status(ctx.Request.Context()))
}

func (c *RPCCoordinator) handleAcquireLease(ctx *gin.Context) {
	var req p2prpc.LeaseRequest
	if err := ctx.ShouldBindJSON(&req); err != nil {
		ctx.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}
	res := c.localMgr.Acquire(ctx.Request.Context(), req)
	status := http.StatusOK
	if !res.Granted {
		status = http.StatusConflict
	}
	ctx.JSON(status, res)
}

func (c *RPCCoordinator) handleHeartbeat(ctx *gin.Context) {
	var req p2prpc.HeartbeatRequest
	if err := ctx.ShouldBindJSON(&req); err != nil {
		ctx.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}
	res := c.localMgr.Heartbeat(req)
	status := http.StatusOK
	if !res.Granted {
		status = http.StatusGone
	}
	ctx.JSON(status, res)
}

func (c *RPCCoordinator) handleReleaseLease(ctx *gin.Context) {
	holder := strings.TrimSpace(ctx.Query("holder"))
	leaseID := strings.TrimSpace(ctx.Query("lease_id"))
	c.localMgr.Release(holder, leaseID)
	ctx.Status(http.StatusNoContent)
}

func isLoopbackRequest(r *http.Request) bool {
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		host = r.RemoteAddr
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}
