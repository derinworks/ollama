package llm

import (
	"fmt"
	"math"
	"os"
	"path/filepath"
	"strings"
	"sync"

	"github.com/ollama/ollama/p2prpc"
)

// RPCPlan holds the leased peer endpoints and proportional VRAM split weights
// to pass into a llama-server runner subprocess.
type RPCPlan struct {
	LocalFreeVRAMBytes uint64
	LeaseSet           *p2prpc.ActiveLeaseSet
}

var (
	pendingRPCMu    sync.Mutex
	pendingRPCPlans = make(map[string]*RPCPlan)
)

// SetPendingRPCPlan stages an acquired RPCPlan for modelPath right before
// NewLlamaServer launches the llama-server subprocess. This avoids breaking
// NewLlamaServer / newServerFn signatures across existing upstream tests.
func SetPendingRPCPlan(modelPath string, plan *RPCPlan) {
	if modelPath == "" || plan == nil {
		return
	}
	pendingRPCMu.Lock()
	pendingRPCPlans[modelPath] = plan
	pendingRPCMu.Unlock()
}

// ConsumePendingRPCPlan retrieves and removes any staged RPCPlan for modelPath.
func ConsumePendingRPCPlan(modelPath string) *RPCPlan {
	if modelPath == "" {
		return nil
	}
	pendingRPCMu.Lock()
	plan := pendingRPCPlans[modelPath]
	delete(pendingRPCPlans, modelPath)
	pendingRPCMu.Unlock()
	return plan
}

// ClearPendingRPCPlan drops any unconsumed staged plan if NewLlamaServer fails
// before invoking startLlamaServer.
func ClearPendingRPCPlan(modelPath string) {
	if modelPath == "" {
		return
	}
	pendingRPCMu.Lock()
	delete(pendingRPCPlans, modelPath)
	pendingRPCMu.Unlock()
}

// AppendRPCArgs appends --rpc and --tensor-split flags to llama-server argv when
// remote peers have been leased for this runner.
func AppendRPCArgs(params []string, plan *RPCPlan) []string {
	if plan == nil || plan.LeaseSet == nil {
		return params
	}
	leases := plan.LeaseSet.Leases()
	if len(leases) == 0 {
		return params
	}

	addrs := make([]string, 0, len(leases))
	weights := make([]string, 0, len(leases)+1)

	toWeight := func(b uint64) string {
		gib := float64(b) / float64(1<<30)
		if gib < 0.5 {
			gib = 0.5
		}
		return fmt.Sprintf("%.2f", math.Round(gib*100)/100)
	}

	if plan.LocalFreeVRAMBytes > 0 {
		weights = append(weights, toWeight(plan.LocalFreeVRAMBytes))
	}
	for _, l := range leases {
		addrs = append(addrs, l.Endpoint.RPCAddr)
		weights = append(weights, toWeight(l.FreeVRAMBytes))
	}

	params = append(params, "--rpc", strings.Join(addrs, ","))
	if len(weights) > 1 {
		params = append(params, "--tensor-split", strings.Join(weights, ","))
	}
	return params
}

// EnsureRPCLibraryEnv ensures GGML_BACKEND_PATH and LD_LIBRARY_PATH include
// Ollama's lib/ollama directory so llama-server dynamically loads libggml-rpc.so.
// Call this AFTER SetupLlamaServerCommandEnv so it is not overwritten.
func EnsureRPCLibraryEnv(env []string) []string {
	libDir := findOllamaLibDir()
	if libDir == "" {
		return env
	}
	env = upsertEnvPath(env, "GGML_BACKEND_PATH", libDir)
	env = upsertEnvPath(env, "LD_LIBRARY_PATH", libDir)
	return env
}

func findOllamaLibDir() string {
	if exe, err := os.Executable(); err == nil {
		cand := filepath.Clean(filepath.Join(filepath.Dir(exe), "..", "lib", "ollama"))
		if info, err := os.Stat(cand); err == nil && info.IsDir() {
			return cand
		}
	}
	if info, err := os.Stat("/usr/local/lib/ollama"); err == nil && info.IsDir() {
		return "/usr/local/lib/ollama"
	}
	return ""
}

func upsertEnvPath(env []string, key, dir string) []string {
	prefix := key + "="
	for i, kv := range env {
		if strings.HasPrefix(kv, prefix) {
			val := strings.TrimPrefix(kv, prefix)
			if strings.Contains(val, dir) {
				return env
			}
			if val == "" {
				env[i] = prefix + dir
			} else {
				env[i] = prefix + dir + ":" + val
			}
			return env
		}
	}
	return append(env, prefix+dir)
}
