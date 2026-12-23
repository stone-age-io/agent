package edge

// Config is what the edge subsystem needs, independent of how the agent's YAML
// is shaped. internal/agent/edge.go fills it.
type Config struct {
	// LocalNatsURL is the local leaf this agent connects to at run time.
	LocalNatsURL string

	// ConnName is the name the local connection reports in connz:
	// "agent-edge-<code>", beside the agent's own "agent-<code>".
	ConnName string

	// CredsFile is the creds filename written beside the generated conf and
	// referenced from it.
	CredsFile string

	// InboxPrefix is nats.inbox_prefix: the local connection presents the
	// same credential, so it must take its replies under the same prefix.
	// Empty keeps `_INBOX`.
	InboxPrefix string

	// OutputDir is where the one-shot writes nats-leaf.conf and the creds.
	OutputDir string

	// EmbeddedConfig is the nats-leaf.conf to host in-process. Empty means the
	// agent does not run a NATS server; something else supervises it.
	EmbeddedConfig string

	// HubDomain is the hub's JetStream domain, served by /api/me/leaf-config.
	// The twin relay addresses the hub across the leaf link with it.
	HubDomain string

	// TwinEnabled turns on the digital-twin preset: a mirror of `twin_desired`
	// down and a relay of `twin` up. Requires HubDomain.
	//
	// It is a bool rather than two entries from the caller, because this package
	// knows the preset's names and shape, and because a preset entry may create
	// its hub-side bucket where a user-declared one may not.
	TwinEnabled bool

	// Mirrors and Relays are the user-declared buckets, hub → edge and
	// edge → hub respectively. See sync.go.
	Mirrors []Bucket
	Relays  []Bucket
}

// monitorURL is the local NATS server's monitoring endpoint: the `http:` line
// buildLeafConf writes into every generated nats-leaf.conf. It is loopback and
// unauthenticated, so the edge can read its own server's state without a $SYS
// identity. A constant, so the writer and the reader cannot disagree.
const monitorURL = "http://127.0.0.1:8222"
