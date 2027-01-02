# Architecture

Ferngeist Gateway is a self-hosted backend for ACP-compatible agents.

Its main job is to expose ACP agents through a unified WebSocket API. It discovers supported agents, launches them when needed, manages pairing so clients can talk to them through one authenticated endpoint, and keeps agents alive across WebSocket disconnections with resilient sessions, push notification wake-up, and seamless reconnection.

## Main parts

- `cmd/ferngeist` — CLI entrypoint for daemon, pairing, and device management
- `internal/api` — public and admin HTTP APIs, WebSocket bridge, session handlers
- `internal/push` — platform-neutral push dispatcher with pluggable delivery providers (Web Push)
- `internal/pairing` — pairing flow and device credentials
- `internal/runtime` — agent process launching, the per-runtime log ring buffer, and persisted failure records. The supervisor does not own the process: `Launch` hands the caller a `*exec.Cmd` plus its pipes, the caller reports the exit back with `RecordExit`, and there is no automatic restart.
- `internal/session` — resilient session domain: session lifecycle, the stdio pump, agent process ownership (a session owns the `*exec.Cmd` it launched), attach tokens, and inbound diagnostics
- `internal/turns` — the `GET /v1/turns` wire shape, the outcome classification of a finished prompt reply, and the daemon-wide in-memory store of finished outcomes (no project imports)
- `internal/catalog` — supported agent discovery and validation
- `internal/harness` — per-agent harness profiles: the non-ACP behaviours that the registry and protocol do not describe, keyed by catalog agent id. An agent with no profile behaves like a plain ACP agent.
- `internal/registry` — ACP registry fetch and cache
- `internal/storage` — SQLite persistence (sessions, pairings, runtimes, push tokens, gateway identity, inbound diagnostics)
- `internal/discovery` — LAN advertising via mDNS
- `internal/config` — configuration and persisted settings
- `internal/caffeine` — holds an OS sleep inhibitor while the daemon reports a running turn (no project imports)
- `internal/daemon` — wiring and startup reconciliation
- `internal/remote` — Tailscale adapter (CLI or embedded tsnet), funnel/serve provisioning, domain types (`Result`, `ErrAuthRequired`, `RemoteSetupSnapshot`), and the provisioning lifecycle (`Access`): retry loop, public URL persistence, paired-device notifications, and auth-pending state for the status API
- `internal/adminclient` — typed HTTP client for the admin API (used by `daemon status` and `daemon install`)
- `internal/service` — background-service management per platform: install, start/stop/restart, status and uninstall, plus the per-platform paths the daemon's state lives under

## Harness profiles

ACP describes the protocol, not the harness behind it. `internal/harness` holds gateway-side deviations for known harnesses, keyed by catalog agent id; an agent with no profile is a plain ACP agent, and quota providers, icons and logos stay catalog metadata rather than profiles. A profile carries three kinds of deviation. `TurnFinished` runs after the agent answers a `session/prompt`, from any connection generation, on a bounded per-session worker off the drain loop; cancellation drops pending work and stops the worker after its current hook. The Claude Agent profile relabels the chat's transcript so Claude Code's `/resume` picker lists it. The picker hides a chat whose transcript's first `entrypoint` is an Agent SDK one, and headless Claude Code always records one, so the hook rewrites that first value to `"cli"` padded with spaces to the same byte length; Claude Code only appends to a live transcript, so the in-place overwrite cannot collide with its writes. `Sessions` answers for chats the harness's ACP adapter leaves out of `session/list`: the Hermes profile reads its read-only session store for the chats its CLI, TUI, desktop and web clients created, and registers a deferred `BeforeDelivery` transform (see [Agent extensions](#agent-extensions)) that appends them to the reply's final page. Hermes's owner resumes those rows on `session/load`, so the merged entries are real sessions, not a display-only list. `Extensions` is that transform registry itself — the payload rewrites a profile supplies, today only Hermes's list merge. `internal/daemon` injects the profile resolver during composition. Each gateway session resolves its profile once using the environment and working directory of its launched agent.

## Agent extensions

`internal/agentext` owns the agent-independent extension seam: a registration names one exact direction, message kind, method and stage, and the session runs matching transformers without method-specific pump branches. Harness profiles are the only supplier of registrations; `internal/daemon` injects the profile lookup and one shared 16 MiB budget, and the session builds an immutable, validated set from the launched process before starting the pump.

`BeforeState` runs inline on the goroutine that owns the frame, before the pump's canonical stages (request ids, ACP state, turn outcome, load recovery, delivery). The pump reparses the effective frame once after the chain, so a transformed `cwd`, prompt `stopReason`/`usage` or notification body is what the canonical stages see; an extension never records an outcome itself. Callbacks receive owned JSON bodies plus identity and selector metadata, never request ids or process handles, and a panic is recovered at the callback boundary.

A failed chain rolls back to the body from before the whole chain. `KeepOriginal` forwards it; `Reject` answers a request with JSON-RPC `-32603 Gateway extension failed`, or closes the rejected notification's or reply's current connection generation, never a successor's. A stale reply still finishes canonical bookkeeping and follows the ordinary correlation tail, so its client hears `_ferngeist/turn_ended` instead of the rejected body.

`BeforeDelivery` runs on a correlated reply after canonical processing and changes only what the client sees. The request's effective params are retained from the request under the same budget and handed to matching registrations; when they could not be retained, presentation is skipped (or rejected, per policy) rather than given invented empty params. A prepared delivery is queued only while the asking connection generation is still current, checked again after a deferred callback. Inline chains run on the stdout goroutine; deferred chains use the bounded worker pool, so a later frame may overtake a held reply. A deferred registration must declare `IndependentReply`, and the client correlates the reply by its JSON-RPC id. The Hermes `session/list` augmentation is the production registration: deferred, independent, `KeepOriginal`, final-page-only, and it preserves the agent's rows and cursor.

## Resilient gateway sessions

Every connection creates a persistent gateway session with:

- **StdioPump** — a long-lived goroutine that drains agent stdout and forwards frames to the WebSocket when a client is attached. When no client is connected, session updates are buffered for recovery while turn detection and logging continue. The pump owns the pipe lifecycle and runs independently of WebSocket connectivity.
- **Agent process ownership** — connecting starts the agent, so the session owns the `*exec.Cmd` it launched directly: it drains stdout, writes stdin, waits for the process, and stops it on close. A session and its runtime are 1:1 — there is no pipe lease and no exit-callback registry. The runtime record is only diagnostics (status, log ring, failure records); the session reports the exit to it with `RecordExit`.

> A **device may run multiple sessions for the same agent concurrently** — one
> session per runtime/process — so a background chat (agent mid-turn, client
> disconnected) can coexist with a foreground chat against a separate process of
> the same agent. Every successful `POST /v1/agents/{agentId}/connect` launches a
> fresh process and session. Per-session close stops that session's own process;
> per-agent stop closes every session for the agent. The supervisor never
> auto-restarts a process: a crash is reported and the session is reclaimed.
>
> "Fresh" does not mean cold: once a process launched without caller env
> overrides answers `initialize`, the
> supervisor pre-boots one spare process of that agent (`internal/runtime/spare.go`),
> unlisted until claimed, and the next connect takes it instead of spawning.
> Waiting for that answer keeps two processes from running an agent's first-run
> setup at once, which crashes OpenCode while it creates or migrates its database.
> The spare runs on the daemon environment, the same environment a cold launch
> without overrides would get.
> Agent startup is 300–900ms of a cold connect; a booted spare answers
> `initialize` in a few ms. The spare has never seen a client, so the contract
> is unchanged. A spare is dropped when its launch command or args no longer
> match the catalog, when it dies while idle, after 2 idle minutes, and on
> daemon shutdown. None is started with under 2 GB of memory free.
- **Push notifications** — when the pump detects a notable event (turn complete, permission request, agent error, or live progress) — or the runtime crashes — it emits a platform-neutral notification through the push dispatcher, which delivers it over Web Push to the subscription the device registered. Pushes fire **regardless of whether a client is attached**: the gateway can't tell whether the app is foregrounded or backgrounded (only whether a socket is attached, a poor proxy), so the client decides — it suppresses the notification for a chat already on screen and posts it otherwise, including when the push wakes a killed app. The client reconnects and calls `session/load` on the agent for context restoration. Turn status is separate from this wake-up path: a client subscribed to `GET /v1/turns/stream` receives changes live, so a push is only a hint for a client that is not streaming.
- **Instructions** — `internal/session/instructions.go` gets text to an agent in `<ferngeist-instructions>` tags: in the system prompt of each ACP session it opens, or in the session's first prompt when the agent does not advertise `sessionCapabilities.systemPrompt`. Every such block, the gateway's or a client's, is kept out of the chunks, replayed prompts and titles clients receive.
- **Turn summaries** — the instructions ask the agent to end every turn with a tagged one-sentence summary (wording in `internal/push/summary.go`). A pipeline stage before the update numbering (`internal/session/turn_summary.go`) removes instructions and summaries from the stream, and the turn-complete push uses the latest summary as its body.
- **Inbound diagnostics** — client-to-agent frames are logged asynchronously to SQLite via a buffered channel (non-blocking, dropped on overflow with counter).
- **Turn status** — `GET /v1/turns` reads running prompts and the human input they wait on from each pump's pending requests at snapshot time; only finished outcomes are stored, in `internal/turns`, so they outlive the session and process. A prompt reply records its outcome (after the swallowed-failure rewrite), a crash records `failed` and a close, stop, restart or reap records `cancelled` for prompts still running. The store is memory-only; a daemon restart clears it. `GET /v1/turns/stream` serves that same snapshot and then every change over a WebSocket: a per-daemon `turns.Feed` re-samples it when a mutation site signals, coalesces changes on a 100 ms window with a 30 s backstop, and pushes each difference to subscribed clients.
- **ACP session/close** — before stopping the runtime on session close, the gateway sends a `session/close` JSON-RPC request to the agent if it advertised `sessionCapabilities.close` during initialize. The mock agent supports this for testing.

The pump buffers each ACP session's `session/update` history (bounded: 8 MiB, and beyond that up to 64 MiB shared by the agent process's sessions that were loaded with a tail; trimmed from the oldest end to a turn boundary) so a reconnect can be restored. On WebSocket disconnect:
1. The pump continues running and buffers session updates for recovery; it cannot deliver live frames to a detached client.
2. On notable events (turn complete, permission request, agent error, agent crash, or live progress), a push notification is dispatched. Pushes also fire while a client is attached — the client suppresses foreground notifications — so disconnection is not what gates them.
3. The client reconnects and calls `session/load` on the agent. If the agent rejects the duplicate as already loaded — it still holds the session — the gateway restores it itself: an explicit `_ferngeist/resumed` notification, then the buffered history, then a synthesized `session/load` success. The signal tells the client that the restore came from the gateway, not the agent (see [docs/api.md](api.md#acp-bridge)).
4. Or the client sends a catch-up `session/resume` naming the last update number it holds. Every buffered update carries a per-session `ferngeist/seq` under a per-pump epoch, numbered and queued under the pump's client lock so the gateway can answer the resume itself with exactly the updates after that number. Any gap it cannot fill sends the client back to `session/load`.

**Tail loading** (`internal/session/load_tail.go`) keeps a slow link from holding up a long transcript. The client opts in on `session/load`. The replay streams as always; when the agent's reply arrives, the pump weighs the replay updates still in the client's queue against the newest turns, and if they are larger replaces them with a reset and those turns. The comparison needs the queue to hold exactly what is unsent, so the client writer takes one frame at a time. A backlog that is bound to be dropped is held back instead of sent (`internal/session/replay_hold.go`), except for one update every 3 seconds: the app gives up on a load after 10 seconds without one. Older turns are paged from the buffer with `_ferngeist/history`. An accepted tail load replaces the session's buffered history, which the replay repeats, but only if the agent did replay. An identical repeat of a load in flight takes it over instead of reaching the agent. Where two loads do overlap, the gateway assumes the agent runs them in turn and reports the top of the history as a gap, since it cannot tell where one replay ends.

A disconnected session is reaped after `FERNGEIST_GATEWAY_SESSION_MAX_DISCONNECTED_SECONDS` measured from its last disconnect or agent output, extended to 24 hours while the agent waits on an unanswered client request. A running turn with no such request uses the normal silence bound, so a stalled prompt cannot retain a session slot and sleep inhibitor for a whole day.

## Session lifecycle

1. `POST /v1/agents/{agentId}/connect` → agent process launched, session created, connect descriptor with sessionId and attachToken returned
2. `GET /v1/acp/{runtimeId}?sessionId=<id>&attachToken=<token>` → initial WebSocket connect
3. ACP messages flow bidirectionally via pump + proxy
4. WebSocket disconnects → pump keeps running, session → `disconnected`
5. `POST /v1/sessions/{id}/resume` → new attach token minted
6. `GET /v1/acp/{runtimeId}?sessionId=&attachToken=` → sets pump client, live proxying resumes (client calls `session/load` on agent for context)
7. `DELETE /v1/sessions/{id}` → mark `closing`, stop pump, send ACP `session/close`, stop the session's agent process (2s graceful timeout), delete from storage

### Session close ordering

1. Mark session status `closing` in SQLite
2. Stop the stdio pump (context cancellation), recording prompts still running as `cancelled`
3. Remove the session from the in-memory registry so the exit watcher reclaims nothing
4. If the agent advertised `sessionCapabilities.close`, send `{"jsonrpc":"2.0","method":"session/close",...}` to stdin
5. Stop the agent process the session owns, marking the exit intentional (2-second graceful timeout, then kill)
6. Delete session record from SQLite

## Data flow

1. A client pairs with the gateway.
2. The gateway stores device credentials.
3. The client requests an ACP agent through the API.
4. The gateway launches or connects to the target agent.
5. ACP traffic is bridged over WebSocket through a single authenticated endpoint.
6. The bridge survives WebSocket disconnection via the stdio pump + push notification wake-up.

## Push notifications

The push subsystem is split into a **platform-neutral core** and **pluggable
delivery providers** so the gateway can back any Ferngeist client, not just
Android. The session layer never speaks a wire format — it emits a neutral
`push.Notification` and the dispatcher routes it to the right provider by the
device's registered platform.

- `internal/push/service.go` defines:
  - `Notification` — the semantic event (title, body, category, and optional
    deep-link fields `serverId`/`sessionId`/`cwd`), free of any transport detail.
  - `PushService` with `Notify(ctx, deviceID, Notification)` — the gateway-facing
    entry point.
  - `Provider` with `Send(ctx, token, Notification)` — a per-platform transport,
    and the `ErrTokenUnregistered` sentinel a provider returns for dead tokens.
- `internal/push/dispatcher.go` provides `Dispatcher` (the `PushService`):
  - Resolves the device's `(token, platform)` from the `device_push_tokens` table.
  - Skips silently when the device has no token, or no provider is registered for
    its platform.
  - Routes delivery to the platform's `Provider`.
  - **Owns dead-token eviction** (platform-neutral): on `ErrTokenUnregistered` it
    deletes the token so it is not retried. Only genuine retryable failures are
    returned to the caller.
- `internal/push/webpush.go` provides `WebPushProvider`, the only transport,
  registered for the `webpush` platform:
  - Sends Web Push (RFC 8030) encrypted end to end (RFC 8291) and signed with
    the gateway's VAPID key (RFC 8292), generated on first boot and persisted in
    the `vapid_keys` table. It needs no third-party credentials; the endpoint
    the client registered decides the route (FCM via UnifiedPush's embedded
    distributor, a UnifiedPush distributor such as ntfy, or a browser push
    service), and only the client can decrypt.
  - Sends data only: the client posts the notification and picks its channel.
    `progress` goes out at normal urgency with a short TTL and a per-chat
    `Topic`; everything else at high urgency.
  - Reports `ErrTokenUnregistered` on `404`/`410`, and for a stored token that
    is not a subscription.
  - Is store-free — token lookup and eviction live in the dispatcher.
- The session calls `PushSvc.Notify` (10-second context timeout) on each notable
  event, **regardless of client attachment** — the client suppresses foreground
  notifications, a foreground/background distinction the gateway can't make.
  Delivery is dispatched on its own goroutine so a slow provider never stalls the
  stdout drain loop (and the attached client's live stream). The crash push fires
  only on a genuine, unexpected exit — an intentional Close or reaper expiry marks
  the session `closing` first, so it is not reported as a crash. `Config.PushSvc`
  is nil-able (when nil, push is disabled). The neutral `Notification` carries the
  gateway's `gatewayId` as `serverId` for deep-linking.
- **Live progress** — the pump parses each agent stdout line for ACP
  `session/update` frames with a `tool_call` or `tool_call_update` discriminator
  and, while a prompt for that chat is running, emits a `progress` push so a
  phone user sees the agent working mid-turn. (`session/load` replays past tool
  calls and plans in the same shape, so updates outside a prompt or during a
  load are ignored.) Only a call that starts running (`in_progress`) pushes; a
  finished one never does. The text is a verb derived from the call's `kind`
  (e.g. "Running a command"), after the `in_progress` entry of the agent's
  latest `plan` update in this turn when there is one; the push then also
  carries the position in the plan. `FERNGEIST_GATEWAY_TURN_SUMMARIES=0` leaves
  only the verbs. Pushes are throttled per chat to one per
  `FERNGEIST_GATEWAY_PROGRESS_INTERVAL_SECONDS` (default 15s); the latest one
  held back goes out when the interval ends, with the plan step current at that
  moment. A repeat of the previous push is dropped until 130 seconds have
  passed, because the app removes a progress card after 2 minutes.
- `GET /v1/devices/push-config` hands clients the VAPID public key, and
  `POST /v1/devices/push-token` stores a device's subscription as its token
  (platform `webpush`) in SQLite. The interface only sends; registration is via
  the API.

Web Push already covers Android (UnifiedPush) and browsers. A platform it cannot
reach — a native iOS app, whose APNs does not accept Web Push — is additive:
implement another `Provider` and register it under its platform key in the
daemon. Neither the dispatcher nor the session layer changes.

## Workspace browsing

The gateway exposes **read-only** views into the code the agent is working on
(files, file lists, git status, diff, history and refs) so a phone client can
inspect the project without an editor. The anchor is the **project directory
the client opened in the agent**: the session's ACP state records the ACP
`session/new` request's `params.cwd` inbound (and re-captures it from
`session/load`, which Ferngeist sends when resuming a session) in
`internal/session/acpstate.go`, holds it under the same lock as the ACP session
id, and surfaces it via `RuntimeSession.WorkingDir(runtimeID)`
(`internal/session/lifecycle.go`). This is deliberately **not** the launch
working directory — PATH-resolved agents run in the gateway's own cwd, which is
not the project.

Session-free project routes (`/v1/projects/git/{status,diff,log,refs}`,
and `/v1/projects/git/commits/{sha}`) share these handlers
and payloads. An explicit route wrapper selects `workspace.CheckoutRoot`
instead of the session resolver. Exactly one absolute `cwd` selects a non-bare
checkout root, including a linked worktree; symlinks are canonicalized before
checking root identity and confining diff paths. Subdirectories and conflicting
selectors are rejected. The runtime file-list route keeps `acpSessionId`
selection and rejects `cwd`; project routes take `cwd` and reject
`acpSessionId`. No process is started or required.
A paired client with `read` and `control` scopes may select any checkout
readable by the gateway OS user. Git may consult that checkout's configuration.

File contents are served only by `GET /v1/files?path=<absolute>`
(`internal/api/files.go`, raw bytes, `read`+`control`); see docs/api.md.

The workspace handlers live in `internal/api/workspace.go`. Runtime file
listing requires `read`. Project Git browsing also requires `control`. The Git
payloads reuse the ACP **v1** schema types vendored in
`github.com/coder/acp-go-sdk` (package `acp`) so the Ferngeist client can decode
them with SDK types it already has:

- `GET /v1/runtimes/{id}/files/list` — the tracked and untracked, non-ignored
  paths under the project directory (`git ls-files -z --cached --others
  --exclude-standard`), sorted and deduplicated, capped at 50,000 and gzipped
  on request. Lets a client resolve the bare file names an agent writes out.
- `GET /v1/projects/git/status?cwd=<checkout-root>` — `git -C <cwd> status --porcelain=v2 --branch`,
  enriched with per-file line counts (`git diff HEAD --numstat`, covering the
  whole HEAD → working-tree delta so staged + unstaged edits count together;
  a `--cached` fallback covers repos with no HEAD commit) and raw line counts
  for untracked files, plus a `staged` flag (the index side, `X`, of the
  porcelain `XY` pair; false for unmerged and untracked entries). Has **no ACP
  equivalent**; the shape is gateway-defined and documented as such.
- `GET /v1/projects/git/diff?cwd=<checkout-root>&path=<rel>` — always returns
  `acp.ToolCallContentDiff` (`path`/`oldText`/`newText`/`type:"diff"`): a single
  object with `?path=`, otherwise a JSON array with one entry per changed file.
  `oldText` comes from the Git blob at `HEAD:<path>`, `newText` from the working copy.
  This replaced the old raw unified-patch shape (`{path?,diff}`) — a breaking
  change coordinated with the client. The whole-tree array covers the same file
  set as `/git/status` (staged, unstaged, and untracked files), each compared
  against `HEAD`; `oldText` is present only when the file exists in `HEAD`, so
  new/untracked files and files renamed within the working tree have it
  omitted. Committed history beyond `HEAD` is not included.
- `GET /v1/projects/git/log?cwd=<checkout-root>&head=<sha>&skip=<n>&limit=<n>` — paged commit
  history, newest first, with per-commit refs and `pushed`, the walk's `total`,
  and `baseCommit` (a managed worktree's base or a plain checkout's branch
  start). `compare=<ref>` restricts the walk to `<ref>..HEAD`; `beyond=<n>`
  also returns the target's own tip commits.
- `GET /v1/projects/git/commits/{sha}?cwd=<checkout-root>` — the files a commit changed under
  the project directory, compared with its first parent.
- `GET /v1/projects/git/refs?cwd=<checkout-root>` — local branches, `origin/*` refs and tags
  for the compare picker, plus a `default` labelling hint.

`compare=<ref>` on `/git/status`, `/git/diff` and `/git/log` points them at
another ref's tip — a two-dot comparison with the working tree included —
instead of `HEAD` or the managed worktree's base.

**Path confinement.** `resolveWithinRoot` rejects any path that escapes the
project directory: absolute paths, `..` traversal, and symlink escapes (both the
root and the resolved target are `EvalSymlinks`-checked). Rejections are `400`.
Runtimes are gateway-global resources (the same model as `handleRuntimeLogs`), so
the file-list route has no per-device runtime ownership; the project Git routes
are selected by `cwd` alone.

**Git.** Every invocation is `git -C <cwd> <subcommand>` under a 15-second
context timeout (the server `WriteTimeout` is 20s), so a locked or hanging repo
cannot stall a handler. Missing `git` or a non-repository cwd returns `422`. No
Go git library is used; read-only only — no `add`/`commit`, no file writes.

## Inbound diagnostics

Client-to-agent messages are recorded for debugging/audit. Direction is always client→agent. Never replayed. Written to SQLite `session_inbound_log` table asynchronously via a buffered channel (256 entries). Non-blocking send — if the channel is full, the frame is dropped and a counter is incremented. The hot path never blocks on I/O.

## Attach tokens

Single-use, short-lived (5-minute TTL) nonces used to prove ownership of a session at WebSocket connect time. Minted on session creation and resume. Consumed on first WebSocket connect. 64 hex characters (32 random bytes). Stored in memory only (not persisted to SQLite). The token service lives in `internal/session`.


## Cleanup

`internal/cleanup` runs all routine cleanup. Each service registers its own handlers with a `cleanup.Runner` when it is constructed, and `internal/daemon` decides when they run.

Startup handlers run once, before any agent launches, to clear what the previous daemon left behind. All sessions in `active` or `disconnected` status are transitioned to `failed` in SQLite, since their backing processes are gone, old npm and binary agent installs are removed, and records of deleted worktrees are forgotten. They run in registration order and must not depend on each other.

Periodic handlers run every 30 seconds: disconnected sessions past their grace period, attach tokens, pairing challenges and credentials, rate-limit buckets and lockouts, proof nonces, and stopped runtime records. Size caps on those maps are still enforced by their owners on insert.

## Background service

`internal/service` registers the daemon with the host's service manager. One
invariant holds on every platform: **the daemon runs in the installing user's
context** — their account, their home, their session — because everything it
does depends on that context. Agents resolve from the user's `PATH` and run on
the `bun`/`node` found there, with the ones it installs itself living in its
own `managed-bin` directory under their home. It reads and writes those agents'
credential and config stores (Claude Code's `~/.claude`, Hermes's `~/.hermes`),
and captures the session's `cwd` as the workspace root.

What varies is how each platform keeps that context alive at boot, so the
mechanisms differ on purpose:

- **systemd** — a user unit under `~/.config/systemd/user`, kept alive across
  logins by lingering, which `daemon install` enables best-effort
  (`loginctl enable-linger`) and reminds the operator about when polkit refuses.
  The unit sets `OOMPolicy=continue`, so an agent the kernel kills for memory
  ends that agent rather than restarting the gateway. The unit is written by
  `daemon install` only, so an existing install picks this up on
  `daemon install --keep-settings`.
- **OpenRC** — a system runscript in `/etc/init.d` with `command_user`, because
  OpenRC has no linger equivalent. This is the one platform where install and
  the lifecycle commands need sudo. OpenRC 0.60+ user services exist but are
  session-bound; their boot-persistent form is a system `user.$USER` service,
  so it needs root anyway.
- **macOS** — a LaunchAgent in the `gui/$UID` domain, so it starts at login and
  keeps access to the login Keychain.
- **Windows** — a Task Scheduler task with a logon trigger, running as the user
  with `InteractiveToken` and `LeastPrivilege`. A Windows service would need
  either `LocalSystem`, which cannot read per-user DPAPI secrets or the user's
  `%LOCALAPPDATA%` toolchain, or a stored account password.
- **Android/Termux** — no service manager, so the daemon is started by hand.

Two consequences follow. The system-level service managers (`systemctl` without
`--user`, `launchctl` on `system/` or a LaunchDaemon) are not a stricter version
of this model — they would move the daemon out of the user's session, which on
macOS and Windows breaks the credentials its agents need. And because OpenRC
has no user-manager equivalent, its lifecycle commands take sudo while
systemd's, macOS's and Windows's do not; that asymmetry is the price of running
as a user at boot, not an unfinished port.

## Remote access provisioning

The gateway can expose itself over the internet via Tailscale Funnel (or a
manual tunnel/proxy). Provisioning lives in one package:

- **`internal/remote`** — one package with two roles. The adapter layer:
  `Provisioner` detects whether to use the host Tailscale CLI or an embedded
  tsnet node, runs funnel or serve, and returns a `Result` with the stable
  public URL. It defines the domain types: `Result` (mode + URL),
  `ErrAuthRequired` (interactive login pending), and `RemoteSetupSnapshot`
  (status API payload, including pending, failed, and ready states). The lifecycle manager, `Access`, wraps a
  `ProvisionFunc` (the seam the daemon injects), owns the provisioning
  snapshot (`atomic.Pointer`), persists the public URL to SQLite, and
  notifies paired devices via push. On interactive Tailscale login, the
  module's internal `loginHook` stores the auth URL so `daemon status` can
  surface it while the node stays alive for the human. `Start(ctx, onURL)`
  owns the retry loop (15s intervals for transient tailnet-settings errors)
  and hands the live URL to `onURL` on success; `URL()` exposes it, and
  `Close()` stops the loop and closes the provisioned result.

- **`internal/daemon`** — wiring only. On `--remote`, it creates
  `remote.Access` with the real `remoteProvision` closure, provisions
  synchronously when an auth key makes login non-interactive, and otherwise
  calls `Start()` so the background retry loop runs. The status API reads
  `Access.Snapshot()` to report `AUTH REQUIRED` / `SETUP NEEDED` /
  `PUBLIC URL` to `daemon status`.

The snapshot flows one way: `Access` writes, `api` reads for the status
endpoint. No package reaches into another's snapshot state.

## Notes

- Agent support comes from the ACP registry plus local helper adapters.
- The installer owns registry binary downloads for the daemon's lifetime.
  Launch requests start or poll acquisition, and project listings use files
  from completed installs. The installer stages downloads and extraction on
  the managed filesystem and publishes each completed binary with a rename.
- The gateway installs npm-distributed agents once to launch them on bun or node directly instead of through `npm exec` (`internal/acquire/npm.go`, see [docs/configuration.md](configuration.md#npm-agents)).
- The Ferngeist Android app uses this service as its backend.
- See [docs/api.md](api.md) for the full API surface, including session endpoints and push token registration.
