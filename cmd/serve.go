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

// serveSchedulerInterval is the daemon's tick-loop period. A package
// variable so tests can shrink it (the smoke test stays bounded); production
// always gets the scheduler's own default.
var serveSchedulerInterval time.Duration

var serveCmd = &cobra.Command{
	Use:   "serve",
	Short: "Run the ctmgr daemon — JSON API and the read-only web dashboard",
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

// wildcardListen reports whether a listen address binds every interface
// (the Host-guard wildcard posture; see server.IsWildcardListenHost).
func wildcardListen(listen string) bool {
	host, _, err := net.SplitHostPort(listen)
	if err != nil {
		return false
	}
	return server.IsWildcardListenHost(host)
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
	sv.SetLogf(func(format string, args ...any) {
		_, _ = fmt.Fprintf(out, "ctmgr serve: "+format+"\n", args...)
	})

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

	if _, err := fmt.Fprintf(out, "ctmgr serve: listening on %s (JSON API under /api/v1; press Ctrl-C to stop)", ln.Addr()); err != nil {
		_ = httpSrv.Close()
		return err
	}
	// v0.3.1: a wildcard bind ("0.0.0.0", "[::]", "*") exposes the daemon
	// on every interface, and the Host guard derives NO allowed host from
	// a wildcard (fail closed). With no allowed_hosts configured the
	// operator would see every non-loopback Host answered 421 with no
	// clue — say the fix out loud, on the banner, at start.
	if wildcardListen(listen) && len(cfg.Serve.AllowedHosts) == 0 {
		if _, err := fmt.Fprintf(out, " (non-loopback access requires serve.allowed_hosts entries)"); err != nil {
			_ = httpSrv.Close()
			return err
		}
	}
	if _, err := fmt.Fprintln(out); err != nil {
		_ = httpSrv.Close()
		return err
	}

	// The backup scheduler (ADR-0013 pass 4b): one goroutine, the same
	// serve context as the HTTP server — SIGINT/SIGTERM stops both. The
	// done channel is waited on during graceful shutdown so an in-flight
	// scheduled backup (aborted through its context) is finished winding
	// down before runServe returns and the store closes.
	sched := server.NewScheduler(s, cfg)
	if serveSchedulerInterval > 0 {
		sched.SetInterval(serveSchedulerInterval)
	}
	sched.SetLogf(func(format string, args ...any) {
		_, _ = fmt.Fprintf(out, "ctmgr serve: scheduler: "+format+"\n", args...)
	})
	schedDone := make(chan struct{})
	go func() {
		defer close(schedDone)
		sched.Run(ctx)
	}()

	select {
	case err := <-serveErr:
		// A serve-level failure (bind error, listener close) must not leak
		// the still-ticking scheduler goroutine.
		<-schedDone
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
			<-schedDone
			return err
		}
		// The scheduler shares the serve context, so its Run unwinds too;
		// in-flight scheduled backups see the canceled context and abort.
		select {
		case <-schedDone:
		case <-time.After(10 * time.Second):
			// Bounded: never hold the process hostage to a hung fire.
		}
		return nil
	}
}

func init() {
	rootCmd.AddCommand(serveCmd)
	serveCmd.Flags().StringVar(&serveListen, "listen", "",
		`listen address override, "host:port" (default: serve.listen from the config, `+config.DefaultServeListen+`)`)
}
