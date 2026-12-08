package cmd

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"time"

	"github.com/spf13/cobra"

	"github.com/epiclabs-cc/ctmgr/internal/config"
	"github.com/epiclabs-cc/ctmgr/internal/server"
	"github.com/epiclabs-cc/ctmgr/internal/store"
)

// serveListen holds the --listen flag: an address override for this run
// (the config's serve.listen stays the default).
var serveListen string

var serveCmd = &cobra.Command{
	Use:   "serve",
	Short: "Run the ctmgr daemon (JSON API under /api/v1; the dashboard arrives in Phase 2 pass 3)",
	Long: `Run the ctmgr daemon: a JSON API under /api/v1 (login/logout, status,
hosts, per-host stack discovery and status, history, schedules) with
session auth (ADR-0013) — one token, presented as the ctmgr_session cookie
(dashboard) or an Authorization: Bearer header (API).

The daemon refuses to start until at least one dashboard user exists;
create the first admin with: ctmgr user add <username> --admin

The default bind is 127.0.0.1:8080 (loopback): exposing the daemon beyond
localhost is a reverse-proxy decision — ctmgr itself never speaks TLS.`,
	Args: cobra.NoArgs,
	RunE: func(c *cobra.Command, _ []string) error {
		return runServe(c.Context(), cfgFile, serveListen, rootCmd.Version, c.OutOrStdout())
	},
}

// runServe loads the config (strict — serve needs the hosts it will
// serve), opens the store, enforces the bootstrap rule (zero users →
// actionable error, via server.New), and runs the HTTP server until ctx is
// canceled (SIGINT/SIGTERM through the established signal.NotifyContext
// pattern), shutting down gracefully. listenOverride (the --listen flag)
// wins over the config's serve.listen.
func runServe(ctx context.Context, flagPath, listenOverride, version string, out io.Writer) error {
	path, err := resolveConfigPath(flagPath)
	if err != nil {
		return err
	}
	cfg, err := config.Load(path)
	if err != nil {
		return fmt.Errorf("load config: %w", err)
	}
	listen := cfg.Serve.Listen
	if listenOverride != "" {
		if err := config.ValidateListen(listenOverride); err != nil {
			return fmt.Errorf("--listen: %w", err)
		}
		listen = listenOverride
	}

	s, err := store.Open(cfg.Serve.DB)
	if err != nil {
		return fmt.Errorf("open database: %w", err)
	}
	defer func() { _ = s.Close() }()

	// Bootstrap rule (ADR-0013): refuse zero users — an unauthenticated
	// open API is a misconfiguration, not a default. server.New returns the
	// actionable error; nothing listens yet when it fails.
	sv, err := server.New(s, cfg)
	if err != nil {
		return err
	}
	sv.Version = version

	ln, err := net.Listen("tcp", listen)
	if err != nil {
		return fmt.Errorf("listen on %s: %w", listen, err)
	}
	httpSrv := &http.Server{
		Handler: sv.Handler(),
		// A slowloris client must not hold the header read forever; the
		// body/handler timeouts are deliberately unset — per-request SSH
		// probes are legitimately slow.
		ReadHeaderTimeout: 10 * time.Second,
	}
	serveErr := make(chan error, 1)
	go func() { serveErr <- httpSrv.Serve(ln) }()

	if _, err := fmt.Fprintf(out, "ctmgr serve: listening on %s (JSON API under /api/v1; press Ctrl-C to stop)\n", ln.Addr()); err != nil {
		_ = httpSrv.Close()
		return err
	}

	select {
	case err := <-serveErr:
		if errors.Is(err, http.ErrServerClosed) {
			return nil
		}
		return err
	case <-ctx.Done():
		// Graceful shutdown: stop accepting, let in-flight requests finish
		// — bounded, so a hung remote probe cannot block the process exit
		// forever. The store is closed by the defer, after in-flight
		// handlers are done.
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		_ = httpSrv.Shutdown(shutdownCtx)
		// Shutdown waits for the handlers; Serve has returned by now.
		if err := <-serveErr; !errors.Is(err, http.ErrServerClosed) {
			return err
		}
		return nil
	}
}

func init() {
	rootCmd.AddCommand(serveCmd)
	serveCmd.Flags().StringVar(&serveListen, "listen", "",
		`listen address override, "host:port" (default: serve.listen from the config, `+config.DefaultServeListen+`)`)
}
