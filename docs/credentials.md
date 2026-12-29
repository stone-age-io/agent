# Platform Credentials Guide

Fetch, renew, and rotate NATS credentials from the stone-age.io platform.

---

## Overview

On the stone-age.io platform, an agent is a **Thing**. With `nats.auth.type: "platform"` the agent manages its own NATS `.creds` file against the platform, so credentials never have to be distributed to devices by hand.

Three operations, in the order a device meets them:

| | When | What it does |
|---|---|---|
| **Bootstrap** | First start, `.creds` missing | Logs in with the thing's password, writes `.creds` |
| **Sync** | Every start, then every `platform.sync_interval` | Renews the platform session token, adopts a credential the platform re-minted |
| **Rotate** | On the `cmd.rotate_creds` command | Asks the platform to re-mint the credential, adopts it, reconnects |

**Security model:** each device authenticates as its own thing — there is no shared service account. The platform's access rules guarantee an authenticated thing sees only its own record and only its assigned NATS identity, so a compromised device cannot read another device's credentials.

---

## Prerequisites

- A running stone-age.io platform instance, reachable over HTTPS
- A `things` record for the device with:
  - `code` matching the agent config's `code`
  - a login email and password (`things` is a password-auth collection)
  - a `nats_user` relation assigned, with credentials generated in its `creds_file` field
  - optionally a `location` relation (the agent warns if it differs from the config's `location`)

---

## Agent Configuration

### Minimal Configuration

```yaml
code: "server-prod-01"
location: "hq"

platform:
  url: "https://platform.example.com"
  identity: "server-prod-01@acme.thing.local"   # <code>@<org code>.thing.local
  password_env: "AGENT_PLATFORM_PASSWORD"
  sync_interval: "24h"

nats:
  urls: ["nats://nats.example.com:4222"]
  auth:
    type: "platform"
    creds_file: "/etc/agent/device.creds"
```

That is the platform part only; the rest of the file still applies.

The `platform:` block is **top level**, not nested under `nats.auth`. Three
subsystems read it — the NATS credential lifecycle here, the
[Nebula config source](./nebula.md), and the [leaf bootstrap](./leaf-node.md) —
so with it buried under one of them the other two had to reach across sections
to ask whether the platform was configured at all. "Is the block present" is a
better question than "is some other section's type field set to a particular
string".

### Configuration Reference

All of these live under `platform:`.

| Field | Required | Description |
|-------|----------|-------------|
| `url` | Yes | Platform base URL. Must be `https://` unless `allow_insecure_url` is set |
| `identity` | Yes | The thing's login email |
| `password_env` | Until bootstrapped | Name of the env var holding the thing's password — see [After the first boot](#after-the-first-boot) |
| `sync_interval` | `24h` | Range 1h–72h. Must stay well inside the platform's session token TTL (7 days) |
| `leaf_refresh_interval` | `5m` | Gateways only: how often the leaf's preloaded account JWT is re-read and the leaf reloaded. `0` turns the timer off; otherwise 30s–1h. It is the site's revocation latency — see [Leaf Nodes](./leaf-node.md#keeping-the-account-jwt-current). Inert without a generated `nats-leaf.conf` |
| `leaf_mqtt` | empty | Gateways only: `host:port` the generated leaf accepts MQTT 3.1.1 clients on. Empty writes no `mqtt` block. Restart the leaf after changing it — see [Leaf Nodes](./leaf-node.md#mqtt-for-site-devices) |
| `session_file` | No | Where the platform session is stored. Defaults to `platform-session.json` beside `creds_file` |
| `allow_insecure_url` | No | Permits a plain `http://` platform URL. Development only |

There is no enabled flag for the sync. `nats.auth.type: "platform"` is what
turns the credential lifecycle on, and an agent that fetches its credentials
from the platform always wants them kept current: the sync renews the session
token as well as the credential. The interval is the only knob, and `0` skips
the scheduled sync, leaving only the one at startup.

The collection (`things`), the credential source (`nats_user` relation → `creds_file`), and the identity checks are fixed — the agent is opinionated about the platform schema.

---

## Setting the Environment Variable

The thing's password is read from an environment variable, never stored in the config file.

### Linux (systemd)

Keep the password in a file only root can read:

```bash
sudo install -m 0600 /dev/null /etc/agent/agent.env
echo 'AGENT_PLATFORM_PASSWORD=your-password-here' | sudo tee /etc/agent/agent.env >/dev/null
sudo systemctl edit agent
```

Add:
```ini
[Service]
EnvironmentFile=/etc/agent/agent.env
```

Not `Environment=`: a drop-in file is world-readable, and any local user can
read `Environment=` values with `systemctl show agent`.

Then reload and restart:
```bash
sudo systemctl daemon-reload
```

```bash
sudo systemctl restart agent
```

### Windows

```powershell
[Environment]::SetEnvironmentVariable("AGENT_PLATFORM_PASSWORD", "your-password-here", "Machine")
```

Any local process can read a machine-level variable, so remove it after the
first start ([After the first boot](#after-the-first-boot)).

```powershell
Restart-Service agent
```

### FreeBSD

Keep the password in a file only root can read, and name that file in
`/etc/rc.conf`:

```bash
sudo install -m 0600 /dev/null /usr/local/etc/agent/agent.env
echo "AGENT_PLATFORM_PASSWORD='your-password-here'" | sudo tee /usr/local/etc/agent/agent.env >/dev/null
sudo sysrc agent_env_file=/usr/local/etc/agent/agent.env
```

The shell reads this file, so keep the single quotes. Write a `'` in the password
as `'\''`.

Not `agent_env` in `/etc/rc.conf`: that file is world-readable.

Then restart:
```bash
sudo service agent restart
```

A service installed by v0.12.2 or earlier ignores `/etc/rc.conf`:
[reinstall it once](freebsd.md#upgrade-from-v0122-or-earlier).

---

## Behavior

### First Start
1. Agent detects `nats.auth.type: "platform"` and finds no `.creds` file
2. Reads the password from the env var named by `password_env`
3. Authenticates as the thing (`POST /api/collections/things/auth-with-password?expand=nats_user,location`)
4. Verifies the thing record's `code` equals the agent config's `code` — **fails** on mismatch
5. Warns if the expanded location's `code` differs from the config's `location`
6. Writes the credential from `expand.nats_user.creds_file` to `creds_file` with `0600` permissions
7. Stores the session token and the credential's revision in `session_file` (`0600`)
8. Connects to NATS

### Subsequent Starts
1. The `.creds` file exists, so bootstrap is skipped
2. One credential sync runs before connecting — best-effort, so an unreachable platform never stops a working agent from starting
3. Connects to NATS

If the `.creds` file is missing but the session file is intact, the agent restores the credential using its stored session and does **not** need the password — so deleting `.creds` on its own is a safe way to force a re-fetch.

### Credential Sync
Runs once at startup and then on `platform.sync_interval`:

1. `POST /api/collections/things/auth-refresh` with the stored token → a fresh token, renewing its TTL
2. `GET /api/collections/nats_users/records/{id}?fields=updated` → the credential's revision
3. If the revision is unchanged, stop here
4. Otherwise read the full record, write the new `.creds`, and force a NATS reconnect to pick it up

**Why two calls:** a `.creds` file embeds the nkey seed — a private key. Asking for `expand=nats_user` would return the whole credential on every sync, and PocketBase does not apply `?fields=` to auth responses, so the expand cannot be trimmed. Refreshing without an expand and probing only `updated` keeps key material off the network except when it has actually changed.

If the stored token has lapsed, the agent falls back to password authentication for that run.

### After the first boot

Once the agent holds a session token, it no longer needs the thing's password. Removing `AGENT_PLATFORM_PASSWORD` from the service environment is supported and reduces what a compromised device gives up: a 0600 token file is narrower than a machine-level environment variable, which on Windows any local process can read.

The tradeoff: the platform's session token for a thing lives **7 days**, renewed on each sync. A device that is powered off or offline for longer than that comes back with a dead token, and without a password it cannot recover on its own — re-provision it by setting the env var once (with `password_env` naming it). Deleting `.creds` does not help here: bootstrapping again needs the password too.

Devices that are frequently offline should keep the password configured.

---

## Rotation

### On demand (from the platform side)

Press **Regenerate** on the thing's NATS identity in the platform UI. Each device adopts the new credential on its next sync — within `platform.sync_interval`.

### On demand (from the device side)

```
{prefix}.{code}.cmd.rotate_creds
```

Empty request body. The agent asks the platform to re-mint its credential (`POST /api/me/nats-creds/rotate`), writes the result, replies, and then reconnects:

```json
{"status": "success", "changed": true, "ts": "2026-07-25T12:00:00Z"}
```

`changed: false` means the platform handed back the credential the agent already had. An agent that is not platform-managed answers with `status: "error"` rather than timing out.

**Rotation is not revocation.** The previous credential stays valid until it expires or an operator revokes it on the platform (the `revoke` field on the NATS identity). Rotating after a suspected compromise does not lock the old credential out.

**Revoke is for a leaked `.creds` file, not a compromised device.** A Revoke issues the replacement to whoever can sign in as the Thing, and on a compromised device that includes the attacker, who holds the agent's session file. Deactivate the Thing first, then set a new password, reactivate, and Revoke: the platform's [Authorization §4.4](https://github.com/stone-age-io/platform-docs/blob/main/docs/authorization.md#44-a-leaked-credential-or-a-compromised-device) has the steps.

### Recovering a revoked device

No manual step is needed on the device itself. The sync path never touches NATS, so it keeps working while the NATS connection does not:

1. NATS rejects the revoked credential and the agent exits
2. The service manager restarts it (`Restart=always` on systemd, recovery actions on Windows)
3. The startup sync adopts the current credential, and the agent connects

**Behind a site gateway, step 1 waits for the gateway.** A device there connects to its site's leaf node, and the leaf learns of a revocation only from the account JWT preloaded into its `nats-leaf.conf` — it cannot ask the hub. The gateway's agent re-reads that JWT every `platform.leaf_refresh_interval` (default `5m`) and reloads the leaf, which then closes the revoked device's live connection and refuses its reconnects. So at a site, a revoked device keeps connecting for up to one interval — or until you send `cmd.leaf_refresh` to the gateway. Two cases still need a person: a **separately supervised leaf on Windows**, which the agent cannot signal, and any leaf **started from a config an older agent generated**, which needs restarting once after the upgrade. In both the gateway's `leaf_preload` check warns until the leaf is enforcing the current JWT. See [Leaf Nodes](leaf-node.md#keeping-the-account-jwt-current).

---

## Device-Held Keys

A Thing created on the platform with **Key held by device** keeps its own private keys. The platform holds only the public halves, so a stolen platform database holds no working credential for the device. Nothing changes in the agent's config.

| | NATS | Nebula |
|---|---|---|
| Private key on disk | the creds path with a `.nk` extension, e.g. `/etc/agent/device.nk` | `nebula-host.key` beside `nebula.cache_file` |
| Made with | an nkey user pair (`nk -gen user`) | an X25519 pair (`nebula-cert keygen`) |
| What the platform returns | a JWT signed for the enrolled key; the agent builds the `.creds` | a config whose `pki.key` the agent points at its key file |

One rule decides what the agent does at every sync:

| The platform's public key | The agent |
|---|---|
| empty | generates a pair, writes it (0600), then enrolls it with `POST /api/me/keys` |
| the same as mine | runs |
| something else | stops, with an error saying an owner or admin enrolled a different key |

- **First boot** enrolls before the first `.creds` is written, so the startup sync is the only step.
- **Revoke on the platform** empties the key. On its next sync the agent makes and enrolls a **new** one; it never re-sends the revoked key, which the platform refuses anyway. If the device itself is compromised, a Revoke is not enough: whoever can sign in as the Thing enrolls the next key. Deactivate the Thing first (see above).
- **Lost the key file?** The platform still has a key this device cannot use. Revoke it on the platform (NATS), or deactivate the host and attach a new one (Nebula, which has no key reset).
- **Back up nothing.** A device-held key is replaced, not restored: revoke and let the device enroll.

---

## Troubleshooting

### "environment variable AGENT_PLATFORM_PASSWORD is not set or empty"
The env var named by `password_env` is not set in the **service** environment (setting it in your shell is not enough).

### "no password_env configured and no usable platform session token"
The password was removed from the environment and the stored session token has lapsed or was rejected. Set the env var again, with `password_env` naming it; the agent then signs in with the password and stores a fresh session token. Deleting `.creds` or `platform-session.json` does not avoid this, because bootstrapping needs the password as well.

### "platform.url must be https://"
The platform URL is plain HTTP. Bootstrap sends the thing's password and receives a private key, so this is refused unless `allow_insecure_url: true` is set for development.

### "authentication failed: platform returned 400"
The thing's login email (`identity`) or password is wrong, or the thing record does not exist / has no password set.

### "code mismatch: config has '...' but the platform thing record has '...'"
The agent authenticated as a thing whose `code` doesn't match its config. Either the config's `code` is wrong or the device was given another thing's login. This check prevents a device from publishing telemetry under the wrong identity — it is enforced on every authentication, not just the first.

### "thing record has no NATS credentials" / "NATS identity has no credentials"
No `nats_user` is assigned to the thing, or the assigned identity has no generated `creds_file`. Assign one on the platform and generate its credentials.

### "thing record has no nats_user assigned"
The thing exists but its `nats_user` relation is empty. Only an owner or admin can set it.

### "platform did not confirm the rotation"
The rotation route answered without `rotated: true`. Check the platform logs; the identity may be revoked (setting `regenerate` on a revoked identity re-enables it, which is deliberately an owner/admin action).

### "Permissions Violation for Subscription to ..." (or "for Publish to ...") in the log
The agent connected, and the server refused one subject its credential does not allow. The agent keeps running and everything else keeps working; the `nats_permissions` check reports `warn` (`cmd.health` says `degraded`, `/ready` stays 200) and quotes the subject. Add it to the thing's NATS role on the platform -- [docs/architecture.md](architecture.md#1-authentication--authorization) lists what an agent needs. The agent adopts the reissued credential on its next sync, or at once with `cmd.rotate_creds`. A refused `$SRV` subject only keeps the agent out of service discovery.

### Credential sync warnings in the log
Sync failures are warnings, not fatal errors: the credential on disk is usually still valid and the next run retries. Persistent failures mean the platform is unreachable or the session has lapsed with no password available.
