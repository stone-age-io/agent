package edge

import (
	"context"
	"fmt"
	"log"
	"os"
	"sync"
	"time"

	"github.com/nats-io/nats.go"
	"github.com/prometheus/client_golang/prometheus"

	"github.com/stone-age-io/agent/internal/health"
	"github.com/stone-age-io/agent/internal/natsd"
)

// Edge is this gateway's leaf-node duties: the embedded server if it hosts one,
// the connection to the local leaf, and the declared KV sync.
//
// It is built before it is run, because its checks and gauges have to be
// registered with the agent's readiness registry before that starts serving.
type Edge struct {
	cfg *Config
	st  *state

	// srv is the embedded leaf while Run is hosting one, for ReloadEmbedded.
	// Guarded because the leaf refresh reaches it from a scheduler goroutine.
	mu  sync.Mutex
	srv *natsd.Server
}

// New builds the edge without starting anything.
func New(cfg *Config) *Edge {
	return &Edge{cfg: cfg, st: &state{}}
}

// RegisterChecks adds the questions only a box with a leaf on it can answer.
// Call it before the agent starts its prober.
func (e *Edge) RegisterChecks(reg *health.Registry) {
	registerChecks(reg, e.st)
}

// Collector returns the agent_edge_* gauges, for the agent's metrics endpoint.
func (e *Edge) Collector() prometheus.Collector {
	return &collector{state: e.st}
}

// Run brings up the edge and blocks until ctx is done.
//
// The edge opens its OWN connection to the local leaf. The agent's connection may
// point at the hub, and sharing one would tie the credential-rotation reconnect
// to the twin watchers.
func (e *Edge) Run(ctx context.Context) error {
	if e.cfg.EmbeddedConfig != "" {
		srv, err := startEmbeddedNATS(e.cfg)
		if err != nil {
			return err
		}
		e.setServer(srv)
		defer func() {
			e.setServer(nil)
			srv.Stop()
		}()
	}

	nc, err := nats.Connect(e.cfg.LocalNatsURL, localConnectOptions(e.cfg)...)
	if err != nil {
		return fmt.Errorf("connect to local NATS at %s: %w", e.cfg.LocalNatsURL, err)
	}
	defer nc.Close()
	e.st.setConn(nc)

	// Returns immediately when nothing is declared, and is fail-soft throughout:
	// sync moves data-plane traffic and is opt-in, so failing to wire up a bucket
	// logs, records it as down, and leaves the bus alone rather than taking the
	// site down with it. Entries that fail are retried on a timer; see sync.go.
	startSync(ctx, nc, e.cfg, e.st)

	<-ctx.Done()
	return nil
}

// ReloadEmbedded has the leaf this process hosts re-read its config file.
//
// It errors when no server is up. One that has not started yet will read the
// rewritten file when it does.
func (e *Edge) ReloadEmbedded() error {
	e.mu.Lock()
	srv := e.srv
	e.mu.Unlock()
	if srv == nil {
		return fmt.Errorf("the embedded leaf is not running")
	}
	return srv.Reload()
}

func (e *Edge) setServer(srv *natsd.Server) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.srv = srv
}

// localConnectOptions dials the leaf on this box.
//
// Both retry options are load-bearing. MaxReconnects(-1): the default gives up
// after about two minutes and leaves a dead connection. RetryOnFailedConnect: a
// separately supervised leaf often starts after the agent, and without this Run
// would return and the edge would never start.
//
// There is only .creds auth, because `agent -leaf-config` writes one and a
// gateway signs in to its local leaf with it.
func localConnectOptions(cfg *Config) []nats.Option {
	opts := []nats.Option{
		nats.UserCredentials(cfg.CredsFile),
		nats.Name(cfg.ConnName),
		nats.RetryOnFailedConnect(true),
		nats.MaxReconnects(-1),
		nats.ReconnectWait(2 * time.Second),
		nats.DisconnectErrHandler(func(_ *nats.Conn, err error) {
			log.Printf("⚠️ agent: disconnected from local NATS: %v (retrying indefinitely)", err)
		}),
		nats.ReconnectHandler(func(c *nats.Conn) {
			log.Printf("agent: reconnected to local NATS at %s", c.ConnectedUrl())
		}),
		nats.ClosedHandler(func(_ *nats.Conn) {
			// Run's deferred shutdown is the expected caller. The other one is
			// nats.go giving up after repeated authorization failures, which
			// MaxReconnects does not prevent and which is what a revoked edge
			// credential looks like. Say so rather than spinning in silence.
			log.Printf("⚠️ agent: local NATS connection closed permanently")
		}),
	}
	if cfg.InboxPrefix != "" {
		opts = append(opts, nats.CustomInboxPrefix(cfg.InboxPrefix))
	}
	return opts
}

// startEmbeddedNATS runs this site's leaf node inside the agent process, from the
// same nats-leaf.conf a separate nats-server would read.
//
// It is not the default. A separately supervised nats-server is the better shape
// where an init system manages services, because the bus then survives an agent
// restart or upgrade.
func startEmbeddedNATS(cfg *Config) (*natsd.Server, error) {
	if _, err := os.Stat(cfg.EmbeddedConfig); err != nil {
		if os.IsNotExist(err) {
			return nil, fmt.Errorf(
				"leaf config not found at %s\n"+
					"       Bootstrap it first:  agent -leaf-config",
				cfg.EmbeddedConfig)
		}
		return nil, fmt.Errorf("cannot read leaf config %s: %w", cfg.EmbeddedConfig, err)
	}

	// LocalNatsURL is passed so natsd can check it against the port the server
	// actually binds. Getting those two out of step leaves this process dialling
	// a leaf that only it is hosting, and failing.
	return natsd.Start(cfg.EmbeddedConfig, cfg.LocalNatsURL, "nats.urls")
}
