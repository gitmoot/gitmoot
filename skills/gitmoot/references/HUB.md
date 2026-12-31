# The hub API (#2710)

One gitmoot runs the org: one database, one daemon. The hub is how gitmoot on
another machine reaches it. Off by default.

## Who can call it

A request is served only when all of these hold:

1. It arrives on the `[hub]` listen address, which must be a Tailscale address.
   The daemon refuses any other address, including `0.0.0.0`, so the hub can
   never listen on a public interface by mistake.
2. The peer address is a Tailscale address (`100.64.0.0/10` or
   `fd7a:115c:a1e0::/48`).
3. TLS 1.3 with a client certificate signed by the hub's own certificate
   authority. A certificate from any other authority fails the handshake.
4. The certificate's SHA-256 fingerprint belongs to a machine added with
   `gitmoot hub machine add` that is not revoked and not expired. Revocation is
   checked on every request, so it applies to connections already open.
5. The request acts as one of that machine's roles, and the role is still in
   the org config. A machine with one role uses it; a machine with several
   names one in the `X-Gitmoot-Role` header.

A host firewall in front of the port that admits only fleet machines is
recommended, but the mutual TLS check above is the real gate.

## Configure

```toml
[hub]
listen = "100.106.218.88:7711"          # this machine's Tailscale address
advertise = ["dev2306.tailnet.ts.net"]   # optional extra names in the server certificate
allow = ["messages", "notifications"]    # optional; this is the default
```

The daemon reads `[hub]` at start; a change needs a restart, not a SIGHUP. A hub
that cannot start (a bad address, a port in use) is logged as `hub: not
started: ...` and the daemon carries on without it.

The authority is created on first use under `<home>/hub/ca/` (`ca.pem`, and
`ca.key` with mode 600). The daemon refuses a key other users can read. Back up
that directory: losing it invalidates every machine's certificate.

## Machines

```sh
gitmoot hub machine add mac-studio --role mac-studio --out ./mac-studio-certs   # --days 365 by default, at most 1095
gitmoot hub machine ls [--all] [--json]
gitmoot hub machine revoke mac-studio
```

`add` checks the roles exist, issues a certificate, and writes `ca.pem`,
`NAME.crt` and `NAME.key` (mode 600) into `--out`, which must be new or empty.
The private key exists only in that directory: copy the three files to the
machine, then delete them here. One unrevoked machine per name; to replace a
certificate, revoke the machine and add it again.

## Endpoints

All responses are JSON; errors are `{"error": "..."}`. Message objects have the
same fields as the JSON output of the matching `message` command.

### Endpoint groups: `[hub] allow`

Every endpoint belongs to one group, and the hub serves a group only when it
is in `[hub] allow`. The check runs on every request, after authentication
and before any handler, so a refused request has no effect. It is refused
with 403 naming the group.

| Group | Paths |
|---|---|
| `messages` | `/v1/messages`, `/v1/messages/...` |
| `notifications` | `/v1/notifications/...`: claiming the caller role's own mail |
| `org` | `/v1/org/...` |
| `tasks` | `/v1/tasks`, `/v1/tasks/...` |
| `reviews` | `/v1/reviews`, `/v1/reviews/...` |
| `campaigns` | `/v1/campaigns`, `/v1/notes`, `/v1/notes/...` |

- The default is `["messages", "notifications"]`: messaging, plus the claims a
  remote seat needs to receive its own mail. `allow = []` leaves only
  `/v1/whoami`.
- One machine can have its own list. It replaces `[hub] allow` for that machine
  only, so one machine can get more, or less, than the others:

  ```toml
  [hub.machines.mac-studio]   # the NAME given to `hub machine add`
  allow = ["messages", "notifications", "org", "reviews", "campaigns"]
  ```
- `/v1/whoami` is always served and reports the allowed groups.
- A path that belongs to no group gets 404.
- A path that is not clean, or contains any percent-escape, gets 400, so no
  spelling of a path can be checked as one group and routed as another. No
  endpoint needs an escape: the `pr show` ref travels in the query.

| Method and path | Same as |
|---|---|
| `GET /v1/whoami` | the machine, the acting role, the machine's roles and `allow` |
| `GET /v1/messages?before=ID&limit=N` | `message inbox` (limit 1-100, default 20) |
| `GET /v1/messages/{id}` | `message show ID` |
| `GET /v1/messages/{id}?thread=1&before=ID&limit=N` | `message show ID --thread` |
| `POST /v1/messages` `{"to", "body", "campaign"?, "urgent"?, "fyi"?}` | `message send TO BODY [--campaign ID] [--urgent\|--fyi]` |
| `POST /v1/messages/{id}/reply` `{"body", "urgent"?, "fyi"?}` | `message reply ID BODY [--urgent\|--fyi]` |
| `POST /v1/messages/{id}/handoff` `{"action", "text"?, "until"?}` | `message handoff accept\|refused\|done\|update\|wait\|blocked ID ...` (recipient responses only; `done` is peer-only; `send` and `cancel` stay local-only) |
| `GET /v1/org/brief` | `org brief --role <caller's role>` (presence noted as `org brief (hub: MACHINE)`) |
| `GET /v1/org/chart` | `org chart`; returns `{"roles", "warnings"}` |
| `GET /v1/tasks?ref=REF&repo=OWNER/REPO` | `pr show REF [--repo]` |
| `POST /v1/reviews/level` `{"repo", "pr", "fresh"?}` | `review level`; returns `{"decision", "gate", "warnings"}`, where `gate` is `{"passed", "reason"}` for `--gate` |
| `POST /v1/reviews` `{"repo", "pr", "head_sha"?, "message", "purpose"?, "reviewer"?, "model"?, "post_merge"?, "no_execution"?}` | `review request --org-role <caller's role>`; returns `{"review", "warnings"}` |
| `GET /v1/reviews/status?repo=OWNER/REPO&pr=N` | `review status --repo OWNER/REPO --pr N --json` |
| `GET /v1/campaigns?label=LABEL&limit=N` | `campaign show LABEL` (default 100 entries, 0 for all); returns `{"campaign", "hidden"}` |
| `GET /v1/notes/{id}` | `note show ID` |
| `POST /v1/notes` `{"campaign", "body", "repo", "author"?}` | `note add CAMPAIGN BODY --repo OWNER/REPO` |
| `POST /v1/notifications/claim` `{"runtime", "event"}` | `message pending --claim --hook EVENT --runtime claude\|codex` for the caller's role; returns `{"hook_output"}` (null when nothing is pending), the same output a local turn hook prints |

Each endpoint calls the same code as its CLI command, so a remote request is
checked exactly like a local one. Every write is recorded in `hub_writes` with
the machine and role that made it.

**Campaigns and notes.** The hub serves a role the notes it wrote, the notes on
its own `org/ROLE` campaign, and the notes and runs of repositories in its
scope. A note bound to no repository stays on the hub machine, unless it is one
of the first two. `campaign show` leaves the other entries out and says how
many; the description and status are given only when nothing is left out. A
campaign with nothing for the role is "not found". A new note needs a
repository in the role's scope and a campaign the role can read that is not
`done` or `settled`; its author is always the caller's role. No line of it may
start with `[` and a letter, because such lines are control records.
Campaigns are registered, described, closed and reopened on the hub machine.

**Org chart.** Every role gets the structure and state of all roles. Pane, last
command, detail, reasons and alerts are given for the caller's own role only.

The task and review endpoints refuse a repository outside the caller role's
org `scope`. A review request's `head_sha`, when given, must be the full
40 characters; omitted, it is the pull request's current head, as locally. The
verdict goes to the caller's role. Host paths and execution overrides
(`--evidence-manifest`, `--related-pr`, `--session`, `--runtime`,
`--exec-backend`, `--exec-provider`, `--supersede`,
`--allow-prompt-head-mismatch`) are not accepted remotely; an unknown field is
refused, not ignored. Org changes, merges, deploys and config are not served:
they stay on the hub machine.

```sh
curl --cacert ca.pem --cert mac-studio.crt --key mac-studio.key \
  https://100.106.218.88:7711/v1/whoami
```

## The client side

On the other machine, a gitmoot home with a `[client]` section is a client of
the hub. It has no org database of its own.

```toml
[client]
hub = "https://100.106.218.88:7711"
certs = "hub-certs"        # ca.pem, NAME.crt, NAME.key; relative to the gitmoot home
name = "mac-studio"        # NAME the certificate was issued for
role = "mac-studio"        # optional: the role to act as when the machine holds several
agent = "mac-studio"       # optional: the local omp agent `client deliver` notifies
```

On a client home:

- `message send|reply|inbox|show`, `message handoff accept|refused|done|update|wait|blocked`,
  `org brief|chart`, `pr show`, `review level`, `review request`, `review status --repo`,
  `campaign show` and `note add|show` call the hub and print what they print locally. The acting
  role is `--role`, then `GITMOOT_ORG_ROLE`, then `[client] role`; with none,
  the hub uses the machine's only role. Recipient handoff responses use the
  existing `messages` allow group (no access changes needed); `message handoff send`
  and `cancel` remain local-only and refuse on a client home without local writes.
- `review request` refuses the flags the hub does not take, naming them.
- `message pending --claim --hook ...` (the Claude Code and Codex turn hook)
  claims the seat's mail through the hub, so a remote seat gets the same
  turn-hook delivery as a local one.
- Every other command that needs the org database refuses with "this gitmoot
  home is a hub client". It never answers from an empty local store.

Check a new client first with `gitmoot client whoami [--json]`. It prints:
- the hub;
- this machine's certificate name, SHA-256 fingerprint and expiry, read
  locally, so they show even when the hub can't be reached;
- the hub's answer: the machine, the acting role, the machine's roles and the
  allowed endpoint groups.

It exits 1, naming the error, when the hub is unreachable or refuses the
certificate. `--role ROLE` picks the role on a machine that holds several.

Flags come after the subcommand and its arguments, as in
`gitmoot client whoami --home DIR`; placed before the subcommand, `--home` is
an unknown command. `--home DIR` means `DIR/.gitmoot`.

An omp seat gets its mail through its machine's omp inbox add-on, which only a
local process can reach. Run the delivery loop on that machine:

```sh
gitmoot client deliver            # asks every 10s
gitmoot client deliver --once     # a single pass
```

Each pass claims the role's pending mail on the hub, hands it to the add-on of
`[client] agent`, and reports the outcome:

| Add-on outcome | Result on the hub |
|---|---|
| Admitted | Delivered, receipt `omp-client:NAME` |
| Refused (nothing reached omp) | Back to pending, with the add-on's reason |
| Unknown | Left attempted for the hub's aged-attempt check; never resent |

Each role on a machine that has asked for mail is checked and reported on its
own. If a role has not asked for 15 minutes, or has handed every message back
for 15 minutes, it is reported once to its parent and to
`[org] held_wake_watcher`. Roles on the same machine that stall in the same pass
are named in one message, which none of them gets. One more notice follows when the role asks again and has no open
refusal run; any refusal takes a delivered message to clear. A role that left a
machine for good is reported once there and stays reported; that is intended
and does not hide stalls of other roles on the machine. Revoking and
re-enrolling a machine carries each role's open report over to the same role on
the new certificate, while starting the checks afresh: that role's first
request for mail closes its report, and a fault that is still there is reported
again. Mail that waits because the operator is typing, has a draft, or a turn
is running is not a refusal. A waiting message shows the client's own reason
while the client keeps asking. `--interval` is at most 5 minutes; a timer that
runs `--once` has to run more often than every 15 minutes, or the role is
reported.

Mail that has waited longer than `--max-age` (24h by default) is not
delivered. A client that was down for a long time therefore doesn't push a
stale backlog into its agent as new work. The hub finishes such notifications
as superseded ("not delivered: waited longer than D before a client claimed
it") instead of claiming them, and the loop prints how many. The messages
stay readable in `gitmoot message inbox`. `--max-age 0` delivers everything
(#2725). The `--fyi` wait (`[org] fyi_max_wait`) does not count towards
`--max-age`. A large backlog drains over a few passes, at most ten notifications
per pass.

The pane is never typed into. On the hub, these are the endpoints
`POST /v1/notifications/omp/claim` and
`POST /v1/notifications/omp/finish {"id", "attempt", "outcome": "delivered"|"deferred", "reason"}`.
A claim is all or nothing for its batch and returns an `attempt` per row;
finish changes the row only while that attempt is still current and the row
is the caller role's, so a late or replayed outcome cannot reopen a newer
attempt.

Upgrade client binaries first, then the hub; no `[hub] allow` or machine access
changes are needed (recipient handoff responses use the existing `messages`
permission). A verified idle client sends `?idle=1` on
`POST /v1/notifications/omp/claim` while keeping the legacy JSON request body
for older hubs; blind and busy clients omit `?idle=1` and cannot claim handoff
follow-ups.
Install the matching OMP add-on and restart each session when safe. Until
then, older sessions can still receive ordinary mail but defer handoff
reminders as `invalid`. Gitmoot never retries them as ordinary mail.
