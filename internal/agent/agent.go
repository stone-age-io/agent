package agent

import (
	"context"
	"fmt"
	"os"
	"sync"
	"time"

	"github.com/prometheus/client_golang/prometheus"

	"github.com/stone-age-io/agent/internal/config"
	"github.com/stone-age-io/agent/internal/edge"
	"github.com/stone-age-io/agent/internal/health"
	natsclient "github.com/stone-age-io/agent/internal/nats"
	"github.com/stone-age-io/agent/internal/nebula"
	"github.com/stone-age-io/agent/internal/observe"
	"github.com/stone-age-io/agent/internal/platform"
	"github.com/stone-age-io/agent/internal/scheduler"
	"github.com/stone-age-io/agent/internal/tasks"
	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
	"gopkg.in/natefinch/lumberjack.v2"
)

// edgeStopTimeout bounds how long Shutdown waits for the edge goroutine. The
// same as natsd's start-up allowance: a large JetStream store on a slow disk is
// what makes either one slow.
const edgeStopTimeout = 30 * time.Second

// Agent represents the main agent
type Agent struct {
	config    *config.Config
	logger    *zap.Logger
	nats      *natsclient.Client
	scheduler *scheduler.Scheduler
	handlers  *natsclient.CommandHandlers
	nebula    *nebula.Manager // nil unless the overlay is enabled
	edge      *edge.Edge      // nil unless this box has a leaf to look after
	edgeDone  chan struct{}   // closed when the edge goroutine returns; nil with no edge
	observe   *observe.Server // always built: every agent answers for itself
	version   string
	ctx       context.Context // root context, cancelled on shutdown
	cancel    context.CancelFunc

	shutdownOnce sync.Once // see Shutdown: it is called twice on every stop
	shutdownErr  error
}

// New creates a new agent instance
func New(configPath string, version string) (*Agent, error) {
	// Load configuration
	cfg, err := config.Load(configPath)
	if err != nil {
		return nil, fmt.Errorf("failed to load config: %w", err)
	}

	// Initialize logger
	logger, err := initLogger(cfg.Logging)
	if err != nil {
		return nil, fmt.Errorf("failed to initialize logger: %w", err)
	}
	if _, err := redirectStdLog(logger); err != nil {
		return nil, fmt.Errorf("failed to redirect the standard logger: %w", err)
	}

	logger.Info("Starting agent",
		zap.String("version", version),
		zap.String("code", cfg.Code),
		zap.String("location", cfg.Location))

	// Manage NATS credentials through the stone-age.io platform if configured.
	// The nil-able interface values below are assigned only inside this block:
	// handing a typed nil *platform.Client to an interface parameter would make
	// it non-nil, and the rotate command and sync task both test for nil.
	var (
		credsRotator   natsclient.CredsRotator
		credsSyncer    scheduler.CredsSyncer
		platformClient *platform.Client
	)
	if cfg.NATS.Auth.Type == "platform" {
		platformClient = platform.NewClient(cfg, logger)

		// First boot: fetch the credential before anything tries to connect
		if err := platformClient.EnsureCredentials(); err != nil {
			return nil, fmt.Errorf("failed to bootstrap credentials: %w", err)
		}

		// Every boot: pick up a credential the platform re-minted while this
		// agent was down, and renew the session token. Best-effort on purpose —
		// the credential on disk is usually still good, an unreachable platform
		// must not stop a working agent from starting, and the scheduled sync
		// will retry. This is also the recovery path for a device whose
		// credential was revoked: it exits when NATS rejects it, the service
		// manager restarts it, and this call heals it on the way back up.
		if changed, err := platformClient.Sync(); err != nil {
			logger.Warn("Platform credential sync failed at startup", zap.Error(err))
		} else if changed {
			logger.Info("Adopted re-minted NATS credentials from platform")
		}

		credsRotator = platformClient
		credsSyncer = platformClient
	}

	// The hub's JetStream domain, which edge sync addresses the hub across the
	// leaf link with. It is not a config key: it arrives with the leaf config
	// from the platform, so a fleet is told it once on the Control Plane.
	//
	// Cached in the platform session file, so this touches the network at most
	// once — on the first start after bootstrap. Best-effort like the credential
	// sync above: an edge box whose platform is unreachable must still start, and
	// startSync records every declared bucket as down so /ready and /metrics say
	// why rather than going quiet.
	var hubDomain string
	if cfg.Sync.Any() && platformClient != nil {
		domain, err := platformClient.HubDomain()
		if err != nil {
			logger.Error("Could not determine the hub's JetStream domain; edge sync will not start",
				zap.Error(err))
		} else {
			hubDomain = domain
		}
	}

	// The embedded overlay, if it is enabled. Built before NATS on purpose: with
	// nats.urls pointing at an overlay address, the bus is not reachable until
	// this is up. Neither waits for the other — NATS retries in the background —
	// but there is no reason to make it retry for longer than necessary.
	var nebulaManager *nebula.Manager
	if cfg.Nebula.Enabled {
		source, err := nebulaSource(cfg, platformClient)
		if err != nil {
			return nil, err
		}

		nebulaManager = nebula.New(nebula.Options{
			Source:        source,
			CacheFile:     cfg.Nebula.CacheFile,
			VerifyTimeout: cfg.Nebula.VerifyTimeout,
			Version:       version,
			Logger:        logger,
		})

		// Best-effort, like the credential sync above. An overlay that cannot come
		// up is a serious problem, but it is not a reason to refuse to start: an
		// agent that still has NATS on the underlay is the one that can be asked
		// what went wrong, and the scheduled sync retries.
		if err := nebulaManager.Start(); err != nil {
			logger.Error("Nebula failed to start", zap.Error(err))
		}
	}

	// Create root context with cancellation
	ctx, cancel := context.WithCancel(context.Background())

	executor := tasks.NewExecutor(logger, cfg.Commands.Timeout, ctx)

	// Connect to NATS
	logger.Info("Connecting to NATS...")
	natsClient, err := natsclient.NewClient(&cfg.NATS, "agent-"+cfg.Code, logger)
	if err != nil {
		cancel()
		return nil, fmt.Errorf("failed to connect to NATS: %w", err)
	}

	// The edge, on a box that has a leaf to look after. Built here and run from
	// Run(), because its checks and gauges have to be registered with the
	// readiness registry below before anything starts probing or scraping.
	var edgeNode *edge.Edge
	if edgeEnabled(cfg) {
		edgeNode = edge.New(edgeConfig(cfg, hubDomain))
	}

	// The leaf preload refresh, on a box with a generated nats-leaf.conf beside
	// its creds. Nil everywhere else. Built after the edge because an embedded
	// leaf is reloaded through it.
	leafRefresh := leafRefresher(cfg, platformClient, edgeNode, logger)

	// Readiness and metrics. EVERY agent has these, not only a gateway: a box
	// whose uplink is down is exactly the one you want to ask how it is, and
	// cmd.health travels over the link that broke.
	//
	// The registry is assembled here, from two sources that never overlap. The
	// agent registers what any agent can answer about itself; the edge adds the
	// three questions that need a leaf on the box. This is what fixed a plain
	// device serving /ready with a failing check about a leaf it never had —
	// see edgeEnabled and observe.go.
	reg := &health.Registry{}
	registerAgentChecks(reg, cfg, natsClient, executor, nebulaManager, platformClient)

	// Registered on every agent and skipped where there is no generated leaf
	// config. Not one of the edge's checks: a separately supervised leaf with
	// no sync declared has no edge at all, and it is the shape that needs this.
	edge.RegisterLeafPreloadCheck(reg, leafRefresh)

	var collectors []prometheus.Collector
	if edgeNode != nil {
		edgeNode.RegisterChecks(reg)
		collectors = append(collectors, edgeNode.Collector())
	}

	observeServer := observe.New(observe.Options{
		Namespace:  "agent",
		Version:    version,
		Addr:       cfg.Observability.Addr,
		Token:      cfg.Observability.MetricsToken,
		Interval:   cfg.Observability.Interval,
		Registry:   reg,
		Collectors: collectors,
		LogLabel:   "agent readiness",
	})

	// Started BEFORE the command subscriptions below, and that order is
	// load-bearing: Prober.Start runs the checks once synchronously, so by the
	// time anything can ask cmd.health there is always a report to put in the
	// answer. Starting it later would leave a window where the health command
	// had to describe its own state without one.
	observeServer.Start(ctx)

	// Create command handlers (now with NATS client for health checks and version)
	handlers := natsclient.NewCommandHandlers(logger, cfg, executor, natsClient, version, credsRotator, nebulaController(nebulaManager), leafCommand(leafRefresh), observeServer)

	// Register the commands as a NATS micro service
	logger.Info("Registering command service...")
	if err := handlers.Register(); err != nil {
		cancel()
		natsClient.Close()
		return nil, fmt.Errorf("failed to register command service: %w", err)
	}

	// Create and start scheduler
	logger.Info("Starting scheduler...")
	sched, err := scheduler.New(logger, natsClient, executor, cfg, version, credsSyncer, nebulaSyncer(nebulaManager), leafJob(leafRefresh), ctx)
	if err != nil {
		cancel()
		natsClient.Close()
		return nil, fmt.Errorf("failed to create scheduler: %w", err)
	}

	var edgeDone chan struct{}
	if edgeNode != nil {
		edgeDone = make(chan struct{})
	}

	return &Agent{
		config:    cfg,
		logger:    logger,
		nats:      natsClient,
		scheduler: sched,
		handlers:  handlers,
		nebula:    nebulaManager,
		edge:      edgeNode,
		edgeDone:  edgeDone,
		observe:   observeServer,
		version:   version,
		ctx:       ctx,
		cancel:    cancel,
	}, nil
}

// Run starts the agent and blocks until shutdown
func (a *Agent) Run() error {
	// Start the scheduler
	a.scheduler.Start()

	// The edge subsystems, on a box that hosts a NATS leaf or syncs KV buckets.
	// Started like the Nebula manager and stopped by the same cancel: it owns no
	// signal handling of its own, because Shutdown's cancel already stops it.
	// Its readiness checks were registered in New and are already
	// being probed — they report it as not connected until this comes up, which
	// is exactly what is true.
	//
	// Best-effort, for the same reason the overlay is. A gateway whose local bus
	// will not come up is a serious problem, and an agent that refused to start
	// over it would be one you could not ask what went wrong.
	if a.edge != nil {
		go func() {
			defer close(a.edgeDone)
			if err := a.edge.Run(a.ctx); err != nil {
				a.logger.Error("Edge subsystems stopped", zap.Error(err))
			}
		}()
	}

	a.logger.Info("Agent running",
		zap.String("code", a.config.Code),
		zap.String("version", a.version))

	// Stop signals are not handled here. The service library listens for them
	// on every platform -- systemd, rc.d, the Windows SCM, and a terminal's
	// Ctrl+C -- and calls program.Stop, which calls Shutdown. This used to
	// listen for SIGTERM as well, which made every stop run Shutdown twice at
	// the same instant (see Shutdown).
	select {
	// Shutdown has begun, from program.Stop. It owns the stop; nothing to do.
	case <-a.ctx.Done():
		return nil

	// nats.go has given up on the connection for good — a revoked credential is
	// the usual way that happens. There is no path back to the bus from here, and
	// a restart is what re-runs the startup credential sync that can heal it. See
	// the ClosedHandler in internal/nats/client.go, and the OnFailure options in
	// cmd/agent/main.go that make the restart actually happen.
	//
	// The error is what tells main to exit non-zero, and the service manager to
	// restart us.
	case <-a.nats.Lost():
		a.logger.Error("NATS connection lost permanently, exiting for restart")
		if err := a.Shutdown(); err != nil {
			return err
		}
		return fmt.Errorf("NATS connection closed permanently")
	}
}

// Shutdown gracefully shuts down the agent. The first call does the work; every
// other call, concurrent or later, waits for it and returns what it returned.
//
// Two callers can arrive together: program.Stop on a service stop, and Run when
// NATS is lost for good. gocron's Shutdown hands its single result to whichever
// caller receives it first, so without this the other waited out StopTimeout +
// 2s and logged "timed out waiting for scheduler to stop" about a scheduler
// that had stopped cleanly. Until 0.6.2 that happened on every stop, because
// Run also listened for SIGTERM.
func (a *Agent) Shutdown() error {
	a.shutdownOnce.Do(func() { a.shutdownErr = a.shutdown() })
	return a.shutdownErr
}

func (a *Agent) shutdown() error {
	a.logger.Info("Shutting down agent gracefully")

	// Cancel the root context to signal all operations to stop
	a.cancel()

	// Stop accepting new scheduled tasks
	if err := a.scheduler.Shutdown(); err != nil {
		a.logger.Error("Error shutting down scheduler", zap.Error(err))
	}

	drainCtx, drainCancel := context.WithTimeout(context.Background(), a.config.NATS.DrainTimeout)
	defer drainCancel()

	// Drain NATS connection (wait for in-flight messages)
	if err := a.nats.Drain(drainCtx); err != nil {
		a.logger.Error("Error draining NATS", zap.Error(err))
	}

	// Wait for the edge to finish stopping. The cancel above is what stops it,
	// but nothing used to wait: an embedded leaf's Stop -- which flushes
	// JetStream -- could still be running when the process exited. Bounded,
	// because Shutdown can run when Run never did (a service stop racing the
	// start), and then nothing will ever close the channel.
	if a.edgeDone != nil {
		select {
		case <-a.edgeDone:
		case <-time.After(edgeStopTimeout):
			a.logger.Warn("Edge subsystems did not stop in time", zap.Duration("waited", edgeStopTimeout))
		}
	}

	// Stop the overlay last: NATS may have been riding on it, so draining above
	// had to happen while the tunnel was still up.
	if a.nebula != nil {
		a.nebula.Stop()
	}

	// Sync logger
	a.logger.Sync()

	a.logger.Info("Agent shutdown complete")
	return nil
}

// initLogger creates and configures the logger with log rotation
func initLogger(cfg config.LoggingConfig) (*zap.Logger, error) {
	// Parse log level
	var level zapcore.Level
	if err := level.UnmarshalText([]byte(cfg.Level)); err != nil {
		return nil, fmt.Errorf("invalid log level: %w", err)
	}

	// Create encoder config
	encoderConfig := zap.NewProductionEncoderConfig()
	encoderConfig.TimeKey = "timestamp"
	encoderConfig.EncodeTime = zapcore.ISO8601TimeEncoder

	// Create encoder for JSON logging
	fileEncoder := zapcore.NewJSONEncoder(encoderConfig)

	// Setup log rotation with lumberjack
	fileWriter := &lumberjack.Logger{
		Filename:   cfg.File,
		MaxSize:    cfg.MaxSizeMB, // megabytes
		MaxBackups: cfg.MaxBackups,
		MaxAge:     28, // days
		Compress:   true,
	}

	// Create console encoder for stdout (during development/debugging)
	consoleEncoder := zapcore.NewConsoleEncoder(encoderConfig)

	// Create multi-writer core (file with rotation + console)
	core := zapcore.NewTee(
		zapcore.NewCore(fileEncoder, zapcore.AddSync(fileWriter), level),
		zapcore.NewCore(consoleEncoder, zapcore.AddSync(os.Stdout), level),
	)

	logger := zap.New(core, zap.AddCaller(), zap.AddStacktrace(zapcore.ErrorLevel))

	return logger, nil
}

// redirectStdLog sends the standard library's log package to the agent's
// logger, and returns a function that undoes it.
//
// The edge, health, observe and natsd packages use log.Printf. That goes to
// stderr, which is not agent.log, and which a Windows service does not have.
//
// These lines carry no level, so they are written at info, or at the
// configured level when that is higher: a warning about a bucket that is not
// syncing must not vanish because logging.level is "warn".
func redirectStdLog(logger *zap.Logger) (func(), error) {
	return zap.RedirectStdLogAt(logger, max(zapcore.InfoLevel, logger.Level()))
}

// nebulaSource picks where the Nebula config comes from.
//
// config.validate has already established that a platform source implies
// stone-age auth, so a nil client here would be a programming error rather than
// a misconfiguration — but it is cheap to say so plainly instead of panicking.
func nebulaSource(cfg *config.Config, client *platform.Client) (nebula.Source, error) {
	switch cfg.Nebula.Source {
	case "platform":
		if client == nil {
			return nil, fmt.Errorf("nebula.source is \"platform\" but no platform client was built (nats.auth.type must be stone-age)")
		}
		return client.NebulaSource(), nil
	case "file":
		return nebula.FileSource{Path: cfg.Nebula.ConfigFile}, nil
	default:
		return nil, fmt.Errorf("unknown nebula.source %q", cfg.Nebula.Source)
	}
}

// nebulaController and nebulaSyncer convert a possibly-nil *nebula.Manager into
// a genuinely nil interface.
//
// A typed nil pointer assigned to an interface is not nil, and both consumers
// test for nil to decide whether the feature exists at all — the same trap the
// credential interfaces above are arranged to avoid.
func nebulaController(m *nebula.Manager) natsclient.NebulaController {
	if m == nil {
		return nil
	}
	return m
}

func nebulaSyncer(m *nebula.Manager) scheduler.NebulaSyncer {
	if m == nil {
		return nil
	}
	return m
}

// leafCommand and leafJob do the same for the leaf refresher.
func leafCommand(r *edge.LeafRefresher) natsclient.LeafRefresher {
	if r == nil {
		return nil
	}
	return r
}

func leafJob(r *edge.LeafRefresher) scheduler.LeafRefresher {
	if r == nil {
		return nil
	}
	return r
}
