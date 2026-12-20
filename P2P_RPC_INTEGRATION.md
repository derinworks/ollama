# Ollama Peer-to-Peer RPC (TCP) — Integration Guide (`v0.40.24` Base)

This guide tracks the clean rebase onto upstream tag **`v0.40.24`** and resolves all Go compilation errors surfaced by PR #1's `go test -race` check and code review before proceeding to runtime/CI hardening.

---

## Compilation Errors Addressed in This Update

| File | Root Cause in PR #1 | Fix in This Pack |
| :--- | :--- | :--- |
| `discover/rpc_p2p.go` / `discover/runner.go` | `undefined: ProbeRPCPeers` (`discover/rpc_p2p.go` was missing; `discover/ggml_rpc.cmake` was placed in `discover/` by mistake). Also `LibraryPath[len-1]` panic on empty slice. | Restored `discover/rpc_p2p.go`, remove `discover/ggml_rpc.cmake`, and set `LibraryPath: []string{ml.LibOllamaPath}` in `patches/03-discover-hook.patch`. |
| `llm/llama_server.go` (`#L486`) | `undefined: s` — `startLlamaServer(launch llamaServerLaunchConfig, out io.Writer)` is a package-level function, not a method. Also `SetupLlamaServerCommandEnv` overwrote `cmd.Env`. | Added `SetPendingRPCPlan` / `ConsumePendingRPCPlan` in `llm/rpc_p2p.go`, updated `patches/04-llm-runner-hook.patch` to use `launch.rpcPlan` / `launch.modelPath`, and moved `EnsureRPCLibraryEnv` after `SetupLlamaServerCommandEnv`. |
| `server/routes.go` | `GenerateRoutes()` has no `ctx`, referenced `r` before declaration, `s.sched` was nil at line 2590, and `defer rpcCoord.Stop()` killed the worker on return. | Updated `patches/05-server-routes-sched.patch` to own `s.rpcCoord` lifecycle in `Serve()`, guard nil `s.sched`, attach `s.sched.rpcCoord` after `InitScheduler`, and only call `RegisterRoutes(r)` in `GenerateRoutes()` after `r := gin.Default()`. |
| `server/sched.go` | `undefined: requiredVRAM`, `undefined: localFreeVRAM`, `load()` returns `bool` (not `error`), `undefined: s` in `runnerRef.unload()`, plus `loadedMu` / lease leak & `unloadAllRunners()` hazard. | Added `EstimateModelVRAM` in `server/rpc_p2p.go`, updated `patches/05-server-routes-sched.patch` to compute `localFreeVRAM` from `gpus`, return `false` on error, add `unloadIdleRunners()`, guard leases with `defer`, and attach `runner.releaseRPC` closure. |

---

## Desktop Apply Steps (On Base Tag `v0.40.24`)

### 1. Copy Updated Files Over Your `p2p-rpc` Branch
```bash
unzip ollama-p2p-rpc-compile-fix-v0.40.24.zip -d /tmp/p2p-fix
cp -r /tmp/p2p-fix/ollama-p2p-rpc-compile-fix-v0.40.24/. .

# Remove accidental duplicate cmake file inside discover/
git rm -f discover/ggml_rpc.cmake 2>/dev/null || rm -f discover/ggml_rpc.cmake
```

### 2. Re-apply Upstream Wiring Hooks Cleanly (`patches/01..05`)
Reset the 4 edited upstream Go files back to `v0.40.24` before re-applying so no stale pseudo-code remains:
```bash
git checkout v0.40.24 -- discover/runner.go envconfig/config.go llm/llama_server.go server/routes.go server/sched.go
```
Then apply each hook in order:
1. `patches/01-CMakeLists.patch` -> `llama/server/CMakeLists.txt`
2. `patches/02-envconfig-map.patch` -> `envconfig/config.go`
3. `patches/03-discover-hook.patch` -> `discover/runner.go`
4. `patches/04-llm-runner-hook.patch` -> `llm/llama_server.go`
5. `patches/05-server-routes-sched.patch` -> `server/routes.go` and `server/sched.go`

### 3. Format & Verify Compilation + Race Tests Locally
Run these commands **before** pushing so `go test -race` passes on the first try:
```bash
gofmt -w discover/ envconfig/ llm/ p2prpc/ server/
go vet ./discover/... ./envconfig/... ./llm/... ./p2prpc/... ./server/...
go build -o /dev/null .
go test -race ./p2prpc/... ./envconfig/... ./discover/... ./llm/... ./server/...
```

### 4. Follow-Up Commit (After Compilation Is Green)
Once `go test -race` is green on PR #1, address these remaining items from the review in a separate commit:
* **Workflow fixes (`.github/workflows/release-p2p-linux.yaml`):**
  * Fix `ENABLE_CUDA: ${{ github.event_name != 'workflow_dispatch' || inputs.enable_cuda }}` so `enable_cuda=false` does not fall through to `'true'`.
  * Run `gofmt -l`, `go test -race ./p2prpc/...`, and `go build -o /dev/null .` **before** installing CUDA so Go compile errors fail in ~2 minutes instead of ~90 minutes.
* **CMake default (`cmake/ggml_rpc.cmake`):**
  * Change `option(OLLAMA_ENABLE_P2P_RPC ... OFF)` so normal upstream builds do not force-enable `GGML_RPC`; `scripts/build_linux_p2p.sh` already passes `-DOLLAMA_ENABLE_P2P_RPC=ON`.
* **Remove patch guides** (`git rm -r patches/`) right before merging PR #1.
