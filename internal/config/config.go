package config

import (
	"fmt"
	"net"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/spf13/viper"
)

// authPlatform is the auth type that sources credentials from the stone-age.io
// platform.
const authPlatform = "platform"

// Config represents the complete agent configuration
type Config struct {
	Code          string              `mapstructure:"code"`     // Agent identity token used in NATS subjects
	Location      string              `mapstructure:"location"` // Optional deployment location, carried in telemetry payloads
	SubjectPrefix string              `mapstructure:"subject_prefix"`
	Platform      PlatformConfig      `mapstructure:"platform"`
	NATS          NATSConfig          `mapstructure:"nats"`
	Nebula        NebulaConfig        `mapstructure:"nebula"`
	Sync          SyncConfig          `mapstructure:"sync"`
	Observability ObservabilityConfig `mapstructure:"observability"`
	Tasks         TasksConfig         `mapstructure:"tasks"`
	Commands      CommandsConfig      `mapstructure:"commands"`
	Logging       LoggingConfig       `mapstructure:"logging"`
}

// PlatformConfig is the agent's relationship with the stone-age.io platform:
// the URL, the identity and the session.
//
// It is top-level because three subsystems read it: the NATS credential
// lifecycle, the Nebula config source and the leaf bootstrap.
//
// There is no gateway flag. A gateway is a Thing that also runs a NATS leaf node,
// and the platform serves the leaf material to any Thing that asks.
type PlatformConfig struct {
	URL      string `mapstructure:"url"`      // Platform base URL (https:// unless allow_insecure_url)
	Identity string `mapstructure:"identity"` // The thing's login email

	// PasswordEnv names the env var holding the thing's password. Required until
	// the agent has bootstrapped; after that it holds a session token instead and
	// the password can be removed from the service environment. Without it, a
	// device whose token has lapsed needs manual re-provisioning.
	PasswordEnv string `mapstructure:"password_env"`

	// SessionFile stores the platform session token and the revisions of the
	// credential and Nebula config already on disk. Defaults to
	// platform-session.json beside nats.auth.creds_file.
	SessionFile string `mapstructure:"session_file"`

	// SyncInterval is how often the credential is refreshed. Was
	// tasks.creds_sync.interval, which put the cadence of a platform
	// conversation in the task list rather than beside the platform.
	SyncInterval time.Duration `mapstructure:"sync_interval"`

	// LeafRefreshInterval is how often a gateway checks the platform for a new
	// account JWT and, when it moved, rewrites nats-leaf.conf and reloads the
	// leaf. 0 turns the scheduled refresh off.
	//
	// THIS IS A SECURITY NUMBER. NATS user revocations travel inside the account
	// JWT, and the leaf knows only the one in its config file, so this is how
	// long a device revoked at the hub can still connect at this site. Inert on
	// an agent with no generated nats-leaf.conf beside its creds file.
	LeafRefreshInterval time.Duration `mapstructure:"leaf_refresh_interval"`

	// LeafMQTT is the host:port the generated leaf listens on for MQTT 3.1.1
	// clients, so a site's MQTT devices keep working while the WAN is down.
	// Empty, the default, writes no mqtt block.
	//
	// It is a config key and not a flag on `agent -leaf-config`, because the
	// scheduled refresh rebuilds the file without flags and would drop it.
	//
	// nats-server cannot reload an mqtt block, so a change takes effect when the
	// LEAF RESTARTS. Until then the refused reload is logged, and leaf_preload
	// reports the leaf as behind once the account JWT next moves.
	LeafMQTT string `mapstructure:"leaf_mqtt"`

	// AllowInsecureURL permits a plain http:// platform URL. Development only:
	// bootstrap sends the thing's password and receives an nkey seed, so on the
	// wire in cleartext both are readable.
	AllowInsecureURL bool `mapstructure:"allow_insecure_url"`
}

// SyncConfig syncs KV buckets between this site's JetStream domain and the hub:
//
//	mirrors  hub -> edge. The server maintains the copy; the agent only
//	         declares it. Reads serve last-known values while the link is down.
//	relays   edge -> hub. The agent copies each local change to the hub's
//	         bucket, retrying while the link is down.
//
// Off by default, because it moves data-plane traffic. Requires the platform
// block, which supplies the hub's JetStream domain.
//
// A bucket may appear in one list, never both: one bucket, one writer, one
// direction. validateSyncConfig enforces it.
type SyncConfig struct {
	// Twin is the preset: the two digital-twin buckets, with the retention the
	// console agrees on.
	Twin bool `mapstructure:"twin"`

	Mirrors []SyncBucket `mapstructure:"mirrors"`
	Relays  []SyncBucket `mapstructure:"relays"`
}

// Any reports whether anything is declared. Used by edgeEnabled(), which asks
// what a box does rather than what role it claims.
func (s SyncConfig) Any() bool {
	return s.Twin || len(s.Mirrors) > 0 || len(s.Relays) > 0
}

// SyncBucket is one declared bucket, in either direction.
//
// There is no field for a different name at the other end: the console and the
// rule engine read one bucket name for the whole organization.
type SyncBucket struct {
	Bucket string `mapstructure:"bucket"`

	// Keys optionally narrows the entry to a key pattern: `line-a.>`, not
	// `$KV.recipes.line-a.>`. Both directions spell it the same way.
	//
	// On a MIRROR this cannot be changed later. nats-server refuses any change
	// to a mirror block on an existing stream (JSStreamMirrorNotUpdatableErr),
	// so it means deleting and recreating the bucket on every site by hand.
	Keys string `mapstructure:"keys"`
}

// ObservabilityConfig serves /ready and /metrics on this box. It applies to every
// agent, not only a gateway: `cmd.health` travels over NATS, which is the link
// that breaks.
type ObservabilityConfig struct {
	// Addr is the listen address. Empty serves neither endpoint; the checks
	// still run and still log. Opening a port on an appliance should be a
	// decision, not a default, so this defaults to loopback.
	Addr string `mapstructure:"addr"`

	// MetricsToken optionally protects /metrics, accepted as Bearer or as Basic
	// with any username. Empty means open, reasonable on loopback.
	MetricsToken string `mapstructure:"metrics_token"`

	// Interval is how often the readiness checks run.
	Interval time.Duration `mapstructure:"interval"`
}

// NebulaConfig configures the embedded Nebula overlay host. Disabled by default.
// docs/nebula-design.md says why Nebula runs in-process and has only one mode.
type NebulaConfig struct {
	Enabled bool `mapstructure:"enabled"`

	// Source is where the config comes from: "platform" (the stone-age.io
	// nebula_hosts record for this agent's thing) or "file".
	//
	// Both are re-read every SyncInterval and applied the same way. The platform
	// rewrites its config for revocation, renewal and CA rotation; nothing
	// rewrites the file. "file" is for use without the platform, or before the
	// device has a thing record.
	Source string `mapstructure:"source"`

	// ConfigFile is the Nebula config to load when Source is "file".
	ConfigFile string `mapstructure:"config_file"`

	// CacheFile holds the last config known to have reached the mesh, so a device
	// that reboots while its source is unreachable or broken still comes up on
	// the overlay. Contains the host private key: written 0600. Required for
	// "platform"; optional for "file", whose config is already on disk.
	CacheFile string `mapstructure:"cache_file"`

	// SyncInterval is how often to check the source for a changed config.
	//
	// THIS IS A SECURITY NUMBER. Nebula has no CRL: a peer learns that a
	// certificate is revoked only when it re-reads its config, so this is the
	// revocation latency for this device.
	SyncInterval time.Duration `mapstructure:"sync_interval"`

	// VerifyTimeout is how long a newly applied config has to reach a lighthouse
	// before it is treated as broken and rolled back.
	VerifyTimeout time.Duration `mapstructure:"verify_timeout"`
}

// NATSConfig holds NATS connection settings
type NATSConfig struct {
	URLs []string   `mapstructure:"urls"`
	Auth AuthConfig `mapstructure:"auth"`
	TLS  TLSConfig  `mapstructure:"tls"`

	// ServerConfig hosts a nats-server inside this process, loading the config
	// file named here. Empty means the agent runs no server. It can be any
	// nats-server config, not only one the leaf bootstrap generated.
	//
	// nats.urls must name the port this config listens on; startup refuses the
	// pair if they disagree.
	ServerConfig string `mapstructure:"server_config"`

	MaxReconnects int           `mapstructure:"max_reconnects"`
	ReconnectWait time.Duration `mapstructure:"reconnect_wait"`
	DrainTimeout  time.Duration `mapstructure:"drain_timeout"`

	// InboxPrefix replaces `_INBOX` as the root of this agent's reply subjects,
	// on both its connections. Empty keeps `_INBOX`.
	//
	// It exists so a Thing's role need not grant `_INBOX.>`, which lets the
	// holder read every reply in the account. Use `_INBOX_<code>` here and grant
	// `_INBOX_<code>.>` on the Thing's NATS user. Off by default, because a
	// credential that does not grant the new prefix breaks every request.
	InboxPrefix string `mapstructure:"inbox_prefix"`
}

// AuthConfig holds NATS authentication credentials
type AuthConfig struct {
	Type      string `mapstructure:"type"`       // creds, token, userpass, platform, none
	CredsFile string `mapstructure:"creds_file"` // for creds and platform auth
	Token     string `mapstructure:"token"`      // for token auth
	Username  string `mapstructure:"username"`   // for userpass auth
	Password  string `mapstructure:"password"`   // for userpass auth
}

// TLSConfig holds TLS connection settings
type TLSConfig struct {
	Enabled            bool   `mapstructure:"enabled"`
	CertFile           string `mapstructure:"cert_file"`            // Client certificate
	KeyFile            string `mapstructure:"key_file"`             // Client private key
	CAFile             string `mapstructure:"ca_file"`              // CA certificate for server verification
	InsecureSkipVerify bool   `mapstructure:"insecure_skip_verify"` // Skip server certificate verification (NOT recommended for production)
}

// TasksConfig holds scheduled task configurations
type TasksConfig struct {
	Heartbeat     HeartbeatConfig     `mapstructure:"heartbeat"`
	SystemMetrics SystemMetricsConfig `mapstructure:"system_metrics"`
	ServiceCheck  ServiceCheckConfig  `mapstructure:"service_check"`
	Inventory     InventoryConfig     `mapstructure:"inventory"`
}

// HeartbeatConfig configures the heartbeat task
type HeartbeatConfig struct {
	Enabled  bool          `mapstructure:"enabled"`
	Interval time.Duration `mapstructure:"interval"`
}

// SystemMetricsConfig configures metrics collection.
type SystemMetricsConfig struct {
	Enabled  bool          `mapstructure:"enabled"`
	Interval time.Duration `mapstructure:"interval"`
}

// ServiceCheckConfig configures service status monitoring
type ServiceCheckConfig struct {
	Enabled  bool          `mapstructure:"enabled"`
	Interval time.Duration `mapstructure:"interval"`
	Services []string      `mapstructure:"services"`
}

// InventoryConfig configures system inventory reporting
type InventoryConfig struct {
	Enabled  bool          `mapstructure:"enabled"`
	Interval time.Duration `mapstructure:"interval"`
}

// CommandsConfig holds command execution settings
type CommandsConfig struct {
	ScriptsDirectory string        `mapstructure:"scripts_directory"` // Directory containing allowed PowerShell scripts
	AllowedServices  []string      `mapstructure:"allowed_services"`
	AllowedCommands  []string      `mapstructure:"allowed_commands"`
	AllowedLogPaths  []string      `mapstructure:"allowed_log_paths"`
	Timeout          time.Duration `mapstructure:"timeout"` // Command execution timeout
}

// LoggingConfig holds logging settings
type LoggingConfig struct {
	Level      string `mapstructure:"level"`
	File       string `mapstructure:"file"`
	MaxSizeMB  int    `mapstructure:"max_size_mb"`
	MaxBackups int    `mapstructure:"max_backups"`
}

// Load reads and parses the configuration file
func Load(configPath string) (*Config, error) {
	v := viper.New()

	// Set config file path
	v.SetConfigFile(configPath)

	// Set defaults
	setDefaults(v)

	// Read config file
	if err := v.ReadInConfig(); err != nil {
		return nil, fmt.Errorf("failed to read config: %w", err)
	}

	// Refused by name: "code is required" would not say what to change.
	if v.IsSet("device_id") {
		return nil, fmt.Errorf("device_id is no longer read: rename it to code")
	}

	// Unmarshal into struct
	var cfg Config
	if err := v.Unmarshal(&cfg); err != nil {
		return nil, fmt.Errorf("failed to unmarshal config: %w", err)
	}

	// Fill in defaults that can only be derived from other config values
	applyDerivedDefaults(&cfg)

	// Validate configuration
	if err := validate(&cfg); err != nil {
		return nil, fmt.Errorf("invalid config: %w", err)
	}

	return &cfg, nil
}

// setDefaults sets sensible default values
func setDefaults(v *viper.Viper) {
	// Get platform-specific defaults
	defaults := GetPlatformDefaults()

	// Subject prefix default
	v.SetDefault("subject_prefix", "agents")

	// NATS defaults
	v.SetDefault("nats.max_reconnects", -1) // infinite
	v.SetDefault("nats.reconnect_wait", "2s")
	v.SetDefault("nats.drain_timeout", "30s")

	// TLS defaults
	v.SetDefault("nats.tls.enabled", false)
	v.SetDefault("nats.tls.insecure_skip_verify", false)

	// Task defaults
	v.SetDefault("tasks.heartbeat.enabled", true)
	v.SetDefault("tasks.heartbeat.interval", "1m")
	v.SetDefault("tasks.system_metrics.enabled", true)
	v.SetDefault("tasks.system_metrics.interval", "5m")
	v.SetDefault("tasks.service_check.enabled", true)
	v.SetDefault("tasks.service_check.interval", "1m")
	v.SetDefault("tasks.inventory.enabled", true)
	v.SetDefault("tasks.inventory.interval", "24h")
	v.SetDefault("platform.sync_interval", "24h")
	v.SetDefault("platform.leaf_refresh_interval", "5m")
	v.SetDefault("platform.leaf_mqtt", "")

	// Nebula defaults. Off unless asked for; the paths sit beside the other
	// platform-managed secrets.
	// Off unless asked for. Each is one capability, not a role.
	v.SetDefault("nats.server_config", "")
	v.SetDefault("sync.twin", false)
	// 10063, not 9100: 9100 is node_exporter's, so on a box running both, one
	// failed to bind. 9100-9999 is fully allocated in Prometheus's port list;
	// 10063 was its next free entry.
	v.SetDefault("observability.addr", "127.0.0.1:10063")
	v.SetDefault("observability.metrics_token", "")
	v.SetDefault("observability.interval", "15s")

	v.SetDefault("nebula.enabled", false)
	v.SetDefault("nebula.source", "platform")
	v.SetDefault("nebula.cache_file", defaults.NebulaCacheFile)
	v.SetDefault("nebula.sync_interval", "10m")
	v.SetDefault("nebula.verify_timeout", "30s")

	// No scripts unless a directory is named. Scripts are opt-in like every
	// other way to run something on the box; a default path that had to exist
	// made every config without a commands block refuse to start.
	v.SetDefault("commands.timeout", "30s")
	v.SetDefault("commands.scripts_directory", "")

	// Logging defaults with platform-specific log file path
	v.SetDefault("logging.level", "info")
	v.SetDefault("logging.file", defaults.LogFile)
	v.SetDefault("logging.max_size_mb", 100)
	v.SetDefault("logging.max_backups", 3)
}

// applyDerivedDefaults fills in values that can only be computed from other
// config values, so validate() and the rest of the agent see one settled shape.
func applyDerivedDefaults(cfg *Config) {
	// The platform session lives next to the credential it belongs to
	if cfg.NATS.Auth.Type == authPlatform && cfg.Platform.SessionFile == "" && cfg.NATS.Auth.CredsFile != "" {
		cfg.Platform.SessionFile = filepath.Join(
			filepath.Dir(cfg.NATS.Auth.CredsFile), "platform-session.json")
	}

	// A service check with nothing to check is off. It is enabled by default,
	// and refusing to start until somebody listed a service (or wrote
	// enabled: false) made every minimal config fail. Settling it here keeps
	// the scheduler and cmd.health's task list in agreement.
	if len(cfg.Tasks.ServiceCheck.Services) == 0 {
		cfg.Tasks.ServiceCheck.Enabled = false
	}
}

// validate checks that required fields are present and valid
func validate(cfg *Config) error {
	// Validate code is present
	if cfg.Code == "" {
		return fmt.Errorf("code is required")
	}

	// Validate code format (alphanumeric, dash, underscore only)
	// This ensures compatibility with NATS subject names
	validToken := regexp.MustCompile(`^[a-zA-Z0-9_-]+$`)
	if !validToken.MatchString(cfg.Code) {
		return fmt.Errorf("code must contain only alphanumeric characters, dashes, and underscores (got: %s)", cfg.Code)
	}

	// Validate location format if set. Location is optional and only carried in
	// telemetry payloads today, but it is validated as a single NATS subject
	// token so it could be promoted into subjects without a breaking change.
	if cfg.Location != "" && !validToken.MatchString(cfg.Location) {
		return fmt.Errorf("location must contain only alphanumeric characters, dashes, and underscores (got: %s)", cfg.Location)
	}

	// Validate subject_prefix format
	// Allows hierarchical prefixes like "region.dev.agents" or simple prefixes like "agents"
	if cfg.SubjectPrefix == "" {
		return fmt.Errorf("subject_prefix is required (should default to 'agents')")
	}
	if len(cfg.SubjectPrefix) > 50 {
		return fmt.Errorf("subject_prefix must not exceed 50 characters (got: %d)", len(cfg.SubjectPrefix))
	}
	if err := validateSubjectPrefix(cfg.SubjectPrefix); err != nil {
		return fmt.Errorf("invalid subject_prefix: %w", err)
	}

	// Validate the inbox prefix: plain tokens, as subject_prefix. nats.go
	// refuses wildcards itself, but only when it connects.
	if cfg.NATS.InboxPrefix != "" {
		if err := validateSubjectPrefix(cfg.NATS.InboxPrefix); err != nil {
			return fmt.Errorf("invalid nats.inbox_prefix: %w", err)
		}
	}

	// Validate NATS URLs
	if len(cfg.NATS.URLs) == 0 {
		return fmt.Errorf("at least one NATS URL is required")
	}

	// Validate NATS auth
	switch cfg.NATS.Auth.Type {
	case "creds":
		if cfg.NATS.Auth.CredsFile == "" {
			return fmt.Errorf("creds_file is required for creds auth type")
		}
		// Verify credentials file exists
		if _, err := os.Stat(cfg.NATS.Auth.CredsFile); err != nil {
			return fmt.Errorf("credentials file not found: %s (%w)", cfg.NATS.Auth.CredsFile, err)
		}
	case "platform":
		if cfg.NATS.Auth.CredsFile == "" {
			return fmt.Errorf("creds_file is required for platform auth type (path where .creds will be written)")
		}
		sa := cfg.Platform
		if sa.URL == "" {
			return fmt.Errorf("platform.url is required for platform auth type")
		}
		if sa.Identity == "" {
			return fmt.Errorf("platform.identity is required for platform auth type")
		}
		// The bootstrap POSTs the thing's password and receives an nkey seed, so
		// plain http is a development-only choice and has to be asked for
		if !sa.AllowInsecureURL && !strings.HasPrefix(strings.ToLower(sa.URL), "https://") {
			return fmt.Errorf("platform.url must be https:// (got: %s) - set platform.allow_insecure_url: true to override for development", sa.URL)
		}
		// The password is only needed while the agent has nothing to work from.
		// Once it holds a credential or a session token it can authenticate
		// without one, so requiring it forever would force every deployment to
		// keep the stronger secret on the device.
		if sa.PasswordEnv == "" {
			_, credsErr := os.Stat(cfg.NATS.Auth.CredsFile)
			_, sessionErr := os.Stat(sa.SessionFile)
			if credsErr != nil && sessionErr != nil {
				return fmt.Errorf("platform.password_env is required until the agent has bootstrapped (no credentials at %s and no platform session at %s)",
					cfg.NATS.Auth.CredsFile, sa.SessionFile)
			}
		}
		// .creds file may not exist yet — bootstrap will create it
	case "token":
		if cfg.NATS.Auth.Token == "" {
			return fmt.Errorf("token is required for token auth type")
		}
	case "userpass":
		if cfg.NATS.Auth.Username == "" || cfg.NATS.Auth.Password == "" {
			return fmt.Errorf("username and password are required for userpass auth type")
		}
	case "none":
		// No validation needed
	default:
		return fmt.Errorf("invalid auth type: %s (must be creds, token, userpass, platform, or none)", cfg.NATS.Auth.Type)
	}

	// Validate TLS configuration
	if cfg.NATS.TLS.Enabled {
		// If client certificate is provided, key must also be provided
		if cfg.NATS.TLS.CertFile != "" && cfg.NATS.TLS.KeyFile == "" {
			return fmt.Errorf("tls.key_file is required when tls.cert_file is specified")
		}
		if cfg.NATS.TLS.KeyFile != "" && cfg.NATS.TLS.CertFile == "" {
			return fmt.Errorf("tls.cert_file is required when tls.key_file is specified")
		}

		// Verify TLS files exist if specified
		if cfg.NATS.TLS.CertFile != "" {
			if _, err := os.Stat(cfg.NATS.TLS.CertFile); err != nil {
				return fmt.Errorf("TLS certificate file not found: %s (%w)", cfg.NATS.TLS.CertFile, err)
			}
		}
		if cfg.NATS.TLS.KeyFile != "" {
			if _, err := os.Stat(cfg.NATS.TLS.KeyFile); err != nil {
				return fmt.Errorf("TLS key file not found: %s (%w)", cfg.NATS.TLS.KeyFile, err)
			}
		}
		if cfg.NATS.TLS.CAFile != "" {
			if _, err := os.Stat(cfg.NATS.TLS.CAFile); err != nil {
				return fmt.Errorf("TLS CA file not found: %s (%w)", cfg.NATS.TLS.CAFile, err)
			}
		}

		// Note: InsecureSkipVerify is allowed for development/testing.
		// A warning is logged during NATS connection setup in nats/client.go.
	}

	// Validate scripts directory if specified
	if cfg.Commands.ScriptsDirectory != "" {
		// Verify directory exists
		info, err := os.Stat(cfg.Commands.ScriptsDirectory)
		if err != nil {
			return fmt.Errorf("scripts directory not found: %s (%w)", cfg.Commands.ScriptsDirectory, err)
		}
		if !info.IsDir() {
			return fmt.Errorf("scripts_directory must be a directory, not a file: %s", cfg.Commands.ScriptsDirectory)
		}
	}

	// Validate task intervals are sensible
	if cfg.Tasks.Heartbeat.Enabled && cfg.Tasks.Heartbeat.Interval < 10*time.Second {
		return fmt.Errorf("heartbeat interval must be at least 10 seconds (got: %v)", cfg.Tasks.Heartbeat.Interval)
	}

	if cfg.Tasks.SystemMetrics.Enabled && cfg.Tasks.SystemMetrics.Interval < 30*time.Second {
		return fmt.Errorf("system_metrics interval must be at least 30 seconds (got: %v)", cfg.Tasks.SystemMetrics.Interval)
	}

	// Validate the platform sync interval. Only platform auth uses it. A
	// non-zero interval is the switch; there is no separate enabled flag.
	if cfg.NATS.Auth.Type == authPlatform && cfg.Platform.SyncInterval > 0 {
		if cfg.Platform.SyncInterval < time.Hour {
			return fmt.Errorf("platform.sync_interval must be at least 1 hour (got: %v)", cfg.Platform.SyncInterval)
		}
		// Each sync renews the platform session token, whose TTL is set by the
		// platform (7 days on the things collection today). Syncing has to stay
		// well inside that window or a couple of missed runs cost the agent its
		// password-free path.
		if cfg.Platform.SyncInterval > 72*time.Hour {
			return fmt.Errorf("platform.sync_interval must not exceed 72 hours (got: %v) - it renews the platform session token before it expires", cfg.Platform.SyncInterval)
		}
	}

	if err := validateLeafRefresh(cfg); err != nil {
		return err
	}

	if err := validateLeafMQTT(cfg); err != nil {
		return err
	}

	if err := validateNebula(cfg); err != nil {
		return err
	}

	if err := validateSyncConfig(cfg); err != nil {
		return err
	}

	// Validate heartbeat is more frequent than metrics (best practice)
	// Heartbeat should be MORE frequent, meaning a SMALLER interval duration
	if cfg.Tasks.Heartbeat.Enabled && cfg.Tasks.SystemMetrics.Enabled {
		if cfg.Tasks.Heartbeat.Interval > cfg.Tasks.SystemMetrics.Interval {
			return fmt.Errorf("heartbeat interval (%v) should be less than or equal to metrics interval (%v) - heartbeat should be more frequent",
				cfg.Tasks.Heartbeat.Interval, cfg.Tasks.SystemMetrics.Interval)
		}
	}

	// Validate command timeout
	if cfg.Commands.Timeout < 5*time.Second {
		return fmt.Errorf("command timeout must be at least 5 seconds (got: %v)", cfg.Commands.Timeout)
	}
	if cfg.Commands.Timeout > 5*time.Minute {
		return fmt.Errorf("command timeout must not exceed 5 minutes (got: %v)", cfg.Commands.Timeout)
	}

	// Validate log level
	validLevels := map[string]bool{
		"debug": true,
		"info":  true,
		"warn":  true,
		"error": true,
	}
	if !validLevels[cfg.Logging.Level] {
		return fmt.Errorf("invalid log level: %s (must be debug, info, warn, or error)", cfg.Logging.Level)
	}

	// Validate log rotation settings
	if cfg.Logging.MaxSizeMB < 1 || cfg.Logging.MaxSizeMB > 1000 {
		return fmt.Errorf("log max_size_mb must be between 1 and 1000 (got: %d)", cfg.Logging.MaxSizeMB)
	}
	if cfg.Logging.MaxBackups < 0 || cfg.Logging.MaxBackups > 100 {
		return fmt.Errorf("log max_backups must be between 0 and 100 (got: %d)", cfg.Logging.MaxBackups)
	}

	return nil
}

// validateSubjectPrefix validates a NATS subject prefix
// Allows hierarchical prefixes like "region.dev.agents" where each token
// contains only alphanumeric characters, dashes, and underscores
func validateSubjectPrefix(prefix string) error {
	// Check for leading or trailing dots
	if len(prefix) > 0 && (prefix[0] == '.' || prefix[len(prefix)-1] == '.') {
		return fmt.Errorf("cannot start or end with a dot (got: %s)", prefix)
	}

	// Split into tokens by dots
	tokens := regexp.MustCompile(`\.`).Split(prefix, -1)

	// Validate each token
	validToken := regexp.MustCompile(`^[a-zA-Z0-9_-]+$`)
	for i, token := range tokens {
		if token == "" {
			return fmt.Errorf("empty token at position %d (consecutive dots not allowed)", i)
		}
		if !validToken.MatchString(token) {
			return fmt.Errorf("token '%s' contains invalid characters (only alphanumeric, dash, and underscore allowed)", token)
		}
	}

	return nil
}

// validateLeafRefresh checks platform.leaf_refresh_interval. It is inert, and so
// unchecked, without platform auth.
//
// 0 is the off switch, and a negative value is refused. Below 30 seconds hammers
// the platform for a JWT that rarely changes. Above an hour is too long: this
// interval is how long a device revoked at the hub can still connect at this
// site's leaf.
func validateLeafRefresh(cfg *Config) error {
	if cfg.NATS.Auth.Type != authPlatform {
		return nil
	}
	interval := cfg.Platform.LeafRefreshInterval
	switch {
	case interval == 0:
		return nil
	case interval < 0:
		return fmt.Errorf("platform.leaf_refresh_interval must not be negative (got: %v) - use 0 to turn the refresh off", interval)
	case interval < 30*time.Second:
		return fmt.Errorf("platform.leaf_refresh_interval must be 0 (off) or at least 30 seconds (got: %v)", interval)
	case interval > time.Hour:
		return fmt.Errorf("platform.leaf_refresh_interval must not exceed 1 hour (got: %v) - it is how long a device revoked at the hub can still connect at this site's leaf, because the leaf learns of revocations only from the account JWT preloaded into its config", interval)
	}
	return nil
}

// validateLeafMQTT checks platform.leaf_mqtt, which goes into the generated
// nats-leaf.conf verbatim. A bad value would otherwise fail at the leaf, as a
// server that will not start or a reload it refuses, far from the key that
// caused it. Like leaf_refresh_interval it is inert, and unchecked, without
// platform auth.
func validateLeafMQTT(cfg *Config) error {
	addr := cfg.Platform.LeafMQTT
	if cfg.NATS.Auth.Type != authPlatform || addr == "" {
		return nil
	}
	_, port, err := net.SplitHostPort(addr)
	if err != nil {
		return fmt.Errorf("platform.leaf_mqtt must be host:port, such as 0.0.0.0:1883 (got: %q)", addr)
	}
	if n, err := strconv.Atoi(port); err != nil || n < 1 || n > 65535 {
		return fmt.Errorf("platform.leaf_mqtt port must be 1-65535 (got: %q)", addr)
	}
	return nil
}

// validateNebula checks the embedded overlay's settings. All of it is skipped
// when the feature is off, so an agent that never touches the nebula block can
// never be refused on account of it.
func validateNebula(cfg *Config) error {
	if !cfg.Nebula.Enabled {
		return nil
	}

	switch cfg.Nebula.Source {
	case "platform":
		// Reading a Nebula config from the platform means signing in as the
		// same thing as the NATS credential does. Refused here rather than at
		// the first sync, with an empty URL.
		if cfg.NATS.Auth.Type != authPlatform {
			return fmt.Errorf("nebula.source is \"platform\" but nats.auth.type is %q: reading a Nebula config from the platform authenticates as the same thing as the NATS credential, so it requires stone-age auth (use nebula.source: \"file\" otherwise)", cfg.NATS.Auth.Type)
		}
		if cfg.Nebula.CacheFile == "" {
			return fmt.Errorf("nebula.cache_file must not be empty")
		}
	case "file":
		if cfg.Nebula.ConfigFile == "" {
			return fmt.Errorf("nebula.config_file is required when nebula.source is \"file\"")
		}
	default:
		return fmt.Errorf("nebula.source must be \"platform\" or \"file\" (got: %q)", cfg.Nebula.Source)
	}

	// Both sources are synced on this interval, and gocron refuses a job without
	// one. Unchecked, a file source with "0" passed here and stopped the agent at
	// scheduler startup instead.
	if cfg.Nebula.SyncInterval <= 0 {
		return fmt.Errorf("nebula.sync_interval must be greater than 0 (got: %v)", cfg.Nebula.SyncInterval)
	}

	// The sync interval is the revocation latency for this device: a blocklisted
	// certificate is only refused once the peer re-reads its config. An hour is
	// already a long time to keep honouring a revoked certificate, and anything
	// below a minute is hammering the platform for a file that rarely changes.
	if cfg.Nebula.Source == "platform" {
		if cfg.Nebula.SyncInterval < time.Minute {
			return fmt.Errorf("nebula.sync_interval must be at least 1 minute (got: %v)", cfg.Nebula.SyncInterval)
		}
		if cfg.Nebula.SyncInterval > time.Hour {
			return fmt.Errorf("nebula.sync_interval must not exceed 1 hour (got: %v) - it is how long this device keeps honouring a revoked certificate, because Nebula revokes through each peer's pki.blocklist and has no CRL", cfg.Nebula.SyncInterval)
		}
	}

	if cfg.Nebula.VerifyTimeout < 5*time.Second {
		return fmt.Errorf("nebula.verify_timeout must be at least 5 seconds (got: %v)", cfg.Nebula.VerifyTimeout)
	}
	if cfg.Nebula.VerifyTimeout > 5*time.Minute {
		return fmt.Errorf("nebula.verify_timeout must not exceed 5 minutes (got: %v)", cfg.Nebula.VerifyTimeout)
	}

	return nil
}

// PresetBuckets are the bucket names sync.twin expands to.
//
// Duplicated from internal/edge, which this package cannot import (edge ->
// platform -> config). TestPresetBucketNamesMatchConfig asserts the two agree.
var PresetBuckets = []string{"twin", "twin_desired"}

// validateSyncConfig checks the edge sync declarations.
//
// The important check is the last. A bucket in both lists has two writers, and
// that does not pick a loser, it oscillates: two values swap across the link and
// swap back, measured at ~170,000 writes to one key in 300 ms.
func validateSyncConfig(cfg *Config) error {
	if !cfg.Sync.Any() {
		return nil
	}

	// The hub's JetStream domain arrives with the leaf config from the platform
	// and is reachable no other way, so without platform auth there is nothing to
	// address the hub with. Saying so here beats disabling itself at startup.
	if cfg.NATS.Auth.Type != authPlatform {
		return fmt.Errorf("sync is enabled but nats.auth.type is %q: the hub's JetStream domain arrives with the leaf config from the platform, so edge sync requires platform auth", cfg.NATS.Auth.Type)
	}

	seen := make(map[string]string, len(cfg.Sync.Mirrors)+len(cfg.Sync.Relays)+len(PresetBuckets))
	if cfg.Sync.Twin {
		for _, name := range PresetBuckets {
			seen[name] = "the sync.twin preset"
		}
	}

	for _, list := range []struct {
		where   string
		buckets []SyncBucket
	}{
		{"sync.mirrors", cfg.Sync.Mirrors},
		{"sync.relays", cfg.Sync.Relays},
	} {
		for i, b := range list.buckets {
			if err := validateBucketName(b.Bucket, list.where, i); err != nil {
				return err
			}
			if err := validateKeyPattern(b.Keys, list.where, b.Bucket); err != nil {
				return err
			}
			if prev, dup := seen[b.Bucket]; dup {
				return fmt.Errorf("bucket %q is declared by both %s and %s: a bucket synced in both directions has two writers, which oscillates rather than converging - each bucket belongs to exactly one list",
					b.Bucket, prev, list.where)
			}
			seen[b.Bucket] = list.where
		}
	}

	return nil
}

// validateBucketName applies the same rule nats.go does for a KV bucket.
func validateBucketName(name, where string, i int) error {
	if name == "" {
		return fmt.Errorf("%s[%d]: bucket is required", where, i)
	}
	if !regexp.MustCompile(`^[a-zA-Z0-9_-]+$`).MatchString(name) {
		return fmt.Errorf("%s[%d]: bucket %q must contain only alphanumeric characters, dashes, and underscores", where, i, name)
	}
	return nil
}

// validateKeyPattern checks a KV key filter. It is a key pattern, not a subject:
// the agent adds `$KV.<bucket>.` itself where it needs it, so one written here
// would be doubled and match nothing.
func validateKeyPattern(keys, where, bucket string) error {
	if keys == "" {
		return nil // no filter: the whole bucket
	}
	if strings.HasPrefix(keys, "$KV.") {
		return fmt.Errorf("%s: keys for bucket %q is a key pattern, not a subject - write %q, not %q",
			where, bucket, strings.TrimPrefix(strings.TrimPrefix(keys, "$KV."), bucket+"."), keys)
	}

	tokens := strings.Split(keys, ".")
	for i, tok := range tokens {
		switch {
		case tok == "":
			return fmt.Errorf("%s: keys %q for bucket %q has an empty token at position %d", where, keys, bucket, i)
		case tok == ">" && i != len(tokens)-1:
			return fmt.Errorf("%s: keys %q for bucket %q uses %q before the end; it matches the rest of a key and can only be last", where, keys, bucket, ">")
		case tok == ">" || tok == "*":
			// wildcards, fine
		case !regexp.MustCompile(`^[a-zA-Z0-9_=-]+$`).MatchString(tok):
			return fmt.Errorf("%s: keys %q for bucket %q has an invalid token %q", where, keys, bucket, tok)
		}
	}
	return nil
}
