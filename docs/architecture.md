# Architecture Overview

Understanding the design and components of the agent platform.

## System Architecture

```
┌──────────────────────────────────────────────────────────┐
│  Control Plane (stone-age, PocketBase)                   │
│  - Organizations, Things, Locations                      │
│  - NATS accounts and users (pb-nats)                     │
│  - Nebula CAs and hosts (pb-nebula)                      │
└──────────────────┬───────────────────────────────────────┘
                   │ HTTPS, outbound from the agent:
                   │ credentials, Nebula config, leaf config
┌──────────────────▼───────────────────────────────────────┐
│  Data Plane: NATS (+ JetStream), Nebula                  │
│                                                          │
│   Account: Organization A        Account: Organization B │
│   - agents.<code>.…              - agents.<code>.…       │
│   - the org's other subjects     - the org's other …     │
└──────────────────▲───────────────────────────────────────┘
                   │ NATS, outbound from the agent
┌──────────────────┴───────────────────────────────────────┐
│  Edge                                                    │
│   Agent (Windows)   Agent (Linux)   Agent (FreeBSD)      │
│   - metrics (gopsutil), commands, services               │
│   - optionally: Nebula host, NATS leaf node, KV sync     │
└──────────────────────────────────────────────────────────┘
```

Each organization on the platform is one NATS account, so `agents.<code>.…`
in one organization never meets the same subject in another. The platform's
[Architecture](https://github.com/stone-age-io/platform-docs/blob/main/docs/architecture.md) page covers
the Control Plane and the Data Plane; this page covers the agent.

---

## Design Philosophy

### "Grug Brained Developer" Principles

1. **Simple over Clever**
   - Explicit code over abstractions
   - Boring solutions over novel ones
   - Clear over terse

2. **Separation of Concerns**
   - Agent = dumb executor
   - Business logic = scripts
   - Orchestration = control plane

3. **Do One Thing Well**
   - Agent collects metrics and executes commands
   - Doesn't parse, analyze, or store data
   - Minimal dependencies

---

## Component Deep Dive

### Agent (Edge)

**Purpose**: Lightweight executor on target systems

**Responsibilities:**
- Collect system metrics (built-in gopsutil)
- Execute whitelisted commands/scripts
- Control system services
- Report health and inventory
- Publish telemetry to NATS
- Serve `/ready` and `/metrics` **locally**, on the box — every agent, on
  loopback by default
- Optionally, run a Nebula overlay host in-process (see [Nebula Overlay](./nebula.md))

**Optionally, on a site that is also a gateway** (see [Leaf Nodes](./leaf-node.md)):
- Bootstrap and host the site's NATS **leaf node**
- Keep the leaf's preloaded account JWT current, and reload the leaf when it
  moves, so revocations made at the hub reach the site
  (`platform.leaf_refresh_interval`, or at once with `cmd.leaf_refresh`)
- Relay declared KV buckets up to the hub, mirror declared buckets down
- Add the leaf's own checks — `nats_local`, `hub_uplink` and `sync` — to the
  agent's `/ready`

None of those is a mode. There is no `edge.enabled` key and no gateway flag on
the platform either — a gateway is an ordinary Thing whose config turns more of
these on, and nothing on the platform marks it, not even its `thing_type`. A
single flag naming the role would be a second control that can disagree with
the first.

**What it does NOT do:**
- Parse or analyze metrics (just forwards)
- Store historical data
- Make decisions (stateless)
- Expose HTTP endpoints, **except** `/ready` and `/metrics` on
  `observability.addr`, which is set by default — to loopback,
  `127.0.0.1:10063`, for exactly this reason: opening a port beyond the box
  should be a decision. Set it empty to serve neither. The
  justification for having it at all is that `cmd.health` travels over NATS,
  which is the link that breaks — the box you most need to ask is the one whose
  uplink is down, and that is when it goes quiet

**Technology:**
- **Language**: Go 1.27.3+ (Nebula sets the floor)
- **Service Management**: kardianos/service (cross-platform)
- **Messaging**: NATS Core + JetStream
- **Metrics Collection**: gopsutil
- **Exposition**: prometheus/client_golang (already linked by Nebula, so free)
- **Embedded server**: nats-server, linked in whether or not it is configured —
  so a scanner flagging a nats-server CVE here is reporting code that does not
  run unless `nats.server_config` is set
- **Logging**: zap (structured logging)

---

### NATS (Data Plane)

**Purpose**: Message bus with tenant isolation

**Key Features:**

1. **Multi-Tenancy via Accounts**
   ```
   Account: organization-a
     └─ agents.<code>.…, and the organization's other subjects

   Account: organization-b
     └─ agents.<code>.…, and the organization's other subjects
   ```

   Organizations cannot see each other's messages: each account is a closed
   subject namespace, signed by the platform's NATS operator.

2. **Communication Patterns**
   
   **Commands** (Core NATS Request/Reply):
   ```
   Request:  agents.device-123.cmd.ping
   Response: {"status":"pong","ts":"..."}
   ```
   - Synchronous
   - Ephemeral (no storage)
   - Fast (<10ms typical)

   **Telemetry** (JetStream Publish):
   ```
   Publish: agents.device-123.telemetry.system
   Payload: {"code":"device-123","location":"hq","cpu_usage_percent":15.2,"memory_free_gb":8.5,"memory_total_gb":16.0,"memory_used_percent":46.88,...,"ts":"..."}
   ```
   - Published asynchronously; JetStream acknowledges each message
   - Durable (stored in JetStream)
   - Self-describing: every payload carries `code`, `location`, and `ts`
   - Inventory also carries `hostname`, what the box calls itself, so the
     `code` it was given can be checked against the machine that sent it.
     Metrics and service status do not: they are frequent, and join to
     inventory on `code`

   **Heartbeat** (Core NATS Publish):
   ```
   Publish: agents.device-123.heartbeat
   Payload: {"code":"device-123","location":"hq","ts":"..."}
   ```
   - Last-write-wins liveness beacon
   - Deliberately outside JetStream: a missed beat is the signal, so
     durability/replay of stale beats would be harmful
   - The JetStream stream must bind `agents.*.telemetry.>` (not `agents.>`)
     so heartbeats stay out of the stream by subject construction

3. **Subject Structure**
   ```
   agents.<code>.cmd.<command>
   agents.<code>.telemetry.<type>
   agents.<code>.heartbeat
   $SRV.<PING|INFO|STATS>[.stone-agent[.<id>]]
   ```
   The `$SRV` subjects are service discovery; see
   [Service Discovery](#service-discovery). Despite the `$`, they are ordinary
   subjects in the agent's own account.

**Technology:**
- **NATS Server**: Core + JetStream
- **Authentication**: JWT (issued by pb-nats)
- **Transport**: TCP with TLS support

---

### The platform (Control Plane)

**Purpose**: Identity, inventory and credentials

The agent talks to the platform only over HTTPS, and only as itself: a Thing
that signs in to the `things` collection. What it uses:

- **Its own record**, its linked NATS user (`creds_file`, or `jwt` and
  `public_key` for a device-held key) and its linked Nebula host
- **`POST /api/me/nats-creds/rotate`** for `cmd.rotate_creds`
- **`POST /api/me/keys`** to enroll a device-held key
- **`GET /api/me/leaf-config`** and **`GET /api/me/account-jwt`** on a gateway

The platform never calls the agent, and it is not on the agent's NATS path:
commands come from whoever holds a NATS credential allowed to send them. The
platform's [stable surfaces](https://github.com/stone-age-io/platform-docs/blob/main/docs/stability.md)
list what the agent reads by name.

---

## Message Flow Examples

### 0. Credential Lifecycle (auth type: "platform")

The agent is a Thing on the stone-age.io platform. It authenticates as itself;
the auth response (with `expand`) carries everything bootstrap needs in one call.

```
┌─────────┐
│  Agent  │ First startup
└────┬────┘
     │ 1. Check if .creds file exists → skip to sync if yes
     │
     │ 2. Read the thing's password from env var (AGENT_PLATFORM_PASSWORD)
     ▼
┌────────────┐
│  Platform  │ 3. POST /api/collections/things/auth-with-password
│            │         ?expand=nats_user,location
└────┬───────┘    → Returns the thing record with expanded relations
     │
     ▼
┌─────────┐
│  Agent  │ 4. Verify record.code == config code (fail on mismatch)
└────┬────┘ 5. Read creds from record.expand.nats_user.creds_file
     │      6. Write .creds file (permissions: 0600)
     │      7. Store session token + credential revision (0600)
     │      8. Connect to NATS using .creds
     ▼
┌─────────┐
│  NATS   │ Normal operation begins
└─────────┘
```

Access rules on the platform scope everything to the authenticated thing: it can
see only its own record and only its assigned NATS user, so no device can read
another device's credentials.

**Upkeep** runs once at startup and then on `platform.sync_interval` (24h by
default). It deliberately keeps key material off the wire unless it changed:

```
┌─────────┐
│  Agent  │ Every 24 hours
└────┬────┘
     │ 1. POST /api/collections/things/auth-refresh    (NO expand)
     │    → fresh session token, no credential in the response
     │
     │ 2. GET /api/collections/nats_users/records/{id}?fields=updated
     │    → just a timestamp
     ▼
  revision unchanged? ──yes──► done. Nothing else is requested.
     │
     no
     ▼
     │ 3. GET the full record → new creds_file
     │ 4. Write .creds (atomic replace), force NATS reconnect
     ▼
┌─────────┐
│  NATS   │ Reconnects with the new credential, subscriptions intact
└─────────┘
```

A `.creds` file embeds the nkey seed, so the split matters: `?fields=` is not
applied to PocketBase auth responses, which means any auth call with
`expand=nats_user` returns the whole credential whether or not it is needed.

Because this path never touches NATS, it is also the recovery path for a device
whose credential was revoked — the agent exits, the service manager restarts it,
and the startup sync heals it.

**Rotation** (`cmd.rotate_creds`, or the platform's Regenerate button) posts to
`/api/me/nats-creds/rotate`, then reads and installs the re-minted credential.
pb-nats re-mints inside the record-update model hook, before the save commits, so
the new credential is readable immediately — no polling. Rotation is not
revocation: the old credential stays valid until it expires or is revoked.

After the first boot the password is optional: the stored session token is
renewed by every sync. See **[Platform Credentials](credentials.md)**.

---

### 1. Metrics Collection (Telemetry)

```
┌─────────┐
│  Agent  │ Every 5 minutes
└────┬────┘
     │ 1. Collect metrics via:
     │    - Built-in (gopsutil)
     ▼
┌─────────┐
│  Agent  │ 2. Publish to JetStream
└────┬────┘      agents.device-123.telemetry.system
     │            {"code":"device-123","location":"hq","cpu_usage_percent":15.2,...,"ts":"..."}
     ▼
┌─────────┐
│  NATS   │ 3. Store in JetStream stream
└────┬────┘
     │ 4. Consumers can subscribe
     ▼
┌──────────────┐
│ Dashboard /  │ Real-time display
│ Rule Router  │ Alert on thresholds
└──────────────┘
```

### 2. Service Control (Command)

Commands go straight over NATS. The caller is anyone whose NATS credential may
publish to the agent's command subject: a console widget on the browser's own
connection, the `nats` CLI, or a rule. NATS permissions decide who may ask; the
agent's allowlists decide what it will do.

```
┌──────────┐
│ Console  │ User clicks "Restart nginx" on a widget
└────┬─────┘
     │ 1. NATS request, with the user's own credential
     │    agents.device-123.cmd.service
     │    {"action":"restart","service_name":"nginx"}
     ▼
┌─────────┐
│  NATS   │ 2. Checks the caller's publish permission, routes to the device
└────┬────┘
     ▼
┌─────────┐
│  Agent  │ 3. Checks allowed_services
└────┬────┘ 4. Runs: systemctl restart nginx
     │      5. Replies {"status":"success","result":"..."}
     ▼
┌──────────┐
│ Console  │ 6. Shows the result
└──────────┘
```

`cmd.service` also takes `"action":"status"`, which reads one service's state
without changing it. It uses the same `allowed_services` gate as the other
actions, and the same lookup as the `service_check` telemetry, so the two
always agree:

```json
{"status":"success","service_name":"nginx","action":"status",
 "result":"Service nginx is Running","service_status":"Running","ts":"..."}
```

`service_status` uses the telemetry's values: `Running`, `Stopped`, `Starting`,
`Stopping`, `Error`, `Unknown` or `NotInstalled`. A service that doesn't exist
answers `NotInstalled` rather than an error.

### 3. Script Execution (Command)

```
┌──────────┐
│Dashboard │ User runs custom script
└────┬─────┘
     │ 1. NATS request
     │    agents.device-123.cmd.exec
     │    {"command":"Get-DiskSpace.ps1"}
     ▼
┌─────────┐
│  Agent  │ 2. A bare file name: is it a file directly in scripts_directory?
└────┬────┘    (Otherwise: is it an allowed_commands entry?)
     │ 3. Run the file with powershell.exe -File, no shell parsing the request
     │    C:\ProgramData\Agent\Scripts\Get-DiskSpace.ps1
     ▼
┌────────────┐
│PowerShell/ │ Script returns JSON
│   Bash     │
└────┬───────┘
     │ 5. Capture output
     ▼
┌─────────┐
│  Agent  │ 6. Return via NATS
└────┬────┘    {"status":"success","output":{...},"exit_code":0}
     │
     ▼
┌──────────┐
│Dashboard │ 7. Parse JSON and display
└──────────┘
```

---

## Security Model

### 1. Authentication & Authorization

**NATS Level:**
- JWT-based authentication (issued by pb-nats)
- Account isolation (tenant cannot access another tenant's subjects)
- Subject-based permissions

**What an agent's NATS credential needs.** With the default `subject_prefix`
of `agents`:

| Direction | Subjects | For |
|---|---|---|
| Subscribe | `agents.<code>.cmd.>` | commands |
| Subscribe | `$SRV.>` | service discovery |
| Subscribe | `_INBOX.>`, or `<inbox_prefix>.>` | answers to its own requests: JetStream publish acks and the `jetstream` check |
| Publish | `agents.<code>.heartbeat`, `agents.<code>.telemetry.>` | heartbeats and telemetry |
| Publish | `$JS.API.INFO` | the `jetstream` check |
| Publish | `_INBOX.>`, or a response permission | replies to commands and to `$SRV` requests |

**Keeping replies to itself.** `_INBOX.>` on subscribe lets the holder read
every reply in the account, to anyone's request. To narrow it, set
`nats.inbox_prefix` to `_INBOX_<code>`: the agent then takes every reply, on
both its connections, under that prefix. Grant `_INBOX_<code>.>` on the
Thing's own NATS user, because a role is shared by every Thing that holds it,
and take `_INBOX.>` off the role. For the publish side, use a role that
allows responses rather than publish `_INBOX.>`. stone-esp32 does the same.
Set the prefix only once the credential grants it: until then every request
the agent makes is refused, JetStream acks included.

A gateway needs more, because its mirrors and relays use the JetStream API and
write KV; see [Leaf Nodes](leaf-node.md). Since pb-nats v0.3.0 an empty allow
list on the platform grants **nothing**, so every row above has to be on the
agent's NATS role. A subject that is missing does not stop the agent: the server
refuses it, the agent logs it, and the `nats_permissions` check warns until the
credential is fixed.

**Platform Credentials (platform auth):**
- Credentials fetched over HTTPS; a plain http:// platform URL is refused unless explicitly allowed for development
- Password read from an environment variable (never in config files), and optional once the agent holds a session token
- `.creds` and the session file written with owner-only permissions (0600), replaced atomically
- Routine syncs transfer no key material: the token refresh omits `expand` and the drift check asks only for `updated`
- Response bodies are never logged — on the credential read, one of them is a private key

**Agent Level:**
- Whitelists for services, commands, log paths
- A service must match an allowlist entry exactly; a command must match one
  apart from whitespace, and the entry as written is what runs; log paths are
  glob patterns, but the request must equal a file a pattern names
- Scripts are requested by bare filename only, and the caller's string never
  reaches a shell
- An `allowed_commands` entry is a shell command line: it runs through
  `/bin/bash -c` on Linux, `/bin/sh -c` on FreeBSD and
  `powershell.exe -Command` on Windows. The entry is written by whoever
  writes the config file, so pipes and redirection in it are fine; the
  request only chooses which entry runs

### 2. Data Flow Security

**In Transit:**
- TLS for NATS connections (optional but recommended)
- No inbound management API: the agent can only be instructed over its own
  authenticated NATS connection, which it dials outbound
- Outbound HTTPS to the Control Plane when the `platform:` block is set
  (credentials, Nebula config, leaf bootstrap)
- `/ready` and `/metrics` are served over plain HTTP on `observability.addr`,
  `127.0.0.1:10063` by default. Loopback is not a permission boundary if other
  users share the box -- set `observability.metrics_token`, or set `addr` empty,
  before moving it off loopback
- A gateway's embedded `nats-server` listens per its own config, which is the
  one case where devices connect *in*

**At Rest:**
- `.creds`, the session file and device-held keys are written 0600
- Keep `config.yaml` readable by root only (0600 on Linux and FreeBSD). It can
  hold a NATS token or password (`token` and `userpass` auth) and
  `observability.metrics_token`
- The platform password is not in the config file; see
  [Platform Credentials](credentials.md) for where to keep it, and for
  removing it after the first start
- Logs rotated and size-limited

### 3. Principle of Least Privilege

**Agent runs as:**
- Windows: LocalSystem (the service is installed with no account, so the
  Service Control Manager's default applies)
- Linux: root (required for service control) *
- FreeBSD: root (required for service control) *

\* Future: Consider running as non-privileged user with sudo whitelist

---

## Scalability

**The agent does not coordinate with other agents.** Each one is an
independent NATS client with its own subjects, so a fleet grows by adding
agents; what has to scale is the NATS server or cluster they connect to.

- Run 3 or 5 NATS nodes for high availability, and give every agent all of
  their URLs, so it fails over on its own
- Replicate the telemetry stream (`replicas: 3`) if it must survive a node
- Each agent holds a handful of subscriptions: its command subjects and nine
  for service discovery. Size the role's `max_subscriptions` for that

**Resource use.** The design target is under 50 MB of memory and under 1% CPU
for the agent alone. The embedded Nebula overlay and an embedded leaf server
add to that, and nothing here is a measured figure for them. Measure on your
own hardware with the agent's `/metrics` (`process_resident_memory_bytes`)
or `cmd.health` (`agent.memory_usage_mb`).

---

## Monitoring the Agent

### Self-Diagnostics

The agent exposes its own health via the `health` command:

```bash
nats request "agents.device-123.cmd.health" '{}'
```

**Response includes:**
```json
{
  "status": "degraded",
  "ts": "2025-11-17T12:00:05Z",
  "hostname": "web-01",
  "agent": {
    "memory_usage_mb": 45.2,
    "goroutines": 15,
    "uptime_seconds": 86400,
    "commands_processed": 42,
    "commands_errored": 1
  },
  "nats": {
    "connected": true,
    "jetstream": true,
    "server_url": "nats://nats.example.com:4222",
    "server_id": "NDXQ...",
    "reconnects": 2,
    "in_msgs": 150,
    "out_msgs": 720,
    "in_bytes": 48210,
    "out_bytes": 391044
  },
  "tasks": {
    "last_heartbeat": "2025-11-17T12:00:00Z",
    "last_metrics": "2025-11-17T11:55:00Z",
    "heartbeat_count": 1440,
    "metrics_count": 288,
    "metrics_failures": 0
  },
  "os": {
    "platform": "linux",
    "name": "Ubuntu 24.04",
    "version": "24.04",
    "build": "6.8.0-45-generic"
  },
  "config": {
    "code": "device-123",
    "location": "hq",
    "subject_prefix": "agents",
    "version": "0.12.1",
    "enabled_tasks": ["heartbeat", "system_metrics", "creds_sync"],
    "allowed_commands": ["df -h"],
    "allowed_services": ["nginx"],
    "allowed_log_paths": ["/var/log/*.log"]
  },
  "checks": {
    "ready": true,
    "state": "warn",
    "checked": "2025-11-17T12:00:03Z",
    "checks": [
      {"name": "hub_uplink", "state": "warn", "detail": "no outbound leaf connection to the hub",
       "fix": "This site is islanded: local NATS still works and devices keep running..."},
      {"name": "jetstream", "state": "ok", "detail": "available"},
      {"name": "nats", "state": "ok", "detail": "connected"},
      {"name": "nats_local", "state": "ok", "detail": "connected"},
      {"name": "nats_permissions", "state": "ok", "detail": "no subject refused since connecting"},
      {"name": "nebula", "state": "skipped", "detail": "the overlay is not enabled"},
      {"name": "platform_sync", "state": "ok", "detail": "last sync 4m12s ago"},
      {"name": "sync", "state": "ok", "detail": "2 bucket(s) syncing"},
      {"name": "task_metrics", "state": "ok", "detail": "288 collected, 0 failed"}
    ]
  }
}
```

`checks` is the readiness report — the same one `/ready` serves, from the same
registry on the same probe schedule, so the two channels cannot disagree about
what is wrong with this agent. It can be up to one probe interval stale;
`checked` carries the timestamp.

**There is deliberately no `edge` block.** Everything a gateway knows
first-hand — is the local leaf up, is the hub uplink attached, is each declared
bucket syncing and why not — is a registered check and arrives here already.
Adding a fact to this response means registering a check, which also puts it on
`/ready` and in `agent_check_state`, rather than writing it into three places
and watching them drift.

Checks marked `skipped` do not apply to this agent — no overlay configured, no
leaf on the box, metrics disabled. Skipped ranks *below* `ok`: it means nothing
was examined, not that everything was fine.

The three allowlists are the three gates — `cmd.exec`, `cmd.service` and
`cmd.logs` each refuse anything not named in one of them. They are reported
here because "not allowed" is otherwise the same answer whether an entry is
missing or merely spelled differently, and checking meant shell access to the
box. They are configuration, not secrets: they list what an authenticated
caller was already permitted to do.

**Health Status** is a pure function of the worst check in `checks`:
- `healthy`: every check reported `ok` or `skipped`
- `degraded`: some check reported `warn` — it works and someone should look at
  it (an islanded site, a bucket that will not sync, an overlay that is down,
  tunnel-less or rolled back, JetStream unusable, a majority of metrics scrapes
  failing, a subject the server refused, a platform sync that has stopped
  succeeding, a site leaf enforcing an older account JWT than the platform
  serves)
- `unhealthy`: some check reported `fail` — currently NATS being disconnected,
  and on a gateway the local leaf being unreachable

A warning does **not** make the agent unready: `/ready` still answers 200. The
two endpoints answer different questions — "may I route traffic here" and "is
anything wrong" — and collapsing them is how a green tick comes to mean
nothing.

### Service Discovery

The commands are the endpoints of a [NATS micro
service](https://docs.nats.io/using-nats/developer/services) named
`stone-agent`. Every agent registers under that one name, so one request finds
all of them:

```bash
nats micro ls stone-agent          # every agent: its instance id and version
nats micro info stone-agent <id>   # one agent: code, location, hostname and OS, endpoints, counts
nats micro stats stone-agent       # requests, errors and timings, per command, per agent
```

Under the hood these are requests to `$SRV.PING`, `$SRV.INFO` and `$SRV.STATS`,
optionally narrowed to `.stone-agent` or `.stone-agent.<id>`. Every agent
answers, and the caller collects the replies until a timeout. They are ordinary
subjects in the account, so discovery never crosses into another tenant. A
browser in the console can ask them with the user's own credential, which is
the point: it cannot scrape `/metrics` on a box's loopback.

What it does and does not tell you:

- **It is not a health check.** Discovery answers on its own subscriptions, so
  an agent whose command handler is stuck still answers `PING`. Use
  `cmd.health`, and the error counts in `STATS`.
- **The instance id lasts as long as the process.** It changes when the agent
  restarts, not when it reconnects.
- **Two agents with the same code show up as two instances** with the same
  `code` in their metadata, and usually two different `hostname`s. Both still
  act on a command addressed to that code, exactly as before; discovery is
  just the first thing that can show it.
- **`hostname` is read once, at registration.** A renamed host shows its new
  name here after the agent restarts; inventory and `cmd.health` read it each
  time. It is the short name `hostname` prints, and is left out if the OS
  will not give one.
- **The reply bodies did not change.** An error reply also carries
  `Nats-Service-Error` and `Nats-Service-Error-Code` headers: `400` when the
  agent refused the request itself (unparseable, unknown action, a feature
  this agent does not have), `500` when the work failed. Those are what
  `STATS` counts.
- **The version is the build version without its leading `v`.** A build that
  is not stamped with a semver version (`dev`, from `make build` or
  `go build`) reports `0.0.0-dev`, because micro refuses anything else.
  `cmd.health` carries the stamp exactly as built.
- **Discovery takes nine subscriptions** (three verbs, each at three levels).
  Leave room for them in a role's `max_subscriptions`.
- **Behind a leaf node, two credentials must allow `$SRV.>`**: the agent's own,
  and the one the leaf uses for its uplink to the hub. A request from the hub
  crosses the leaf connection only as far as that connection's permissions
  let it. On a gateway whose agent hosts the leaf, both are the same Thing's
  credential.
- A credential without `$SRV.>` keeps the agent out of discovery and changes
  nothing else; the `nats_permissions` check reports it.

---

## Deployment Patterns

### 1. Single Tenant (Simple)

```
Control Plane + NATS (single instance)
└─ One organization, one NATS account
   └─ All agents in one namespace
```

**Use Case:** Small deployments, single organization

### 2. Multi-Tenant (MSP)

```
Control Plane + NATS Cluster
├─ Account: Customer A
│  └─ agents.* (isolated)
├─ Account: Customer B
│  └─ agents.* (isolated)
└─ Account: Customer C
   └─ agents.* (isolated)
```

**Use Case:** MSPs managing multiple customer environments

### 3. Sites with gateways

```
Control Plane + NATS cluster (hub)
└─ Account: Customer A
   ├─ Site 1: gateway agent hosting a leaf node
   │  └─ agents on the site's LAN connect to the leaf
   └─ Site 2: gateway agent hosting a leaf node
```

**Use Case:** sites that must keep working through a WAN outage. See
[Leaf Nodes](leaf-node.md).

---

## Extension Points

### 1. Custom Scripts

Extend agent functionality without modifying code:

```
scripts/
├── monitoring/
│   ├── check-database.ps1
│   └── check-api-health.sh
├── maintenance/
│   ├── cleanup-temp.ps1
│   └── rotate-logs.sh
└── inventory/
    ├── scan-software.ps1
    └── check-licenses.sh
```

Keep a grouping like this in your own repository, and deploy the files flat:
the agent runs only a file directly inside `commands.scripts_directory`,
requested by its bare filename. See [Script Development](script-development.md).

### 2. NATS Consumers

Process telemetry without agent changes:

```go
// Custom consumer example. "TELEMETRY" is the stream that stores the
// telemetry subjects in your account.
js, _ := jetstream.New(nc)
cons, _ := js.CreateOrUpdateConsumer(ctx, "TELEMETRY", jetstream.ConsumerConfig{
    Durable:       "metrics-writer",
    FilterSubject: "agents.*.telemetry.system",
})
cc, _ := cons.Consume(func(msg jetstream.Msg) {
    // Parse metrics
    // Store in database
    // Check thresholds
    // Send alerts
    msg.Ack()
})
defer cc.Stop()
```

### 3. Rule Router Integration

[rule-router](https://github.com/skeeeon/rule-router) can act on telemetry.
A rule that raises an alert when CPU use is high:

```yaml
- trigger:
    nats:
      subject: "agents.*.telemetry.system"
  conditions:
    operator: and
    items:
      - field: "{cpu_usage_percent}"
        operator: gt
        value: 90
  action:
    nats:
      subject: "alerts.{code}.evt.high_cpu"   # a stream must cover alerts.*.evt.>
      payload: |
        {"code": "{code}", "cpu_usage_percent": {cpu_usage_percent}, "ts": "{@timestamp()}"}
```

The trigger is a JetStream consumer on the telemetry stream, and the action
waits for a stream to acknowledge the alert. Add a `throttle` so a busy box
does not raise one alert per sample; see the rule-router documentation.

---

## Future Enhancements

**Planned Features:**
1. **Interactive Sessions**: PowerShell/Bash REPL over NATS
2. **File Transfer**: Upload/download files securely
3. **Plugin System**: WebAssembly or Lua for safe extensibility
4. **Mobile Apps**: NATS clients for iOS/Android

**Not Planned:**
- Built-in metric analysis (use external tools)
- A local store of telemetry: what the agent keeps on disk is its own state
  (credentials, the platform session, the last Nebula config that worked) and,
  on a gateway, the leaf's JetStream
- A management API over HTTP: the agent is instructed only over its own NATS
  connection. `/ready` and `/metrics` are read-only
- Rich UI in agent (separation of concerns)

---

## Related Documentation

- **[Script Development](script-development.md)** - Write custom scripts

---

**Questions?** Open a discussion on [GitHub](https://github.com/stone-age-io/agent/discussions)
