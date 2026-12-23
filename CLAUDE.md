# CLAUDE.md - Agent Project Guide

A NATS-native management and observability agent for Windows, Linux and FreeBSD.
Telemetry goes out on JetStream; commands come in on core NATS. Target: under
50 MB RAM and 1% CPU.

This file holds the rules that are easy to break by accident. The reasons and
the detail are in `docs/` and in the comments beside the code.

| For | Read |
|---|---|
| Message flows, security model, `cmd.health`, discovery | `docs/architecture.md` |
| Platform auth, rotation, device-held keys | `docs/credentials.md` |
| Leaf nodes, KV sync, readiness and metrics | `docs/leaf-node.md` |
| Why KV sync is built this way | `docs/edge-sync-design.md` |
| Nebula, and why it is built this way | `docs/nebula.md`, `docs/nebula-design.md` |
| Every config key, its default and its range | `configs/linux/config.yaml.example` |
| What changed and why | `CHANGELOG.md` |

## Build and test

```bash
make build                      # this platform
make build-all VERSION=0.1.0    # every platform
make test                       # -race and coverage; needs cgo
make lint
make fmt
go test -v -run TestName ./internal/tasks/...
```

- Without cgo, use `go test ./...`. CI runs the race detector.
- `internal/nebula/overlay_test.go` runs real Nebula hosts and is left out of
  race builds, because Nebula's disabled TUN has a race of its own. CI and
  `make test` run that package a second time without `-race`.
- Tests stand up a real nats-server rather than a mock.
- Platform tests are `*_windows_test.go`, `*_linux_test.go` and
  `*_unix_test.go`, each with a `//go:build` line. Go does not know `unix` as a
  filename suffix, so that one depends on its tag.
- **`go.mod`'s `go` line is the exact toolchain every release is built with.**
  Keep it on the latest patch of its minor version; `govulncheck` in CI fails
  when it falls behind. Nebula sets the floor.
- Pin `slackhq/nebula` to the version `pb-nebula` uses, so the library that
  writes the configs and the one that reads them agree.

## Layout

```
cmd/agent/            entry point, service management, `-leaf-config`
internal/agent/       orchestration; observe.go = checks any agent can answer;
                      edge.go = edgeEnabled() and the YAML -> edge.Config mapping
internal/config/      config structs, defaults, validation
internal/platform/    platform session, NATS credential, device keys, Nebula
                      source, leaf config
internal/nats/        connection and command handlers
internal/scheduler/   gocron jobs
internal/tasks/       metrics, services, inventory, logs, exec
internal/edge/        leaf-node duties: conf generator, preload refresh, KV sync
internal/nebula/      embedded overlay host
internal/natsd/       embedded nats-server
internal/health/      readiness check registry and prober
internal/metrics/     Prometheus exposition
internal/observe/     the /ready and /metrics listener
```

`health`, `metrics` and `natsd` are copied from the platform repo on purpose. Do
not extract a shared module. If the copies must agree on something, write a test
on each side.

## What listens

Do not write "no listening ports"; it is not true. Nothing can *instruct* the
agent except over its own NATS connection, which it dials outbound. But
`observability.addr` defaults to `127.0.0.1:10063`, so every agent serves
`/ready` and `/metrics`, and `nats.server_config` hosts a nats-server that local
devices connect to. Keep the port out of 9100-9999, which Prometheus exporters
use.

## Rules

### Process
- Stop signals belong to the service library, which calls `program.Stop`. `Run`
  must not listen for them. `Shutdown` runs once however many callers arrive.
- An unreachable bus, platform or lighthouse must not stop the agent from
  starting. Configuration errors must.
- `agent` takes flags, not subcommands. `-leaf-config` is a separate one-shot
  because a separately supervised nats-server needs its file before it starts.

### Config
- **A config with only `code`, `nats.urls` and `nats.auth` must start**
  (`TestLoadMinimalConfig`). A default that needs a list or a directory turns
  itself off instead.
- `configs/<os>/config.yaml.example` are three copies of one file that may
  differ only inside double-quoted strings (`TestExampleConfigsAgree`). Edit all
  three. Allowlists ship empty.
- `platform:` is top-level, because the NATS credential, the Nebula source and
  the leaf bootstrap all read it.
- `nebula.sync_interval` and `platform.leaf_refresh_interval` are revocation
  latencies, so they are bounded above as well as below.

### Platform credentials
- The agent is a Thing and signs in as itself. A gateway is a Thing too; there
  is no gateway record or flag.
- **Never log a response body from the platform.** The credential read returns
  an nkey seed. Non-2xx bodies are error documents and may go in errors.
- Probe `?fields=updated` first, and read the credential or the Nebula config
  only when it moved. PocketBase does not apply `fields` to auth responses, so
  never expand on a token refresh.
- Every session-file writer is a read-modify-write under `Client.mu`. Exported
  methods lock and call a `...Locked` variant; Go mutexes are not reentrant.
- Device-held keys: if the platform has no key for me, make a new one. Never
  send again a key the platform dropped. A key that is not mine stops the agent
  (`ErrForeignKey`). `credsFor` is the one place that builds `.creds` content.
- Secrets are written 0600 through `utils.WriteFileAtomic`, with no exceptions.
  A Nebula config embeds the host's private key: treat it as key material.

### NATS client
- **The async error callback gets a nil subscription for the errors that matter
  most**, on a goroutine with no `recover`. Guard it.
- A connection nats.go abandons closes `Lost()`, and the agent exits for a
  restart. That is how a revoked credential heals; keep it.
- Heartbeats are core NATS, not JetStream. The stream binds
  `{prefix}.*.telemetry.>`, never `{prefix}.>`, so heartbeats stay out of it.

### Commands
- **The caller's string never reaches a shell.** A script is requested by bare
  filename and started as a file; an allowlisted command runs the operator's
  allowlist entry, not the request. The gate is one copy in
  `internal/tasks/exec.go`. Do not split it per platform.
- A log path must equal a `filepath.Glob` match of an allowed pattern. That is
  the whole check; do not add a denylist. Its tests need real files.
- Every reply whose status is `error` goes through `h.fail` or `h.respondError`,
  never `h.reply`, or micro does not count it. `400` when the request was
  refused, `500` when the work failed.
- `cmd.nebula` answers before it acts, because the reply may travel over the
  tunnel it is about to interrupt. It is the only command that does. A goroutine
  a handler starts needs its own `recover()`.
- micro does not recover handler panics; keep `handleWithRecovery`. The queue
  group stays off.
- Discovery (`$SRV`) is not a health check: a stuck handler still answers PING.

### Scheduler and metrics
- No job overlaps itself (`TestJobsDoNotOverlapThemselves`).
- System metrics come from gopsutil only. Do not bring back an exporter-scraping
  mode, or an interface for one implementation.

### Readiness
- **One registry decides what is wrong.** `/ready`, `/metrics` and `cmd.health`
  all report it. To add a fact to `cmd.health`, register a check; do not add a
  block.
- The registry belongs to the agent, not the edge. Do not put
  `observability.addr` in `edgeEnabled()`: it has a default, so every agent
  would start the edge.
- A check must never dial off the box. `hub_uplink` and `leaf_preload` read the
  leaf's loopback monitoring port and skip when they cannot.
- `prober.Start` runs synchronously, before command subscriptions exist, so
  `cmd.health` always has a report.
- A site cut off from the hub warns; it does not fail. Its devices still work.
- Omit, never zero: a value that was not read is left out.

### Nebula
- Apply is a ladder of outcomes: reload, then restart, then roll back. Do not
  keep a table of which keys hot-reload; Nebula knows.
- **Never stop the last config there is because a lighthouse did not answer.**
  Nebula retries by itself. Only a config with a different one to fall back to
  is verified; a rollback, a restart and a boot on the cache are not.
- `internal/nebula` has no HTTP. Fetching is a `Source`.
- The readiness prober must use `HealthIfIdle`, not `Health`.

### Leaf node
- There is no `edge.enabled` key. `edgeEnabled()` is
  `nats.server_config != "" || sync.Any()`.
- The JetStream domain and `server_name` are both the Thing's code. The console
  matches on it.
- **`TestBuildLeafConfIsAcceptedByNATSServer` runs the generated conf through
  nats-server itself. Keep it, and do not replace it with string checks.** Each
  remote needs an `account`, and `resolver_preload` needs the `$SYS` account JWT
  as well as the org's.
- `leafConf()` is the only builder of `nats-leaf.conf`, because the refresh
  compares its output with the disk byte for byte. Every path in it is absolute.
  Every caller passes `leaf_mqtt`.
- The preload refresh writes the conf only, never the creds. It asks
  `AccountJWT()` first, because the full leaf config carries a credential.
- nats-server refuses to reload a changed operator, `store_dir` or `mqtt` block.
  Those need a leaf restart.

### KV sync
- **One writer per bucket, one direction per bucket.** A bucket written from
  both ends oscillates without end. `validateSyncConfig` refuses it; do not
  weaken that check.
- Down is a JetStream mirror; up is the agent's relay. Do not make up a
  JetStream source: all sites would share one list on the hub's stream, and that
  list has no safe writer.
- `hubBucket()` alone decides whether a hub bucket may be created, and both
  directions go through it. Only the twin preset may create one. JetStream
  accepts a mirror of a hub bucket that does not exist and reports it healthy.
- An existing bucket is left as it is, never repaired or reconfigured. A
  mirror's filter cannot be changed later.
- `wireDown` must skip entries that are up; a second `startRelay` doubles the
  hub's write rate, silently.
- The relay's `pending` and `inflight` belong to the pump goroutine alone. Do
  not add a lock or a publish callback. Keep `relayAckTimeout` set, or an
  unanswered write is never retried.
- The relay upserts and never reconciles, so one site cannot purge another's
  keys. Deletes are relayed explicitly.
- `bucketConfig()` must match `TWIN_BUCKET_CONFIG` in the platform's
  `ui/src/utils/twin.ts`. Nothing enforces it.

## Subjects

`{prefix}.{code}.` followed by:

| Suffix | Kind | Notes |
|---|---|---|
| `heartbeat` | core NATS | `{code, location, ts}` only |
| `telemetry.system`, `.service`, `.inventory` | JetStream | all carry `code`, `location`, `ts` |
| `cmd.ping`, `.service`, `.logs`, `.exec`, `.health` | request/reply | |
| `cmd.rotate_creds` | request/reply | platform auth only |
| `cmd.nebula` | request/reply | `sync` or `restart`; overlay enabled only |
| `cmd.leaf_refresh` | request/reply | generated `nats-leaf.conf` only |

- Every command is registered on every agent, and answers with an error where it
  does not apply.
- Commands are endpoints of one micro service named `stone-agent` on every
  agent, so one `$SRV.PING.stone-agent` finds the fleet.
- Timestamps are `ts`, RFC3339 UTC.
- `hostname` goes in inventory, `cmd.health` and the `$SRV` metadata, and
  nowhere else.

## Platforms

Build tags: `windows`, `linux`, `freebsd`, and `!windows && !linux && !freebsd`
for stubs. Allowlisted commands run through PowerShell, `/bin/bash` and
`/bin/sh` (FreeBSD's base has no bash). Services go through the SCM, systemd and
rc.d. Inventory uses native APIs, not WMI; FreeBSD's runs `sysctl` and `mount`.

## Common tasks

**A scheduled task:** config struct, `setDefaults()` and `validate()` in
`internal/config/config.go`; the task in `internal/tasks/`; the job in
`scheduleTasks()` in `internal/scheduler/scheduler.go`. Add the key to all three
example configs.

**A command:** a `func(msg micro.Request)` method on `CommandHandlers` in
`internal/nats/handlers.go`, then the endpoint list in `Register()`, which adds
panic recovery.

**A platform:** `*_<platform>.go` files with build tags, and
`GetPlatformDefaults()` in `internal/config/defaults.go`.
