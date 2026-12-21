package p2prpc

import (
	"context"
	"fmt"
	"log/slog"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"sync"
	"sync/atomic"
	"time"
)

// WorkerConfig configures the embedded local ggml-rpc-server child process.
type WorkerConfig struct {
	ListenAddr string
	Cache      bool
	CacheDir   string
	Devices    string
	LibDir     string
}

// Supervisor launches and supervises the local ggml-rpc-server binary so this
// Ollama node can transparently lend its GPU VRAM to peers.
type Supervisor struct {
	cfg     WorkerConfig
	binPath string
	running atomic.Bool

	mu     sync.Mutex
	cmd    *exec.Cmd
	cancel context.CancelFunc
}

// NewSupervisor creates a worker supervisor. Returns an error if the RPC server
// binary cannot be found next to ollama or in PATH.
func NewSupervisor(cfg WorkerConfig) (*Supervisor, error) {
	if cfg.ListenAddr == "" {
		return nil, fmt.Errorf("empty RPC listen address")
	}
	bin, err := FindRPCServerBinary()
	if err != nil {
		return nil, err
	}
	return &Supervisor{
		cfg:     cfg,
		binPath: bin,
	}, nil
}

// FindRPCServerBinary searches for ollama-rpc-server, ggml-rpc-server, or rpc-server.
func FindRPCServerBinary() (string, error) {
	candidates := []string{"ollama-rpc-server", "ggml-rpc-server", "rpc-server"}

	if exe, err := os.Executable(); err == nil {
		exeDir := filepath.Dir(exe)
		searchDirs := []string{
			exeDir,
			filepath.Join(exeDir, "..", "lib", "ollama"),
			"/usr/local/bin",
			"/usr/local/lib/ollama",
		}
		for _, dir := range searchDirs {
			for _, name := range candidates {
				p := filepath.Join(dir, name)
				if info, err := os.Stat(p); err == nil && !info.IsDir() {
					return p, nil
				}
			}
		}
	}

	for _, name := range candidates {
		if p, err := exec.LookPath(name); err == nil {
			return p, nil
		}
	}
	return "", fmt.Errorf("none of %v found in executable dir, lib/ollama, or PATH", candidates)
}

// Running reports whether the local RPC worker subprocess is currently alive.
func (s *Supervisor) Running() bool {
	if s == nil {
		return false
	}
	return s.running.Load()
}

// Start runs the supervision loop in a background goroutine until ctx is cancelled or Stop is called.
func (s *Supervisor) Start(parent context.Context) error {
	host, port, err := net.SplitHostPort(s.cfg.ListenAddr)
	if err != nil {
		return fmt.Errorf("invalid OLLAMA_RPC_LISTEN %q: %w", s.cfg.ListenAddr, err)
	}

	ctx, cancel := context.WithCancel(parent)
	s.mu.Lock()
	s.cancel = cancel
	s.mu.Unlock()

	go s.runLoop(ctx, host, port)
	return nil
}

// Stop terminates the supervised RPC worker subprocess.
func (s *Supervisor) Stop() {
	if s == nil {
		return
	}
	s.mu.Lock()
	cancel := s.cancel
	cmd := s.cmd
	s.mu.Unlock()

	if cancel != nil {
		cancel()
	}
	if cmd != nil && cmd.Process != nil {
		_ = cmd.Process.Kill()
	}
	s.running.Store(false)
}

func (s *Supervisor) runLoop(ctx context.Context, host, port string) {
	backoff := 1 * time.Second
	for {
		if ctx.Err() != nil {
			return
		}

		args := []string{"-H", host, "-p", port}
		if s.cfg.Cache {
			args = append(args, "-c")
		}
		if s.cfg.Devices != "" {
			args = append(args, "-d", s.cfg.Devices)
		}

		cmd := exec.CommandContext(ctx, s.binPath, args...)
		env := os.Environ()
		if s.cfg.CacheDir != "" {
			_ = os.MkdirAll(s.cfg.CacheDir, 0o750)
			env = append(env, "LLAMA_CACHE="+s.cfg.CacheDir)
		}
		if s.cfg.LibDir != "" {
			ld := os.Getenv("LD_LIBRARY_PATH")
			if ld != "" {
				env = append(env, "LD_LIBRARY_PATH="+s.cfg.LibDir+":"+ld)
			} else {
				env = append(env, "LD_LIBRARY_PATH="+s.cfg.LibDir)
			}
		}
		cmd.Env = env
		cmd.Stdout = os.Stdout
		cmd.Stderr = os.Stderr

		slog.Info("starting local p2p-rpc worker", "binary", s.binPath, "listen", s.cfg.ListenAddr, "cache", s.cfg.Cache)

		if err := cmd.Start(); err != nil {
			slog.Error("failed starting p2p-rpc worker", "error", err)
		} else {
			s.mu.Lock()
			s.cmd = cmd
			s.mu.Unlock()
			s.running.Store(true)
			backoff = 1 * time.Second

			err = cmd.Wait()
			s.running.Store(false)
			if ctx.Err() != nil {
				slog.Info("local p2p-rpc worker stopped cleanly")
				return
			}
			slog.Warn("local p2p-rpc worker exited unexpectedly; restarting", "error", err, "backoff", backoff.String())
		}

		select {
		case <-ctx.Done():
			return
		case <-time.After(backoff):
			if backoff < 15*time.Second {
				backoff *= 2
			}
		}
	}
}
