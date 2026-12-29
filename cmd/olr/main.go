// Command olr is the open-llm-router: one binary that serves the API and,
// the bootstrap admin commands.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"net"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/arm2arm/open-llm-router/internal/activity"
	"github.com/arm2arm/open-llm-router/internal/auth"
	"github.com/arm2arm/open-llm-router/internal/backendlimits"
	"github.com/arm2arm/open-llm-router/internal/backendpolicy"
	"github.com/arm2arm/open-llm-router/internal/config"
	"github.com/arm2arm/open-llm-router/internal/db"
	"github.com/arm2arm/open-llm-router/internal/endpoints"
	"github.com/arm2arm/open-llm-router/internal/groupsync"
	"github.com/arm2arm/open-llm-router/internal/home"
	"github.com/arm2arm/open-llm-router/internal/limits"
	"github.com/arm2arm/open-llm-router/internal/metrics"
	"github.com/arm2arm/open-llm-router/internal/portal"
	"github.com/arm2arm/open-llm-router/internal/proxy"
	"github.com/arm2arm/open-llm-router/internal/requesttrace"
	"github.com/arm2arm/open-llm-router/internal/retention"
	"github.com/arm2arm/open-llm-router/internal/server"
	"github.com/arm2arm/open-llm-router/internal/settings"
	usagewriter "github.com/arm2arm/open-llm-router/internal/usage"
)

const usage = `usage: olr <command> [flags]

commands:
  serve    run the router
  admin    manage local users and API keys
  migrate  apply database migrations and exit
  config   check a config file without starting the router
  version  show version, commit and Go version

Run "olr <command> -h" for the flags of a command.
`

func main() {
	if len(os.Args) < 2 {
		fmt.Fprint(os.Stderr, usage)
		os.Exit(2)
	}
	var err error
	switch cmd, args := os.Args[1], os.Args[2:]; cmd {
	case "serve":
		err = serve(args)
	case "admin":
		err = admin(args, os.Stdout, os.Stderr)
	case "migrate":
		err = migrateCommand(args, os.Stdout)
	case "config":
		err = configCommand(args, os.Stdout, os.Stderr)
	case "version":
		err = versionCommand(args, os.Stdout)
	case "help", "-h", "-help", "--help":
		fmt.Print(usage)
	default:
		fmt.Fprintf(os.Stderr, "olr: unknown command %q\n\n%s", cmd, usage)
		os.Exit(2)
	}
	switch {
	case errors.Is(err, flag.ErrHelp):
	case errors.Is(err, errUsage):
		os.Exit(2)
	case err != nil:
		// Start-up errors go to stderr as plain text: they are read by the
		// person who started the process. Everything after that is a JSON
		// log line on stdout.
		fmt.Fprintf(os.Stderr, "olr: %v\n", err)
		os.Exit(1)
	}
}

// errUsage reports a command line that the flag package has already
// explained on stderr.
var errUsage = errors.New("invalid command line")

func serve(args []string) error {
	fs := flag.NewFlagSet("olr serve", flag.ContinueOnError)
	configPath := fs.String("config", os.Getenv("OLR_CONFIG"), "path of the YAML config `file` (default: $OLR_CONFIG)")
	listen := fs.String("listen", ":8080", "`address` to listen on")
	grace := fs.Duration("shutdown-grace", 30*time.Second, "`time` that requests in flight get to finish after SIGTERM")
	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return err
		}
		return errUsage
	}
	if fs.NArg() > 0 {
		fmt.Fprintf(os.Stderr, "olr serve: unexpected argument %q\n", fs.Arg(0))
		return errUsage
	}
	if *configPath == "" {
		return errors.New("no config file: set OLR_CONFIG or pass -config")
	}
	cfg, err := config.Load(*configPath)
	if err != nil {
		return err
	}

	// The first SIGTERM or Ctrl-C starts a graceful shutdown. Handling of the
	// signal is then switched off again, so that a second one ends the
	// process at once.
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM, os.Interrupt)
	defer stop()
	go func() {
		<-ctx.Done()
		stop()
	}()
	database, err := db.Open(ctx, cfg.DatabaseURL)
	if err != nil {
		return err
	}
	defer database.Close()
	log := slog.New(slog.NewJSONHandler(os.Stdout, nil))
	fileConfig := cfg
	destinations, err := backendpolicy.New(fileConfig, os.LookupEnv)
	if err != nil {
		return err
	}
	// Managed settings replace their domain's file values before anything
	// uses them; endpoint revisions then apply on top of that base.
	settingsCipher, err := settings.LoadCipher(os.Getenv)
	if err != nil {
		return err
	}
	// Routing revisions apply first (an unappliable one fails startup with a
	// rollback command); authentication applies on top (an unappliable one
	// turns SSO off). Per-model endpoint revisions apply only while routing
	// is file-managed.
	routingSettings := &settings.RoutingService{DB: database, File: fileConfig, Cipher: settingsCipher, Tokens: destinations.Token,
		Verify: endpoints.VerifyDestinations(destinations)}
	authSettings := &settings.AuthenticationService{DB: database, File: fileConfig, Cipher: settingsCipher, Lookup: os.LookupEnv}
	settingsCtx, cancelSettings := context.WithTimeout(ctx, 10*time.Second)
	routed, err := routingSettings.Apply(settingsCtx, fileConfig, log)
	if err != nil {
		cancelSettings()
		return err
	}
	managed, err := authSettings.Apply(settingsCtx, routed.Config, log)
	cancelSettings()
	if err != nil {
		return err
	}
	baseConfig := managed.Config
	cfg, err = endpoints.Load(ctx, database, baseConfig, destinations)
	if err != nil {
		return err
	}
	bootstrapCtx, cancelBootstrap := context.WithTimeout(ctx, 30*time.Second)
	_, _, err = bootstrapAdministrator(bootstrapCtx, database, "", false)
	cancelBootstrap()
	if err != nil {
		return err
	}
	authCtx, cancelAuth := context.WithTimeout(ctx, 10*time.Second)
	credentialDB, err := db.OpenCredentials(authCtx, database)
	if err != nil {
		cancelAuth()
		return err
	}
	defer credentialDB.Close()
	authenticator, err := auth.New(authCtx, credentialDB)
	cancelAuth()
	if err != nil {
		return err
	}
	defer authenticator.Close()
	authenticator.Forwarders = cfg.Forwarders

	syncStats := &groupsync.Stats{}
	ssoServices := newOIDCServices(cfg, database, credentialDB, authenticator, log, syncStats)
	defer ssoServices.Close()
	ln, err := net.Listen("tcp", *listen)
	if err != nil {
		return err
	}
	defer ln.Close()

	accounting := usagewriter.NewWriterInLocation(database, log, cfg.Limits.Location)
	var closeContentTraces func()
	var shutdownObservability func(context.Context) error
	defer func() {
		flushAccountingAndTelemetry(log, accounting.Close, closeContentTraces, shutdownObservability)
	}()
	traces, err := requesttrace.New(ctx, database, log, cfg.ContentTracing)
	if err != nil {
		return err
	}
	closeContentTraces = traces.Close
	// Live portal updates end with the signal context, so open event streams
	// never hold up graceful shutdown.
	liveCtx, stopLive := context.WithCancel(ctx)
	live := activity.New(liveCtx.Done(), database, log)
	defer func() { stopLive(); live.Wait() }()
	traces.Activity = live
	forwarder := proxy.New(cfg)
	forwarder.BackendLimits = &backendlimits.Manager{DB: database}
	forwarder.Traces = traces
	forwarder.Activity = live
	forwarder.ConfigureDestinations(destinations)
	forwarder.Usage = accounting
	forwarder.Limits = limits.New(database, cfg.Limits.Location, time.Now)
	observabilityOptions, err := metrics.Environment(os.Getenv)
	if err != nil {
		return err
	}
	observabilityOptions.PoolSource = forwarder.CurrentPools
	observabilityOptions.DatabaseHealth = func(ctx context.Context) bool { return database.Ping(ctx) == nil }
	observabilityOptions.InvalidationHealth = func() bool { _, healthy := authenticator.Freshness(); return healthy }
	observabilityOptions.GroupSync = syncStats
	observability, err := metrics.New(ctx, observabilityOptions, forwarder.Pools, accounting)
	if err != nil {
		return err
	}
	shutdownObservability = observability.Shutdown
	traces.RegisterMetrics(observability.Registry)
	forwarder.Metrics = observability
	defer forwarder.Close()
	retentionDone := make(chan struct{})
	retentionCtx, cancelRetention := context.WithCancel(context.Background())
	go func() {
		defer close(retentionDone)
		retention.Run(retentionCtx, database, cfg.Retention, cfg.Limits.Location, log)
	}()
	defer func() { cancelRetention(); <-retentionDone }()
	// Health checks keep running during graceful shutdown until Run returns.
	healthCtx, cancelHealth := context.WithCancel(context.Background())
	healthDone := make(chan struct{})
	go func() { defer close(healthDone); forwarder.RunHealth(healthCtx) }()
	defer func() { cancelHealth(); <-healthDone }()
	srv := server.New(log)
	srv.Handle("/", home.New(true))
	srv.SetAPIMiddleware(authenticator.Middleware)
	srv.SetCORS(cfg.CORS)
	srv.SetReadiness(func(ctx context.Context) bool {
		// The portal and management API must remain reachable to repair failed
		// inference backends. Individual inference calls fail closed with 503.
		return database.Ping(ctx) == nil
	})
	forwarder.Register(srv.Handle)
	srv.Handle("GET /metrics", observability.Handler())
	portalCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
	portalHandler, err := portal.New(portalCtx, cfg, database, forwarder.Limits)
	cancel()
	if err != nil {
		return err
	}
	defer portalHandler.Close()
	portalHandler.RegisterMetrics(observability.Registry)
	portalHandler.Traces = traces
	portalHandler.Activity = live
	portalHandler.Pools = forwarder.Pools
	portalHandler.Endpoints = &endpoints.Service{DB: database, Base: baseConfig, Policy: destinations, Runtime: forwarder}
	portalHandler.Settings = authSettings
	routingSettings.Current = func() *config.Config { cfg, _ := forwarder.Snapshot(); return cfg }
	portalHandler.Routing, portalHandler.RoutingRuntime = routingSettings, forwarder
	portalHandler.SetRoutingRuntime(routed)
	portalHandler.SetSettingsRuntime(managed)
	portalHandler.AuthServices = ssoServices
	portalHandler.GroupSync = ssoServices
	srv.Handle("/api/admin/v1", portalHandler)
	srv.Handle("/api/admin/v1/", portalHandler)
	srv.Handle("/portal", portalHandler)
	srv.Handle("/portal/", portalHandler)

	log.Info("listening", "addr", ln.Addr().String(), "config", *configPath, "models", len(cfg.Models))
	if err := srv.Run(ctx, ln, *grace); err != nil {
		return err
	}
	log.Info("stopped")
	return nil
}

// migrateCommand applies pending migrations, for deployments that migrate
// before starting routers (a Kubernetes init container or job).
func migrateCommand(args []string, out io.Writer) error {
	fs := flag.NewFlagSet("olr migrate", flag.ContinueOnError)
	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return err
		}
		return errUsage
	}
	if fs.NArg() > 0 {
		return errUsage
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()
	pool, err := db.Open(ctx, os.Getenv(config.EnvDatabaseURL))
	if err != nil {
		return err
	}
	defer pool.Close()
	version, err := db.Version(ctx, pool)
	if err != nil {
		return errors.New("read schema version failed")
	}
	_, err = fmt.Fprintf(out, "schema version %d\n", version)
	return err
}
