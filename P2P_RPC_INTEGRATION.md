# Ollama Peer-to-Peer RPC (TCP) Fork Overlay

This archive contains drop-in files, minimal upstream wiring hooks, and a free-tier-safe GitHub Actions release pipeline to enable **symmetric peer-to-peer VRAM pooling over TCP** in your `ollama/ollama` fork.

## Repository Layout

| Path | Type | Purpose |
| :--- | :--- | :--- |
| `.github/workflows/release-p2p-linux.yml` | Drop-in CI | Free-tier-safe Linux amd64 release pipeline (disk cleanup, slim CUDA 12.8, ccache, `< 2 GiB` asset guard, publishes to fork Releases) |
| `cmake/ggml_rpc.cmake` | Drop-in CMake | Forces `GGML_RPC=ON` and `GGML_RPC_NO_RDMA=ON` (pure TCP), installs `libggml-rpc.so` + `bin/ollama-rpc-server` |
| `envconfig/rpc_p2p.go` | Drop-in Go | Parses `OLLAMA_RPC_*` environment variables with safe defaults |
| `p2prpc/protocol.go` | Drop-in Go | Peer endpoint parser, wire DTOs, TCP probe, constant-time PSK check, deterministic tie-breaker |
| `p2prpc/lease.go` | Drop-in Go | Thread-safe VRAM lease manager (solves single-client `ggml-rpc-server` blocking + local/remote races) and HTTP `PeerClient` with background heartbeats |
| `p2prpc/supervisor.go` | Drop-in Go | Spawns and supervises local `ollama-rpc-server` (`-H`, `-p`, `-c` cache) |
| `p2prpc/lease_test.go` | Drop-in Tests | Runnable unit tests (`go test -v -race ./p2prpc/...`) |
| `discover/rpc_p2p.go` | Drop-in Go | Concurrent peer discovery with graceful skip for sleeping/offline/leased nodes |
| `llm/rpc_p2p.go` | Drop-in Go | Appends `--rpc` & proportional `--tensor-split` flags + `GGML_BACKEND_PATH` to `llama-server` |
| `server/rpc_p2p.go` | Drop-in Go | Gin handlers for `/api/internal/rpc/{status,lease,heartbeat}` (PSK-authenticated) + scheduler hooks |
| `scripts/build_linux_p2p.sh` | Drop-in Script | Reproducible CI/local builder outputting `.tar.zst`, `.tgz`, and `sha256sums.txt` |
| `scripts/install_p2p_linux.sh` | Drop-in Script | Downloads & SHA-256 verifies release bundle from your fork and creates `/etc/ollama/p2p-rpc.env` (`0600`) |
| `patches/01..05*.patch` | Wiring Guides | 5 minimal surgical hooks into existing upstream files |

---

## Step-by-Step Fork Setup

### 1. Copy Overlay into Your Fork
```bash
git clone https://github.com/<your-user>/ollama.git
cd ollama
git checkout -b p2p-rpc
unzip /path/to/ollama-p2p-rpc-fork-overlay.zip -d /tmp/overlay
cp -r /tmp/overlay/ollama-p2p-rpc-fork-overlay/. .
```

### 2. Apply the 5 Minimal Integration Hooks
Apply the snippets documented in `patches/01-CMakeLists.patch` through `patches/05-server-routes-sched.patch`.
Verify the new Go package compiles and passes race-detector unit tests immediately:
```bash
go test -v -race ./p2prpc/...
```

### 3. Disable Upstream's Paid/Multi-OS Workflows (Recommended)
To prevent upstream's `.github/workflows/release.yaml` from failing on missing Apple/Windows signing secrets or Docker Hub credentials when you push a `v*` tag:
```bash
mv .github/workflows/release.yaml .github/workflows/release.yaml.disabled
mv .github/workflows/latest.yaml .github/workflows/latest.yaml.disabled 2>/dev/null || true
```

### 4. Enable GitHub Actions & Release Write Permissions
1. Open your fork on GitHub -> **Actions** -> enable workflows.
2. Go to **Settings -> Actions -> General -> Workflow permissions** -> select **Read and write permissions** -> **Save**.

### 5. Test & Cut Your Linux Release
* **Dry run (no release tag):** Open **Actions -> Release Linux P2P RPC Bundle -> Run workflow** (you can even test with `enable_cuda=false` for a ~4-minute smoke build).
* **Cut a release:**
  ```bash
  git add .
  git commit -m "feat: add peer-to-peer GGML RPC over TCP and Linux release workflow"
  git push origin p2p-rpc
  git tag v0.22.1-p2p
  git push origin v0.22.1-p2p
  ```
* Download `ollama-p2p-rpc-linux-amd64.tar.zst` (or run `install_p2p_linux.sh`) directly from your fork's **Releases** page.

---

## Two-Node Peer-to-Peer Configuration Example

Generate one shared secret (`openssl rand -hex 32`) and lock down firewall rules so TCP `50052` and `11434` are reachable **only** between your LAN/WireGuard peers.

**Node A (`192.168.1.10`) — `/etc/ollama/p2p-rpc.env`:**
```ini
OLLAMA_HOST=192.168.1.10:11434
OLLAMA_RPC_NODE_ID=node-a
OLLAMA_RPC_LISTEN=192.168.1.10:50052
OLLAMA_RPC_PEERS=192.168.1.11:50052
OLLAMA_RPC_SECRET=<same-64-hex-secret>
OLLAMA_RPC_CACHE=true
OLLAMA_RPC_REQUIRE_SECRET=true
```

**Node B (`192.168.1.11`) — `/etc/ollama/p2p-rpc.env`:**
```ini
OLLAMA_HOST=192.168.1.11:11434
OLLAMA_RPC_NODE_ID=node-b
OLLAMA_RPC_LISTEN=192.168.1.11:50052
OLLAMA_RPC_PEERS=192.168.1.10:50052
OLLAMA_RPC_SECRET=<same-64-hex-secret>
OLLAMA_RPC_CACHE=true
OLLAMA_RPC_REQUIRE_SECRET=true
```

**Verification Commands:**
```bash
# Confirm RPC backend and worker binary are present
ls -lh /usr/local/bin/ollama-rpc-server /usr/local/lib/ollama/*rpc*

# Verify authenticated peer status endpoint from Node A -> Node B
curl -sS -H "X-Ollama-RPC-Secret: <secret>" http://192.168.1.11:11434/api/internal/rpc/status | jq .
```
