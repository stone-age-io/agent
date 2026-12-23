// Package natsd runs an ordinary nats-server inside this process, from an ordinary
// config file. There is no embedded-only mode and no option derived in Go, so
// moving to an external server is a config change, and every directive in the file
// is honoured, `cluster` included.
//
// The server's lifetime is the process's: restarting the agent restarts the bus.
//
// The platform has its own copy of this package.
package natsd

import (
	"fmt"
	"log"
	"net/url"
	"os"
	"sync"
	"time"

	natsserver "github.com/nats-io/nats-server/v2/server"
)

const (
	// readyTimeout is how long to wait for the server to accept connections
	// before giving up. Generous: JetStream recovers its store on startup, and
	// a large store on slow disk is not an error.
	readyTimeout = 30 * time.Second
)

// Server wraps an embedded nats-server.
type Server struct {
	ns *natsserver.Server
}

// Start loads confPath, starts a NATS server from it, and waits for it to accept
// connections.
//
// clientURL is the address the calling process dials. It is only checked against
// the port the server listens on. clientURLSetting names the config key it came
// from, for the error.
func Start(confPath, clientURL, clientURLSetting string) (*Server, error) {
	if _, err := os.Stat(confPath); err != nil {
		// The agent's own wording. This package is a copy of the platform's, and
		// the copy it came from names the Control Plane's commands here.
		if os.IsNotExist(err) {
			return nil, fmt.Errorf(
				"NATS config not found at %s\n"+
					"       Generate a leaf config first:  agent -leaf-config\n"+
					"       Or set nats.server_config to an existing nats-server config",
				confPath)
		}
		return nil, fmt.Errorf("cannot read NATS config %s: %w", confPath, err)
	}

	opts, err := natsserver.ProcessConfigFile(confPath)
	if err != nil {
		return nil, fmt.Errorf("invalid NATS config %s: %w", confPath, err)
	}

	// PocketBase owns SIGINT/SIGTERM. Without this nats-server installs its own
	// handlers and the two fight over shutdown.
	opts.NoSigs = true

	ns, err := natsserver.NewServer(opts)
	if err != nil {
		return nil, fmt.Errorf("failed to create NATS server: %w", err)
	}

	// Route NATS output through the platform logger so there is one log stream.
	// Set before Start so nothing is written anywhere else first.
	//
	// A `log_file` in nats.conf is not honoured as a result. That is a known
	// trade for having one place to look when something goes wrong.
	logger := newLogger()
	ns.SetLogger(logger, opts.Debug, opts.Trace)

	go ns.Start()

	if err := waitReady(ns, logger); err != nil {
		ns.Shutdown()
		ns.WaitForShutdown()
		return nil, err
	}

	if err := checkPortsAgree(ns.ClientURL(), clientURL, clientURLSetting, confPath); err != nil {
		ns.Shutdown()
		ns.WaitForShutdown()
		return nil, err
	}

	log.Printf("✅ Embedded NATS server listening on %s (config: %s)", ns.ClientURL(), confPath)
	return &Server{ns: ns}, nil
}

// waitReady blocks until the server accepts connections, or fails.
//
// It polls, because a server can log a fatal and never become ready. nats-server's
// Start() returns after a fatal instead of panicking, so the recorded message is
// the only diagnosis, and polling reports it at once.
func waitReady(ns *natsserver.Server, logger *logger) error {
	deadline := time.Now().Add(readyTimeout)
	for {
		if ns.ReadyForConnections(250 * time.Millisecond) {
			// A server can accept connections while a subsystem the config
			// asked for failed. Refuse it: JetStream silently missing is worse
			// than not starting, because the twins just never persist.
			if reason := logger.lastFatal(); reason != "" {
				return fmt.Errorf("embedded NATS server started but reported a fatal error: %s", reason)
			}
			return nil
		}
		if reason := logger.lastFatal(); reason != "" {
			return fmt.Errorf("embedded NATS server failed to start: %s", reason)
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("embedded NATS server did not become ready within %s", readyTimeout)
		}
	}
}

// checkPortsAgree fails when the embedded server listens on a different port from
// the one the calling process dials, which would leave the caller retrying forever
// against its own server. Hosts are not compared: the server may bind 0.0.0.0
// while the URL names a hostname.
func checkPortsAgree(listenURL, configuredURL, setting, confPath string) error {
	listenPort, err := portOf(listenURL)
	if err != nil {
		return fmt.Errorf("cannot parse embedded server address %q: %w", listenURL, err)
	}
	configuredPort, err := portOf(configuredURL)
	if err != nil {
		// Not our business to validate the caller's URL beyond this check.
		return nil
	}
	if listenPort == configuredPort {
		return nil
	}
	return fmt.Errorf(
		"embedded NATS server listens on port %s but %s is %s\n"+
			"       Nothing in this process would ever reach it. Make them agree:\n"+
			"       set %s to port %s, or set `port: %s` in %s",
		listenPort, setting, configuredURL, setting, listenPort, configuredPort, confPath)
}

func portOf(rawURL string) (string, error) {
	u, err := url.Parse(rawURL)
	if err != nil {
		return "", err
	}
	if p := u.Port(); p != "" {
		return p, nil
	}
	if u.Host == "" {
		return "", fmt.Errorf("no host in %q", rawURL)
	}
	return "4222", nil // NATS default when the URL omits a port
}

// Reload re-reads the server's config file and applies what nats-server can change
// in place, as SIGHUP does to a standalone one. Under `resolver: MEMORY` that
// includes the preloaded account JWTs, and so their revocations. What it refuses,
// such as a changed operator or listen port, leaves the running server as it was.
func (s *Server) Reload() error {
	if s == nil || s.ns == nil {
		return fmt.Errorf("no embedded NATS server is running")
	}
	return s.ns.Reload()
}

// ClientURL is the address the embedded server accepts clients on -- the port
// it actually bound, which differs from the config when that says `port: -1`.
func (s *Server) ClientURL() string {
	if s == nil || s.ns == nil {
		return ""
	}
	return s.ns.ClientURL()
}

// Stop shuts the server down and waits for it to finish.
func (s *Server) Stop() {
	if s == nil || s.ns == nil {
		return
	}
	log.Println("ℹ️ Shutting down embedded NATS server")
	s.ns.Shutdown()
	s.ns.WaitForShutdown()
}

// logger adapts nats-server's Logger onto the standard library log package, which
// internal/agent redirects to the agent's log.
//
// Fatalf deliberately does not exit: it records the message, so Start can report a
// real reason instead of a timeout.
type logger struct {
	mu    sync.Mutex
	fatal string
}

func newLogger() *logger { return &logger{} }

func (l *logger) lastFatal() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.fatal
}

func (l *logger) Noticef(format string, v ...any) { log.Printf("nats: "+format, v...) }
func (l *logger) Warnf(format string, v ...any)   { log.Printf("nats: ⚠️  "+format, v...) }
func (l *logger) Errorf(format string, v ...any)  { log.Printf("nats: ❌ "+format, v...) }
func (l *logger) Debugf(format string, v ...any)  { log.Printf("nats: "+format, v...) }
func (l *logger) Tracef(format string, v ...any)  { log.Printf("nats: "+format, v...) }

func (l *logger) Fatalf(format string, v ...any) {
	msg := fmt.Sprintf(format, v...)
	l.mu.Lock()
	l.fatal = msg
	l.mu.Unlock()
	log.Printf("nats: ❌ %s", msg)
}
