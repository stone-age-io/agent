package agent

import (
	"os"
	"path/filepath"
	"runtime"

	"go.uber.org/zap"

	"github.com/stone-age-io/agent/internal/config"
	"github.com/stone-age-io/agent/internal/edge"
	"github.com/stone-age-io/agent/internal/platform"
)

// edgeEnabled reports whether this box has any edge work to do: a NATS server to
// host or KV buckets to sync.
//
// There is no `edge.enabled` key: a flag naming the role could disagree with the
// keys that turn the work on.
//
// Do not add observability here. observability.addr has a default, so every
// agent would start the edge, with a second NATS connection and checks about a
// leaf it does not have.
func edgeEnabled(cfg *config.Config) bool {
	return cfg.NATS.ServerConfig != "" || cfg.Sync.Any()
}

// edgeConfig maps the agent's YAML onto the edge package's own, smaller struct.
func edgeConfig(cfg *config.Config, hubDomain string) *edge.Config {
	return &edge.Config{
		// The edge always talks to the leaf on this box. When the agent hosts
		// that server itself, natsd checks this against the port the config
		// actually binds — getting them out of step leaves the process dialling
		// a server only it is hosting.
		LocalNatsURL: firstURL(cfg.NATS.URLs),
		ConnName:     "agent-edge-" + cfg.Code,
		CredsFile:    cfg.NATS.Auth.CredsFile,
		InboxPrefix:  cfg.NATS.InboxPrefix,

		// Where the one-shot writes nats-leaf.conf and the creds. Derived from
		// the creds file's own directory rather than being a separate key: the
		// generated conf and the creds it names (by absolute path) are written
		// side by side, and the refresh finds the conf there again.
		OutputDir: filepath.Dir(cfg.NATS.Auth.CredsFile),

		EmbeddedConfig: cfg.NATS.ServerConfig,

		TwinEnabled: cfg.Sync.Twin,
		Mirrors:     syncBuckets(cfg.Sync.Mirrors),
		Relays:      syncBuckets(cfg.Sync.Relays),

		// HubDomain is not a config key. It arrives with the leaf config from
		// the platform, which is why a fleet of gateways is told it once on the
		// Control Plane instead of per box — and it is passed in here because
		// resolving it needs the platform client, which lives in agent.New.
		HubDomain: hubDomain,
	}
}

// leafRefresher builds the job that keeps a generated nats-leaf.conf's account
// JWT current, or returns nil when there is nothing for it to do.
//
// There is no key that turns it on: it runs on a platform-managed agent where
// `agent -leaf-config` has written a conf beside nats.auth.creds_file. A
// hand-written nats-server config elsewhere is never touched.
//
// When nats.server_config is that same file (os.SameFile), this process hosts
// the leaf and reloads it in-process. Otherwise something else supervises it, and
// it gets SIGHUP via the conf's pid_file, except on Windows. The log says which,
// once, at startup.
func leafRefresher(cfg *config.Config, client *platform.Client, edgeNode *edge.Edge, logger *zap.Logger) *edge.LeafRefresher {
	if client == nil {
		return nil
	}

	credsFile := cfg.NATS.Auth.CredsFile
	confPath := edge.LeafConfPath(credsFile)
	confInfo, err := os.Stat(confPath)
	if err != nil {
		logger.Info("Leaf preload refresh inactive: no generated leaf config",
			zap.String("path", confPath))
		return nil
	}

	embedded := false
	if edgeNode != nil && cfg.NATS.ServerConfig != "" {
		hosted, err := os.Stat(cfg.NATS.ServerConfig)
		embedded = err == nil && os.SameFile(hosted, confInfo)
	}

	pidPath := edge.LeafPidPath(credsFile)
	reload := func() error { return edge.SignalLeafReload(pidPath) }
	mode := "separately supervised (SIGHUP via " + pidPath + ")"
	if embedded {
		reload = edgeNode.ReloadEmbedded
		mode = "embedded (reloaded in-process)"
	}

	interval := cfg.Platform.LeafRefreshInterval
	if interval > 0 {
		logger.Info("Leaf preload refresh watching the generated leaf config",
			zap.String("path", confPath),
			zap.String("leaf", mode),
			zap.Duration("interval", interval))
	} else {
		logger.Info("Leaf preload refresh off (platform.leaf_refresh_interval: 0); cmd.leaf_refresh still runs it",
			zap.String("path", confPath),
			zap.String("leaf", mode))
	}
	if runtime.GOOS == "windows" && !embedded {
		logger.Warn("A separately supervised leaf cannot be signalled to reload on Windows: " +
			"restart it after each refresh that rewrites the leaf config, or set nats.server_config to host it in-process. " +
			"The leaf_preload check reports when it is behind.")
	}

	return edge.NewLeafRefresher(credsFile, cfg.Platform.LeafMQTT, client, reload, logger)
}

func syncBuckets(in []config.SyncBucket) []edge.Bucket {
	if len(in) == 0 {
		return nil
	}
	out := make([]edge.Bucket, 0, len(in))
	for _, b := range in {
		out = append(out, edge.Bucket{Name: b.Bucket, Keys: b.Keys})
	}
	return out
}

func firstURL(urls []string) string {
	if len(urls) == 0 {
		return ""
	}
	return urls[0]
}
