# Configuration

Ferngeist Gateway is configured through environment variables and persisted state.

`daemon install` captures the invoking environment's `PATH` in the saved
`install-options.json` settings on each install. The systemd environment file,
launchd plist, and Windows PowerShell wrapper use this value. Linux package
installs try to capture the user's shell PATH; if that fails, they retain the
previous value and warn. Run `daemon install --keep-settings` from your normal
shell to refresh it. An empty installer PATH leaves the service manager's default
unchanged.

On Windows, `daemon-overrides.ps1` runs after the saved PATH is applied, so a user
override can replace it.

The daemon uses its inherited PATH without adding installation directories.
Foreground runs inherit the shell environment directly.

## State directory

The database and logs default to the directory `daemon install` uses, wherever
the daemon is started from:

- Linux and Android: `~/.local/share/ferngeist-gateway`
- macOS: `~/Library/Application Support/Ferngeist Gateway`
- Windows: `%LocalAppData%\FerngeistGateway\data`

If that directory has no database but the working directory holds a
`ferngeist-gateway.db`, as earlier manual runs created, the daemon keeps using
it. The daemon logs the database path at startup.

## Important settings

| Variable | Purpose | Default |
|---|---|---|
| `FERNGEIST_GATEWAY_LISTEN_ADDR` | Public API listen address | `127.0.0.1:5788` |
| `FERNGEIST_GATEWAY_ADMIN_ADDR` | Admin API loopback address with numeric port. Set to an empty string to disable the listener. | `127.0.0.1:5789` |
| `FERNGEIST_GATEWAY_ADMIN_TOKEN` | Optional admin bearer token. Use a randomly generated token of at least 16 bytes. Empty, short, or invalid bearer values are rejected at startup. | Unset |
| `FERNGEIST_GATEWAY_NAME` | Gateway name advertised to clients (falls back to the hostname) | hostname |
| `FERNGEIST_GATEWAY_ENABLE_LAN` | Enable LAN discovery and access | `false` |
| `FERNGEIST_GATEWAY_PUBLIC_BASE_URL` | Public URL used for remote access | unset |
| `FERNGEIST_GATEWAY_STATE_DB` | SQLite state database path | `ferngeist-gateway.db` in the [state directory](#state-directory); see there |
| `FERNGEIST_GATEWAY_LOG_LEVEL` | Log level: `debug`, `info`, `warn`, or `error` | `info` |
| `FERNGEIST_GATEWAY_LOG_DIR` | Log directory | `logs` in the [state directory](#state-directory) |
| `FERNGEIST_GATEWAY_MANAGED_BIN_DIR` | Managed binary install directory | platform default |
| `FERNGEIST_GATEWAY_JS_RUNTIME` | Runtime for npm-distributed registry agents: `auto` (bun when it is on `PATH`, else node), `bun`, `node`, or `npm` (launch through `npm exec`, the old behavior). See [npm agents](#npm-agents) | `auto` |
| `FERNGEIST_GATEWAY_REGISTRY_URL` | ACP registry URL | ACP default |
| `FERNGEIST_GATEWAY_CREDENTIAL_TTL_SECONDS` | Paired device token lifetime | `7 days` |
| `FERNGEIST_GATEWAY_CREDENTIAL_GRACE_SECONDS` | How long an expired credential stays recoverable via refresh; `0` disables grace (hard-delete-on-expiry) | `90 days` |
| `FERNGEIST_GATEWAY_REQUIRE_PROOF_OF_POSSESSION` | Require proof-of-possession pairing | `true` in public mode |
| `FERNGEIST_GATEWAY_ALLOW_LEGACY_BEARER_CREDENTIALS` | Allow legacy bearer-only credentials | `false` in public mode |
| `FERNGEIST_GATEWAY_TAILSCALE_MODE` | Remote access provisioning: `off`, `auto` (tailscale CLI when available, else embedded node), `cli`, `tsnet` | `off` |
| `FERNGEIST_GATEWAY_TAILSCALE_AUTH_KEY` | Pre-auth key for the embedded Tailscale node (skips interactive login) | unset |
| `FERNGEIST_GATEWAY_TAILSCALE_HOSTNAME` | Tailnet device name for the embedded node | `ferngeist-gateway` |
| `FERNGEIST_GATEWAY_TAILSCALE_PRIVATE` | Use `serve`/`ListenTLS` (tailnet-only) instead of public Funnel | `false` |

## Resilient session settings

| Variable | Purpose | Default |
|---|---|---|
| `FERNGEIST_GATEWAY_SESSION_MAX_DISCONNECTED_SECONDS` | Silence TTL for disconnected sessions, measured from the later of disconnect or last agent output; running turns use this bound. Extended to at least 24h only while an unanswered agent request awaits the client | `900` (15 min) |
| `FERNGEIST_GATEWAY_MAX_SESSIONS_PER_DEVICE` | Max concurrent sessions per device | `7` |
| `FERNGEIST_GATEWAY_PROGRESS_INTERVAL_SECONDS` | Minimum seconds between live progress pushes while the agent is mid-turn | `15` |
| `FERNGEIST_GATEWAY_TURN_SUMMARIES` | Put agent-written text in pushes: ask agents to end each turn with a one-sentence summary and use it as the turn-complete push text, and use the agent's current plan step as the progress push text. The summary costs a few tokens per turn; both can show conversation details in the notification. Set to `0`/`false` to disable both; a chat that was already asked may keep writing summaries, which stay hidden and are not pushed | `true` |
| `FERNGEIST_GATEWAY_KEEP_AWAKE` | Keep the host from idle-sleeping while any agent turn is running (`systemd-inhibit` on Linux, `caffeinate` on macOS, `SetThreadExecutionState` on Windows). Allow up to 30s for the gateway to acquire or release the inhibitor. See [Linux keep-awake without a login session](#linux-keep-awake-without-a-login-session). Set to `0`/`false` to disable | `true` |
| `FERNGEIST_GATEWAY_FRAME_LOG` | Toggle raw ACP JSON-RPC frame logging; when `1`, every client→agent and agent→client frame is appended to `<log dir>/<agent>-agent.log` as newline-delimited JSON, rotated by `FERNGEIST_GATEWAY_LOG_MAX_BYTES`/`FERNGEIST_GATEWAY_LOG_MAX_BACKUPS` | unset (disabled) |

### Linux keep-awake without a login session

When the gateway runs as a lingering systemd user service, polkit may require
interactive authentication for `systemd-inhibit`. If logind denies the request,
the host can still suspend during a turn. An administrator can opt in by saving
the rule below as `/etc/polkit-1/rules.d/50-ferngeist-inhibit.rules`. Replace
`GATEWAY_USER` with the Linux username running `ferngeist-gateway.service`.
The rule grants these two inhibitor permissions to every process running as that
user. Remove the file to revoke the grant. See the [polkit rules reference].

```javascript
polkit.addRule(function(action, subject) {
    if (subject.user === "GATEWAY_USER" &&
        (action.id === "org.freedesktop.login1.inhibit-block-sleep" ||
         action.id === "org.freedesktop.login1.inhibit-block-idle")) {
        return polkit.Result.YES;
    }
});
```

Run this check as the gateway user, without `sudo`. It requests the same lock
from a transient user service and releases it immediately. Exit status 0
confirms the request was authorized.

```sh
systemd-run --user --wait --pipe --collect -- systemd-inhibit \
  --what=idle:sleep --mode=block --who=ferngeist-check \
  --why='Verify keep-awake authorization' true
```

With the gateway user logged out of the desktop, start a remote turn that runs
for at least 30 seconds. Run `systemd-inhibit --list` from another session and
look for `ferngeist-gateway` holding a `block` lock for `sleep` and `idle`.
The entry should disappear within 30 seconds after all turns finish.

[polkit rules reference]: https://polkit.pages.freedesktop.org/polkit/polkit.8.html

## Update settings

| Variable | Purpose | Default |
|---|---|---|
| `FERNGEIST_GATEWAY_UPDATE_CHECK_ENABLED` | Check GitHub Releases for a newer stable version at startup and on an interval; push an update-available notification to paired devices. Set to `0`/`false` to disable (package-manager builds should disable it) | `true` |
| `FERNGEIST_GATEWAY_UPDATE_CHECK_INTERVAL_SECONDS` | Seconds between update checks | `86400` (24h) |

## Pairing controls

| Variable | Purpose |
|---|---|
| `FERNGEIST_GATEWAY_PAIRING_ARM_TTL_SECONDS` | How long a locally approved pairing stays valid |
| `FERNGEIST_GATEWAY_PAIRING_MAX_ATTEMPTS` | Max failed pairing attempts before lockout |
| `FERNGEIST_GATEWAY_PAIRING_LOCKOUT_SECONDS` | Lockout duration after too many failures |
| `FERNGEIST_GATEWAY_PAIRING_START_REFILL_SECONDS` | Rate limit refill for pairing start |
| `FERNGEIST_GATEWAY_PAIRING_COMPLETE_REFILL_SECONDS` | Rate limit refill for pairing complete |
| `FERNGEIST_GATEWAY_PAIRING_BURST_PER_IP` | Per-IP burst limit |
| `FERNGEIST_GATEWAY_PAIRING_BURST_GLOBAL` | Global burst limit |

## npm agents

Registry agents published on npm (claude-acp, codex-acp, pi-acp, ...) are
installed once into `<managed bin dir>/npm/<package>@<version>` and launched
directly with the runtime `FERNGEIST_GATEWAY_JS_RUNTIME` picks, instead of
through `npm exec`. The `npm exec` wrapper is a second node process that idles
for the agent's whole life and re-checks the package on every launch. Measured
on claude-acp: an idle agent drops from 227 MB to 119 MB on node and 74 MB on
bun, and it answers `initialize` in ~110–200 ms instead of 0.4–1.4 s.

- For a new agent version the gateway runs `npm install` in the background.
  Until it finishes, connect returns `503 agent_installing` (see
  [api.md](api.md)) and project listing launches through `npm exec`. A failed
  install is logged, and the agent launches through `npm exec` while later
  launches retry the install.
- Only exact-version packages are installed (the registry pins versions). On
  startup the daemon removes all but the newest install of each package and any
  install that was interrupted.
- `npm` must be on `PATH` to install, and the chosen runtime to launch. When
  neither bun nor node is found, or with `FERNGEIST_GATEWAY_JS_RUNTIME=npm`, the
  agent launches through `npm exec` as before.
- Agents are built and tested on node. If one misbehaves under bun, set
  `FERNGEIST_GATEWAY_JS_RUNTIME=node`.
- Unlike `npm exec`, a direct launch does not put the package's
  `node_modules/.bin` on `PATH` or set `npm_*` variables.

## Binary agents

Registry agents shipped as binaries are downloaded into
`<managed bin dir>/<agent id>/`. On startup the daemon removes versions older
than the last one used, and any interrupted download.

## Notes

- `daemon install` registers the extracted binary as a background service.
- `daemon install --lan` listens on `0.0.0.0` and enables LAN access (default is
  localhost-only). `--host 0.0.0.0` is the explicit equivalent.
- `daemon install --keep-settings` reuses the options of the existing install
  (the other flags then only apply to a first install); package upgrades use it.
- On Linux, `daemon install` rewrites `config/daemon.env` every time. Put custom
  variables (for example `FERNGEIST_GATEWAY_TAILSCALE_AUTH_KEY`) in
  `config/daemon.override.env` next to it: the unit loads it after `daemon.env`
  (so it wins) and it is never overwritten.
- `daemon install --remote` (or `daemon run --remote`) writes
  `FERNGEIST_GATEWAY_TAILSCALE_MODE=auto` into the service environment. See
  [docs/remote-access.md](docs/remote-access.md).
- `PUBLIC_BASE_URL` should match the URL clients use to reach the gateway.
- In public mode, proof-of-possession is required unless legacy bearer credentials are explicitly enabled.
- Custom agents (registered by a paired client or with `ferngeist-gateway agents add`) run as the same OS user as the daemon, so pairing is equivalent to shell access for that user. A gateway holds at most 50 custom agents. v1 has **no kill switch** — no setting disables custom-agent registration, so gate it by controlling who can pair (or stop the daemon). Embedded and registry agents are unaffected.
- Push notifications need no configuration. The gateway delivers them over Web Push, signed with a VAPID key it generates on first boot and keeps in its state database; clients subscribe through UnifiedPush or a browser (see the API docs). Deleting the state database changes the key, and every client must subscribe again.
- `FERNGEIST_GATEWAY_FRAME_LOG` is a debugging aid and captures **raw ACP conversation data** — including tool output, file diffs, and potentially secrets — in plaintext on disk (one file per agent, `<agent>-agent.log` in the log directory). Use it only for local debugging and do not enable it in shared deployments. Frame files are written with `0600` permissions.
- Exact defaults can vary by platform and release build.
