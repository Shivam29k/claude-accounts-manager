// Claude Accounts Manager: keep several Claude subscription logins, watch their usage limits, and
// switch the one Claude Code uses with one click, or automatically near a limit. One binary: the
// hub (the dashboard) and the agent other machines run.
package main

import (
	"context"
	"embed"
	"errors"
	"fmt"
	"io/fs"
	"log"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"strconv"
	"syscall"
	"time"

	"github.com/Shivam29k/claude-accounts-manager/internal/agent"
	"github.com/Shivam29k/claude-accounts-manager/internal/hub"
)

// version is set at build time: -ldflags "-X main.version=2.0.0".
var version = "dev"

//go:embed public
var publicFiles embed.FS

const usage = `Claude Accounts Manager %s

Usage:
  claude-accounts-manager [serve]       run the hub: the dashboard on http://127.0.0.1:4330
  claude-accounts-manager agent setup <hub url> <code> [--name "My laptop"]
                                        pair this machine with a hub and run the agent in the background
  claude-accounts-manager agent run     the agent loop (what the background service runs)
  claude-accounts-manager agent status
  claude-accounts-manager agent uninstall
  claude-accounts-manager version

The hub is configured with environment variables (CAM_PORT, CAM_HOST, CAM_ALLOWED_LOGINS, ...);
see the README.
`

func main() {
	log.SetFlags(0)
	agent.Version = version
	args := os.Args[1:]
	cmd := "serve"
	if len(args) > 0 {
		cmd, args = args[0], args[1:]
	}
	var err error
	switch cmd {
	case "serve":
		err = serve()
	case "agent":
		err = runAgent(args)
	case "version", "--version", "-v":
		fmt.Println(version)
	case "help", "--help", "-h":
		fmt.Printf(usage, version)
	default:
		fmt.Fprintf(os.Stderr, usage, version)
		os.Exit(1)
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}

func runAgent(args []string) error {
	if len(args) == 0 {
		fmt.Printf(usage, version)
		return nil
	}
	switch args[0] {
	case "setup":
		return agent.Setup(args[1:])
	case "run":
		return agent.Run()
	case "status":
		return agent.Status()
	case "uninstall":
		return agent.Uninstall()
	}
	return fmt.Errorf("unknown agent command %q", args[0])
}

func serve() error {
	cfg := hub.LoadConfig(os.Getenv)
	if err := os.MkdirAll(cfg.DataDir, 0o700); err != nil {
		return err
	}
	os.Chmod(cfg.DataDir, 0o700)

	versions := hub.DetectClientVersions(cfg.ClaudeBin)
	log.Printf("requests mimic Claude Code %s (token endpoint: axios/%s)", versions.CLI, versions.Axios)

	store := hub.OpenStore(filepath.Join(cfg.DataDir, "state.json"))
	files := hub.NewClaudeFiles(cfg.ClaudeDir, cfg.ClaudeJSON, filepath.Join(cfg.DataDir, "backups"))
	warmup := hub.NewWarmupRunner(cfg.ClaudeBin, filepath.Join(cfg.DataDir, "warmup"))
	tokens := hub.OpenTokenIndex(filepath.Join(cfg.ClaudeDir, "projects"), filepath.Join(cfg.DataDir, "tokens.json"))
	manager := hub.NewManager(hub.ManagerOptions{
		Store:       store,
		Files:       files,
		Anthropic:   hub.NewAnthropic(versions),
		Warmup:      warmup,
		CheckHealth: func() []string { return hub.CheckHealth(cfg.ClaudeDir, cfg.ClaudeJSON, warmup.Ours) },
		RemoteTokens: func(machineID string, slots []hub.Slot, accountAt func(int64) string) {
			tokens.AddRemote(machineID, slots, accountAt)
		},
	})
	manager.Start()

	public, _ := fs.Sub(publicFiles, "public")
	exe, _ := os.Executable()
	srv := &http.Server{
		Addr: net.JoinHostPort(cfg.Host, strconv.Itoa(cfg.Port)),
		Handler: hub.NewHandler(hub.ServerOptions{
			Manager:       manager,
			Tokens:        tokens,
			Public:        public,
			AllowedLogins: cfg.AllowedLogins,
			Version:       version,
			Executable:    exe,
		}),
		ReadHeaderTimeout: 10 * time.Second,
		WriteTimeout:      90 * time.Second, // agent check-ins wait up to 25 s
		IdleTimeout:       2 * time.Minute,
	}
	ln, err := net.Listen("tcp", srv.Addr)
	if err != nil {
		return err
	}
	log.Printf("Claude Accounts Manager %s on http://%s (data in %s)", version, srv.Addr, cfg.DataDir)

	scan := func() {
		tl := manager.Timeline()
		tokens.Scan(func(ts int64) string { return hub.FindAt(tl, ts) })
	}
	go func() {
		time.Sleep(time.Second)
		manager.Tick()
		for range time.Tick(15 * time.Second) {
			manager.Tick()
		}
	}()
	go func() {
		time.Sleep(3 * time.Second)
		scan()
		log.Print("token usage index ready")
		for range time.Tick(time.Minute) {
			scan()
		}
	}()

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	errc := make(chan error, 1)
	go func() { errc <- srv.Serve(ln) }()
	select {
	case err := <-errc:
		if !errors.Is(err, http.ErrServerClosed) {
			return err
		}
	case <-ctx.Done():
	}
	shutdown, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	srv.Shutdown(shutdown)
	manager.Idle()
	manager.Save()
	return nil
}
