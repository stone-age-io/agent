// Package nebula runs an embedded Nebula overlay host inside the agent and keeps
// its config current.
//
// Keeping it current is the point. Nebula has no CRL: revoking a certificate means
// listing its fingerprint in every other host's config, so a mesh only converges
// if its members re-read their configs. CA rotation and renewal need the same.
//
// This package is deliberately free of HTTP. Fetching is a Source, implemented for
// the platform in internal/platform. docs/nebula-design.md has the decisions.
package nebula

import (
	"errors"
	"fmt"
	"net/netip"
	"os"
	"sync"
	"time"

	nebulalib "github.com/slackhq/nebula"
	nebulaconfig "github.com/slackhq/nebula/config"
	"go.uber.org/zap"

	"github.com/stone-age-io/agent/internal/utils"
)

// verifyPoll is how often the verify step asks whether a lighthouse tunnel has
// come up. Short enough that a healthy config is confirmed promptly, long enough
// that the wait is not a spin loop.
const verifyPoll = 500 * time.Millisecond

// Manager owns the embedded Nebula host: its config, its lifecycle, and the
// decision about whether a newly fetched config is safe to keep.
type Manager struct {
	source        Source
	cacheFile     string
	verifyTimeout time.Duration
	version       string
	logger        *zap.Logger

	// mu serialises everything that touches control or the applied config. Sync
	// runs on the scheduler, Restart arrives on a NATS command, and Stop comes
	// from shutdown — all three mutate the same Nebula instance.
	mu       sync.Mutex
	control  *nebulalib.Control
	nebCfg   *nebulaconfig.C
	applied  string // the YAML currently running
	revision string // the source revision that YAML came from
	lastSync time.Time
	rolled   bool   // the running config is a rollback, not what the source wanted
	lastErr  string // most recent failure, for the health payload
}

// Options configures a Manager. CacheFile may be empty, in which case nothing is
// cached and a rollback has nowhere to fall back to — which is the correct
// behaviour for a file source, whose config is already on disk.
type Options struct {
	Source        Source
	CacheFile     string
	VerifyTimeout time.Duration
	Version       string
	Logger        *zap.Logger
}

func New(opts Options) *Manager {
	return &Manager{
		source:        opts.Source,
		cacheFile:     opts.CacheFile,
		verifyTimeout: opts.VerifyTimeout,
		version:       opts.Version,
		logger:        opts.Logger,
	}
}

// Start brings the overlay up, preferring the source and falling back to the
// cached config. A device that reboots while the platform is unreachable still has
// to reach the mesh, which may be how anyone would reach the device to fix it.
func (m *Manager) Start() error {
	m.mu.Lock()
	defer m.mu.Unlock()

	return m.bringUpLocked(m.source.Fetch(""))
}

// bringUpLocked starts Nebula when nothing is running: on what the source just
// answered, or on the cache.
//
// THE LAST CONFIG WE HAVE IS NEVER STOPPED FOR BEING UNABLE TO REACH A
// LIGHTHOUSE. Nebula keeps trying by itself, so a site that boots before its
// uplink joins the mesh when the uplink returns. Only a config with a different
// one to fall back to is verified.
func (m *Manager) bringUpLocked(fetched Fetched, err error) error {
	cached, cacheErr := m.readCache()

	if err == nil && fetched.Changed {
		err = m.startLocked(fetched.YAML, fetched.Revision)
		if err == nil && cacheErr == nil && cached != fetched.YAML {
			err = m.verifyLocked()
		}
		if err == nil {
			m.rolled = false
			m.lastErr = ""
			m.cacheLocked(fetched.YAML)
			return nil
		}
		m.stopLocked()
		m.logger.Error("Nebula config from source failed to start, falling back to cache",
			zap.String("source", m.source.Name()),
			zap.Error(err))
	} else if err != nil {
		m.logger.Warn("Could not fetch the Nebula config, falling back to cache",
			zap.String("source", m.source.Name()),
			zap.Error(err))
	}

	if cacheErr != nil {
		if err == nil {
			err = cacheErr
		}
		m.lastErr = err.Error()
		return fmt.Errorf("no usable Nebula config: %w", err)
	}

	if startErr := m.startLocked(cached, ""); startErr != nil {
		m.lastErr = startErr.Error()
		return fmt.Errorf("cached Nebula config failed to start: %w", startErr)
	}

	m.rolled = true
	m.lastErr = ""
	m.logger.Warn("Running Nebula on the cached config")
	return nil
}

// Sync asks the source whether the config changed and adopts it if so, reporting
// whether anything was applied.
//
// This is the convergence path: it is what makes a revocation, a renewed
// certificate, or a rotated CA actually reach this device.
func (m *Manager) Sync() (bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()

	fetched, err := m.source.Fetch(m.revision)
	m.lastSync = time.Now()

	// Nothing is running, because every earlier start failed. Try again with
	// the cache as well, or a device whose platform is reached over the mesh
	// could never come back.
	if m.control == nil && (err != nil || fetched.Changed) {
		if err := m.bringUpLocked(fetched, err); err != nil {
			return false, err
		}
		return true, nil
	}

	if err != nil {
		m.lastErr = err.Error()
		return false, err
	}

	if !fetched.Changed {
		m.lastErr = ""
		return false, nil
	}

	// Running on the cache, and the source holds the same config. Only the
	// revision is news; applying it again would drop tunnels for nothing.
	if fetched.YAML == m.applied {
		m.revision = fetched.Revision
		m.rolled = false
		m.lastErr = ""
		return false, nil
	}

	previous, previousRevision := m.applied, m.revision

	if err := m.applyLocked(fetched.YAML, fetched.Revision); err != nil {
		m.lastErr = err.Error()
		m.logger.Error("New Nebula config did not come up, rolling back",
			zap.String("revision", fetched.Revision),
			zap.Error(err))

		// Not verified: this is the last config we have. See bringUpLocked.
		m.stopLocked()
		if rbErr := m.startLocked(previous, previousRevision); rbErr != nil {
			// Nothing is running now. Say so loudly; the next sync tries both
			// the source and the cache again.
			m.logger.Error("Rollback to the previous Nebula config also failed",
				zap.Error(rbErr))
			return false, errors.Join(err, rbErr)
		}

		m.rolled = true
		return false, err
	}

	m.rolled = false
	m.lastErr = ""
	m.cacheLocked(fetched.YAML)

	m.logger.Info("Adopted new Nebula config",
		zap.String("revision", fetched.Revision),
		zap.String("source", m.source.Name()))
	return true, nil
}

// Restart bounces Nebula on the config already running.
//
// It deliberately does not re-fetch: that is Sync's job, and keeping the two
// apart keeps each one dumb. This is the verb for a wedged tunnel, not for
// convergence. With nothing running there is nothing to bounce, so it does what
// a start does. It does not wait for a lighthouse; cmd.health reports that.
func (m *Manager) Restart() error {
	m.mu.Lock()
	defer m.mu.Unlock()

	if m.control == nil {
		return m.bringUpLocked(m.source.Fetch(""))
	}

	// Captured before stopping: stopLocked clears both, since after it there is
	// no running config for them to describe.
	yaml, revision := m.applied, m.revision

	m.stopLocked()

	if err := m.startLocked(yaml, revision); err != nil {
		m.lastErr = err.Error()
		return err
	}

	m.lastErr = ""
	return nil
}

// Stop shuts the overlay down. Safe to call when it was never started.
func (m *Manager) Stop() {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.stopLocked()
}

// applyLocked replaces the running config with a new one and verifies that it
// worked. On an error the caller must roll back: Nebula may be stopped, or running
// on the config that failed.
//
// THE AGENT DOES NOT CLASSIFY CONFIG CHANGES, and must not. Nebula already does,
// and a table here of which keys hot-reload would drift from it on every upgrade.
// So the steps are outcomes: reload, and if that fails in any way or the overlay
// does not come back, restart.
//
// RestartRequired sticks to a config.C until the process restarts, but a restart
// here builds a new one, so it does not force one on every later reload.
func (m *Manager) applyLocked(yaml, revision string) error {
	res := m.nebCfg.ReloadConfigString(yaml)
	switch {
	case res.Err != nil:
		m.logger.Warn("Nebula config reload failed, restarting instead", zap.Error(res.Err))
	case res.Failed:
		m.logger.Warn("Nebula could not apply part of the new config, restarting instead")
	case res.RestartRequired:
		m.logger.Info("The new Nebula config changes keys that apply only on a restart, restarting",
			zap.Strings("keys", res.RestartKeys))
	default:
		err := m.verifyLocked()
		if err == nil {
			m.applied, m.revision = yaml, revision
			return nil
		}
		m.logger.Warn("Overlay did not come back after reload, restarting", zap.Error(err))
	}

	m.stopLocked()
	if err := m.startLocked(yaml, revision); err != nil {
		return err
	}
	return m.verifyLocked()
}

// startLocked builds a fresh Nebula instance from a config string. It does not
// verify: only a caller with another config to fall back to should.
func (m *Manager) startLocked(yaml, revision string) error {
	c := nebulaconfig.NewC(newSlogLogger(m.logger))
	if err := c.LoadString(yaml); err != nil {
		return fmt.Errorf("parse nebula config: %w", err)
	}

	// A nil device factory gives the platform's own TUN. configTest is false: this
	// is the real thing.
	control, err := nebulalib.Main(c, false, m.version, newSlogLogger(m.logger), nil)
	if err != nil {
		return fmt.Errorf("start nebula: %w%s", err, windowsTunHint())
	}

	if err := control.Start(); err != nil {
		control.Stop()
		return fmt.Errorf("start nebula control: %w", err)
	}

	m.control, m.nebCfg = control, c
	m.applied, m.revision = yaml, revision
	return nil
}

func (m *Manager) stopLocked() {
	if m.control == nil {
		return
	}

	m.logger.Info("Stopping Nebula")
	m.control.Stop()
	m.control, m.nebCfg = nil, nil
	m.applied, m.revision = "", ""
}

// verifyLocked decides whether the running config actually reached the mesh.
//
// Nebula starting at all already catches bad YAML, a bad firewall rule and a key
// or certificate that does not match. What survives is a valid config that can
// talk to nobody, such as one with the wrong CA, and catching that means waiting
// for a handshake.
//
// It waits only when the config names a lighthouse to reach. A lighthouse has
// nobody to hand shake with, and a false positive here would roll back a good
// config.
func (m *Manager) verifyLocked() error {
	lighthouses := m.lighthouseTargetsLocked()
	if len(lighthouses) == 0 {
		return nil
	}

	deadline := time.Now().Add(m.verifyTimeout)
	for {
		for _, addr := range lighthouses {
			if m.control.GetHostInfoByVpnAddr(addr, false) != nil {
				return nil
			}
		}

		if time.Now().After(deadline) {
			return fmt.Errorf("no lighthouse reachable within %v", m.verifyTimeout)
		}
		time.Sleep(verifyPoll)
	}
}

// lighthouseTargetsLocked returns the lighthouses this host is meant to reach,
// and nothing when this host is itself a lighthouse.
func (m *Manager) lighthouseTargetsLocked() []netip.Addr {
	if m.nebCfg == nil || m.nebCfg.GetBool("lighthouse.am_lighthouse", false) {
		return nil
	}

	raw := m.nebCfg.GetStringSlice("lighthouse.hosts", nil)
	addrs := make([]netip.Addr, 0, len(raw))
	for _, h := range raw {
		if addr, err := netip.ParseAddr(h); err == nil {
			addrs = append(addrs, addr)
		}
	}
	return addrs
}

// cacheLocked records a config that reached the mesh, so the next boot has
// something to fall back to when the platform is unreachable.
//
// Best-effort: an agent that is on the overlay right now should not be stopped
// because it could not write a file it only needs after a restart.
func (m *Manager) cacheLocked(yaml string) {
	if m.cacheFile == "" {
		return
	}
	// 0600: a Nebula config embeds the host's private key inline, because
	// Nebula's PKI requires it there.
	if err := utils.WriteFileAtomic(m.cacheFile, []byte(yaml), 0o600); err != nil {
		m.logger.Warn("Failed to cache Nebula config", zap.Error(err))
	}
}

func (m *Manager) readCache() (string, error) {
	if m.cacheFile == "" {
		return "", errors.New("no nebula cache file configured")
	}
	raw, err := os.ReadFile(m.cacheFile)
	if err != nil {
		return "", fmt.Errorf("read cached nebula config: %w", err)
	}
	return string(raw), nil
}

// Health is the mesh state the agent reports through cmd.health.
//
// It lives here rather than in internal/nats because this is where the facts
// are. Everything in it is read from the running Nebula instance or from the
// certificate it is using — not from the config the agent believes it applied.
type Health struct {
	Enabled bool `json:"enabled"`
	Running bool `json:"running"`

	// Source says whether this device converges on its own: a "file" agent
	// re-reads its file, but nothing rewrites the file for it. It also says what
	// ConfigRevision is: the nebula_host record's updated time for "platform",
	// the SHA-256 of the file for "file".
	Source string `json:"source,omitempty"`

	OverlayIP    string `json:"overlay_ip,omitempty"`
	Tunnels      int    `json:"tunnels"`
	LighthouseUp bool   `json:"lighthouse_up"`

	CertExpiresAt string `json:"cert_expires_at,omitempty"`

	// ConfigRevision is the source revision currently running. Comparing it with
	// what the platform holds answers "has this revocation actually landed on this
	// device?" — which is the question the whole feature exists to make answerable.
	ConfigRevision string `json:"config_revision,omitempty"`

	LastSync       string   `json:"last_sync,omitempty"`
	RolledBack     bool     `json:"rolled_back,omitempty"`
	UnsafeNetworks []string `json:"unsafe_networks,omitempty"`
	Error          string   `json:"error,omitempty"`
}

// Health reports the state of the overlay. It blocks while an apply is in flight,
// which can be minutes. The readiness prober must use HealthIfIdle.
func (m *Manager) Health() *Health {
	m.mu.Lock()
	defer m.mu.Unlock()

	return m.healthLocked()
}

// HealthIfIdle is Health for callers that must not wait, returning nil when the
// manager is mid-apply. The readiness prober uses it: a mutex does not respect a
// check's deadline, so one blocked here would hold up every other check.
func (m *Manager) HealthIfIdle() *Health {
	if !m.mu.TryLock() {
		return nil
	}
	defer m.mu.Unlock()

	return m.healthLocked()
}

func (m *Manager) healthLocked() *Health {
	h := &Health{
		Enabled:        true,
		Source:         m.source.Name(),
		ConfigRevision: m.revision,
		RolledBack:     m.rolled,
		Error:          m.lastErr,
	}

	if !m.lastSync.IsZero() {
		h.LastSync = m.lastSync.UTC().Format(time.RFC3339)
	}

	if m.control == nil {
		return h
	}
	h.Running = true
	h.Tunnels = len(m.control.ListHostmapHosts(false))

	for _, addr := range m.lighthouseTargetsLocked() {
		if m.control.GetHostInfoByVpnAddr(addr, false) != nil {
			h.LighthouseUp = true
			break
		}
	}

	// Our own address comes from the device rather than the config, and the
	// certificate comes from the address, so both describe what Nebula is
	// actually running with.
	networks := m.control.Device().Networks()
	if len(networks) == 0 {
		return h
	}
	ourAddr := networks[0].Addr()
	h.OverlayIP = ourAddr.String()

	crt := m.control.GetCertByVpnIp(ourAddr)
	if crt == nil {
		return h
	}
	h.CertExpiresAt = crt.NotAfter().UTC().Format(time.RFC3339)
	for _, n := range crt.UnsafeNetworks() {
		h.UnsafeNetworks = append(h.UnsafeNetworks, n.String())
	}

	return h
}
