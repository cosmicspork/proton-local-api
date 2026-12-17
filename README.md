# proton-local-api

A self-hosted service that holds one Proton session on your own machine and
serves your decrypted Proton Calendar and Mail to local programs over a small
JSON API.

It is for scripts, agents and plugins that need to read your calendar or mail
without a browser. It reads, and, only when you allow writes, saves mail
drafts, manages and applies your own labels, archives mail and creates
calendar events. It never sends, moves to Trash or deletes mail.

> [!WARNING]
> **This uses Proton's undocumented API.** Proton does not publish or support
> it, it can change without notice, and **Proton can rate-limit, suspend or
> block accounts that use it.** proton-local-api tries to behave like a desktop
> client (paced requests, no bulk export), but use it at your own risk. It is
> not affiliated with or endorsed by Proton AG.

## Status

Early. What works today:

- Login (SRP, optional TOTP), refresh, sealed restart, unseal, seal, revoke.
- Calendars list, events by date range as JSON or iCalendar, free/busy.
- Mail, read-only: labels and folders with counts, message and conversation
  lists filtered by metadata, decrypted messages and conversations, and
  attachment downloads, each with its signature status.
- An encrypted local index for calendar: a range is fetched from Proton once,
  then answered locally and kept current through Proton's event stream,
  polled every 30 seconds like Proton's own clients.
- Mail metadata in the same index: after the first unseal, a background
  backfill reads every message's metadata (never bodies), at most one
  request every 2 seconds, resuming after a seal or restart. Once it is
  complete, message lists and searches are answered locally; the event
  stream keeps them current.
- A change feed (`GET /v1/events`, server-sent events).
- Writes, off unless started with `--allow-writes`: saving mail drafts,
  creating, changing and deleting your own labels, applying or removing
  them on a message, moving a message to Archive, and creating calendar
  events without attendees. The label and Archive writes are not yet tried
  against Proton itself.

Planned: an ICS feed and CalDAV. See
[docs/design.md](docs/design.md).

## How it keeps your data

- **Sealed by default.** Only the session's refresh token and your keys'
  salts are written to disk (`session.json`, mode 0600). Proton serves the
  salts only right after a login, so they are kept for unsealing after a
  restart; a salt opens nothing without your mailbox password. Your keys are
  only ever in memory. After a
  restart the service is *sealed* and every data endpoint answers
  `423 Locked` until you enter your mailbox password on the admin page.
- **Local by default.** The data API listens on a Unix socket (mode 0600). It
  can also listen on TCP, behind a bearer token: on loopback with a token it
  generates, or off loopback only with a token you configure. The admin page
  listens on loopback, and leaves it only behind an admin token of its own
  (see [Exposing the admin page](#exposing-the-admin-page)). Requests from
  browsers (with an `Origin` header) are refused by the data API.
- **Guarded admin page.** The admin page answers only to a loopback Host
  name (or one named in `--admin-hosts`), against DNS rebinding. Its forms
  are refused when the browser reports them as sent from another site
  (`Sec-Fetch-Site`, or else `Origin`), so a web page you visit cannot post
  to it. With an admin token set, every request to it needs the token
  as well. Failed logins, 2FA codes and unseals are throttled: five a minute
  are free, then each failure doubles the wait, from one minute up to
  fifteen, until one succeeds. While a wait runs the page answers `429` and
  nothing is sent to Proton.
- **Encrypted cache.** Calendar data you read, and the metadata of every
  message (subject, addresses, time, flags, labels; no bodies, no
  attachments), is cached in `$STATE/cache/index.db`, every record
  encrypted with a random key that is itself stored only encrypted to your
  Proton user key (`index.key`). Records are keyed by Proton's IDs only. It
  opens only while unsealed. **Wipe cache** on the admin page deletes both.
  Message bodies are fetched when you read them and never written to disk.
- **Seal** drops the keys from memory. **Revoke** ends the session at Proton
  and deletes local state, including the cache.

## Build

Go 1.27 or newer.

```sh
make build        # bin/proton-local-api
make check        # golangci-lint, go test -race, govulncheck
```

## Run

```sh
bin/proton-local-api
```

The service sends `x-pm-appversion: Other`, a generic value that names no
official Proton client (hydroxide sends the same), and the User-Agent
`proton-local-api/<version>`. `--app-version` and `--user-agent` override them.

Then open http://127.0.0.1:4530/ to log in. On a one-password account, login
also unseals. On a two-password account, enter the mailbox password next.

| Flag | Default | |
|---|---|---|
| `--state-dir` | `$XDG_STATE_HOME/proton-local-api` | `session.json`, `api-token`, `cache/` (encrypted index) |
| `--socket` | `$XDG_RUNTIME_DIR/proton-local-api/api.sock` | data API socket; empty disables it |
| `--api-listen` | off | also serve the data API on TCP, e.g. `127.0.0.1:4531`; off loopback only with a configured token (see [Over TCP](#over-tcp)) |
| `--api-token-file` | none | file holding the API token for TCP (a trailing newline is trimmed) |
| `--api-token` | none | the API token for TCP; prefer the file or `PROTON_LOCAL_API_API_TOKEN`, since an argument shows in `ps` |
| `--write-token-file`, `--write-token` | none | a separate token for the write routes over TCP |
| `--api-hosts` | none | comma-separated Host names the TCP listener answers to |
| `--insecure-no-auth` | off | serve TCP with no API token (see below) |
| `--admin-listen` | `127.0.0.1:4530` | admin page; off loopback only with an admin token (see [Exposing the admin page](#exposing-the-admin-page)) |
| `--admin-token-file` | none | file holding the admin page's password (a trailing newline is trimmed) |
| `--admin-token` | none | the admin page's password; prefer the file or `PROTON_LOCAL_API_ADMIN_TOKEN`, since an argument shows in `ps` |
| `--admin-hosts` | none | comma-separated Host names the admin page also answers to, e.g. a local alias, the name a port forward uses or the name it is reached by off loopback (port ignored) |
| `--app-version` | `Other` | `x-pm-appversion` header |
| `--user-agent` | `proton-local-api/<version>` | User-Agent header |
| `--rate`, `--burst` | `2`, `10` | pacing of requests to Proton |
| `--allow-writes` | off | allow saving drafts, labels and Archive, and creating events |
| `--debug` | off | debug logs |

Every flag can also be set as `PROTON_LOCAL_API_<FLAG>`, for example
`PROTON_LOCAL_API_API_LISTEN`.

## Container image

Each release publishes an image for `linux/amd64` and `linux/arm64`:

```
ghcr.io/cosmicspork/proton-local-api:<version>   # the release tag without its v, e.g. 0.3.0
ghcr.io/cosmicspork/proton-local-api:latest
```

It holds the static binary on a distroless base and runs as the base
image's non-root user (uid 65532), with no shell. Each image carries build
provenance:
`gh attestation verify oci://ghcr.io/cosmicspork/proton-local-api:<version> --owner cosmicspork`.

| | In the image |
|---|---|
| State directory | `/data`, a volume |
| Data API | `0.0.0.0:4531` (port 4531 exposed), behind the API token |
| API token | read from `/run/secrets/api-token` |
| Unix socket | off |
| Admin page | `127.0.0.1:4530`, inside the container only |

```sh
mkdir -m 0700 secrets
openssl rand -hex 32 > secrets/api-token
chmod 0644 secrets/api-token   # readable by uid 65532; the directory keeps it private

docker run -d --name proton-local-api \
  -v proton-local-api:/data \
  -v "$PWD/secrets/api-token:/run/secrets/api-token:ro" \
  -p 127.0.0.1:4531:4531 \
  ghcr.io/cosmicspork/proton-local-api:<version>
```

- **The token file is required.** The API listens off loopback, so without
  a token the service refuses to start (see [Over TCP](#over-tcp)). Mount
  the file at `/run/secrets/api-token`, readable by uid 65532, or point
  `PROTON_LOCAL_API_API_TOKEN_FILE` elsewhere. Add `--api-hosts` if you
  want the Host check as well.
- **`/data` must be owned by uid 65532.** The service restricts it to mode
  0700 at start, which only its owner can do. A new named volume takes the
  ownership from the image; a host directory needs
  `chown 65532:65532` first.
- **The admin page is loopback inside the container** and is not published.
  The image has no shell or tools, so `docker exec` cannot reach it either.
  Use a port-forward that connects inside the container's network
  namespace (a container orchestrator's port-forward does), or a helper
  container that shares its network namespace. Its Host check accepts
  `localhost`; a forward that uses another name needs `--admin-hosts`. To
  bind it wider instead, set `PROTON_LOCAL_API_ADMIN_LISTEN` together with
  `PROTON_LOCAL_API_ADMIN_TOKEN_FILE` (see
  [Exposing the admin page](#exposing-the-admin-page)).
- **Every restart is a sealed start.** Keys are only ever in memory, so
  after each restart the data endpoints answer `423` until you unseal on
  the admin page again. The session itself survives in `/data`.
- Every flag can be set in the environment or given as arguments after the
  image name. The entrypoint passes `--socket=` because an empty environment
  variable counts as unset; pass `--socket <path>` to serve the socket too.

## Exposing the admin page

By default the admin page listens on `127.0.0.1:4530` and asks for no
password: anyone who can reach loopback on the machine can use it. To reach
it from elsewhere, give it an admin token. With one set, every request to
the page, its forms included, needs HTTP Basic auth with the token as the
password and any user name, so the browser asks for it in its own prompt.
Without one, an `--admin-listen` address off loopback refuses to start:
the page takes your Proton password and mailbox password, and there is no
switch to serve it off loopback unguarded.

The token comes from `--admin-token-file`
(`PROTON_LOCAL_API_ADMIN_TOKEN_FILE`), else `--admin-token`
(`PROTON_LOCAL_API_ADMIN_TOKEN`). Prefer the file or the environment
variable: a command-line argument shows in `ps`. It follows the API token's
rules (at least 32 characters, printable, without spaces), and it must
differ from the API token and the write token, so that a client of the data
API cannot use the page to revoke the session.

```sh
(umask 077 && openssl rand -hex 32 > "$HOME/.proton-local-api-admin-token")
PROTON_LOCAL_API_ADMIN_TOKEN_FILE="$HOME/.proton-local-api-admin-token" \
  bin/proton-local-api --admin-listen 0.0.0.0:4530 --admin-hosts admin.example.test
```

Then open `http://admin.example.test:4530/` and enter the token as the
password. The page's other checks stay in force with the token: its Host
must still be a loopback name or one named in `--admin-hosts`, so off
loopback, name the host or address you reach it by there; and its forms are
still refused when sent from another site. Every token failure answers the
same `401` with `WWW-Authenticate: Basic realm="proton-local-api admin"`.
Basic auth sends the token with every request, readable to anyone on the
path: off a trusted network, put the page behind TLS (a reverse proxy) or
reach it through a tunnel.

## API

```sh
S=$XDG_RUNTIME_DIR/proton-local-api/api.sock

curl --unix-socket $S http://local/healthz
curl --unix-socket $S http://local/v1/status
curl --unix-socket $S http://local/v1/calendars
curl --unix-socket $S "http://local/v1/calendars/<id>/events?start=2026-12-14&end=2026-12-21&tz=Europe/Paris"
curl --unix-socket $S -H 'Accept: text/calendar' "http://local/v1/calendars/<id>/events?start=2026-12-14&end=2026-12-21"
curl --unix-socket $S "http://local/v1/freebusy?start=2026-12-14T00:00:00Z&end=2026-12-15T00:00:00Z"

curl --unix-socket $S http://local/v1/mail/labels
curl --unix-socket $S "http://local/v1/mail/messages?label=inbox&unread=true&after=2026-12-01&page_size=20"
curl --unix-socket $S "http://local/v1/mail/messages?from=alice@example.com&q=invoice"
curl --unix-socket $S http://local/v1/mail/messages/<id>
curl --unix-socket $S -OJ http://local/v1/mail/messages/<id>/attachments/<attachment-id>
curl --unix-socket $S "http://local/v1/mail/conversations?label=inbox"
curl --unix-socket $S "http://local/v1/mail/conversations/<id>?bodies=true"

curl --unix-socket $S -N http://local/v1/events
```

Over TCP, add `-H "Authorization: Bearer $TOKEN"` (see [Over TCP](#over-tcp)),
except for `/healthz`.

- `GET /healthz` (or `HEAD`) answers `200` with `{"state": "..."}` and
  nothing else, in every state: `logged_out`, `awaiting_2fa`, `sealed` or
  `unsealed`, the same names `/v1/status` uses. It needs no token, so a
  liveness probe needs no secret, but over TCP it still passes the Host
  check, so a probe must send a Host the listener answers to. It is meant
  for liveness only. Do not make readiness depend on being unsealed: a
  sealed service is working as designed, and a client that can still reach
  it is told `423 sealed` instead of losing the endpoint.

- `start` and `end` are RFC 3339 times or `YYYY-MM-DD` dates in `tz`
  (IANA name, default `UTC`). A range can be at most 366 days.
- Events come back with each event's merged fields and the list of
  occurrences in the range, with recurring series expanded. Each event says
  whether its signatures verified (`verified`, `unverified` when the signer is
  outside your account, `failed`). An event that cannot be decrypted is
  listed under `errors` and the rest are still returned.
- `format=ics` or `Accept: text/calendar` returns one VCALENDAR. Recurring
  series keep their RRULE. VTIMEZONE components are not included yet; TZIDs
  are IANA names. A window with no events returns a VCALENDAR with no
  components.
- Free/busy skips cancelled, transparent and declined events.
- The first read of a range asks Proton (a year takes a while at the
  default pacing); after that the same or a narrower range is answered from
  the local index, which the event stream keeps current. `/v1/status` shows
  the sync state and the ranges cached per calendar.
- `/v1/events` is a server-sent event stream of what changed
  (`calendar_event` create/update/delete, `calendar` changes,
  `mail_message` create/update/delete with `message_id`, `mail_label`
  changes, `mail` `refresh`, and `session` `sealed`/`wiped`, which end the
  stream). It carries IDs only; fetch the data through the other endpoints.
- Mail lists take `label` (an ID, or `inbox`, `sent`, `drafts`, `archive`,
  `spam`, `trash`, `starred`, `all`, `scheduled`, `outbox`), `from`, `to`,
  `subject`, `after` and `before` (RFC 3339, or `YYYY-MM-DD` in `tz`),
  `unread=true|false`, `q`, `page` (from 0) and `page_size` (at most 100,
  default 50), newest first, with `total`. `q` is matched against subject,
  sender and recipients only (every word must match); bodies are not
  searched. `source` says what answered: `proton` while the mail backfill
  runs, `index` once it is complete. `/v1/status` and the admin page show
  its progress (`backfilling n/total`, then `ready`).
- Conversation lists and threads are still read from Proton on each
  request.
- A message comes with its headers, `text` and `html` (`text` is derived from
  the HTML when the mail has no text part, flagged `text_from_html`), its
  attachment list and `verification` (`verified`, `unverified`, `failed`,
  `unsigned`). Attachments download with their signature status in the
  `X-Signature-Verification` header, up to 32 MiB.
- A conversation lists its messages oldest first; `bodies=true` decrypts
  them too (at most the newest 50).
- Reading never changes the mailbox: a message read through the API stays
  unread in Proton.
- Errors are `{"error": {"code": "...", "message": "..."}}`; `423` means
  sealed or logged out, `404` an unknown ID.

### Over TCP

The Unix socket needs no token: its 0700 directory is the gate. Over TCP
(`--api-listen`) every request but `GET /healthz` needs a bearer token in
the `Authorization` header, `/v1/events` included. A token in the query
string is never accepted. The token comes from the first of these that is
set:

1. `--api-token-file` (`PROTON_LOCAL_API_API_TOKEN_FILE`): a file holding
   the token, with a trailing newline trimmed.
2. `--api-token` (`PROTON_LOCAL_API_API_TOKEN`). Prefer the file or the
   environment variable: a command-line argument shows in `ps`.
3. Otherwise a random token generated into `$STATE/api-token`, which is
   accepted for a loopback listener only.

A configured token must be at least 32 characters, printable and without
spaces; `openssl rand -hex 32` makes one. With a configured token the
listener may leave loopback, e.g. `--api-listen 0.0.0.0:4531`. Without one,
a listener off loopback refuses to start.

The Host header is checked against DNS rebinding. On loopback it must name
a loopback address. `--api-hosts api.example.test,10.0.0.7` names further
hosts the listener answers to (without a port; the Host header's port is
ignored). Off loopback with a token it is an extra check; without it any
Host is accepted there.

`--insecure-no-auth` (`PROTON_LOCAL_API_INSECURE_NO_AUTH=true`) serves TCP
with no API token, for a listener that something else already guards.
Anyone who can reach it can read your mail and calendar. It logs a warning at
start and the admin page shows one. It cannot be combined with an API token,
and off loopback it needs `--api-hosts`.

Every token failure answers the same `401` with
`{"error": {"code": "unauthorized", ...}}`.

**A write token.** `--write-token-file` or `--write-token`
(`PROTON_LOCAL_API_WRITE_TOKEN_FILE`, `PROTON_LOCAL_API_WRITE_TOKEN`) sets a
second token, with the same rules, that must differ from the API token. When
it is set, the write routes over TCP accept only the write token, and the
write token is accepted for nothing else: reads, `/v1/events` included, need
the API token. So a reader that should not be able to write gets the API
token only, and a writer that also reads gets both. The API token is then
answered `401` on a write route, like any other token failure. Without a
write token the API token does both. With `--insecure-no-auth`
and a write token, reads need no token and writes need the write token.
`--allow-writes` stays the master switch: without it the write routes answer
`403 writes_disabled` to any request that passes the token check. The write
token does not apply to
the Unix socket.

```sh
(umask 077 && openssl rand -hex 32 > "$HOME/.proton-local-api-token")
PROTON_LOCAL_API_API_TOKEN_FILE="$HOME/.proton-local-api-token" \
  bin/proton-local-api --api-listen 0.0.0.0:4531 --api-hosts api.example.test

curl -H "Authorization: Bearer $(cat "$HOME/.proton-local-api-token")" \
  http://api.example.test:4531/v1/status
```

### Writes

Off unless the service starts with `--allow-writes`
(`PROTON_LOCAL_API_ALLOW_WRITES=true`); otherwise these answer
`403 writes_disabled`. They need the same auth as reads, or the write token
over TCP when one is set (see [Over TCP](#over-tcp)), and an unsealed
session. There is no way to send mail: drafts are only saved, and events
with attendees (invitations, which mean email) are refused. Nor is there a
way to delete mail or move it to Trash or Spam: the label routes take only
labels you created, and Archive is the only folder a message can be moved
to.

```sh
# Save a draft; the answer is the draft as read back, with its verification.
curl --unix-socket $S -X POST http://local/v1/mail/drafts -H 'Content-Type: application/json' -d '{
  "from": "me@proton.me",
  "to": [{"name": "Ana", "address": "ana@example.com"}],
  "subject": "Lunch",
  "text": "Thursday at 1?"
}'

# A reply: name the message replied to; Proton sets In-Reply-To and References.
curl --unix-socket $S -X POST http://local/v1/mail/drafts -H 'Content-Type: application/json' \
  -d '{"from": "me@proton.me", "to": [{"address": "ana@example.com"}], "subject": "Re: Lunch",
       "html": "<p>Yes!</p>", "parent_id": "<message-id>", "action": "reply"}'

# Replace a draft's sender, recipients, subject and body.
curl --unix-socket $S -X PUT http://local/v1/mail/drafts/<id> -H 'Content-Type: application/json' -d '{...}'

# Create an event.
curl --unix-socket $S -X POST http://local/v1/calendars/<id>/events -H 'Content-Type: application/json' -d '{
  "summary": "Dentist", "location": "Rue de Rivoli",
  "start": "2026-12-16T10:00", "end": "2026-12-16T11:00", "tz": "Europe/Paris"
}'
curl --unix-socket $S -X POST http://local/v1/calendars/<id>/events -H 'Content-Type: application/json' \
  -d '{"summary": "Holiday", "start": "2026-12-24", "end": "2026-12-26", "all_day": true}'
curl --unix-socket $S -X POST http://local/v1/calendars/<id>/events -H 'Content-Type: application/json' \
  -d '{"summary": "Standup", "start": "2026-12-14T09:30", "end": "2026-12-14T09:45", "tz": "Europe/Paris",
       "rrule": "FREQ=WEEKLY;BYDAY=MO,WE,FR", "transparency": "transparent"}'

# Or from one iCalendar VEVENT.
curl --unix-socket $S -X POST http://local/v1/calendars/<id>/events -H 'Content-Type: text/calendar' --data-binary @event.ics

# Create a label (colour optional, #RRGGBB), rename or recolour it, delete it.
curl --unix-socket $S -X POST http://local/v1/mail/labels -H 'Content-Type: application/json' -d '{"name": "receipts"}'
curl --unix-socket $S -X PUT http://local/v1/mail/labels/<label-id> -H 'Content-Type: application/json' -d '{"color": "#1DA583"}'
curl --unix-socket $S -X DELETE http://local/v1/mail/labels/<label-id>

# Apply a label to a message, remove it, and move a message to Archive.
curl --unix-socket $S -X PUT http://local/v1/mail/messages/<id>/labels/<label-id>
curl --unix-socket $S -X DELETE http://local/v1/mail/messages/<id>/labels/<label-id>
curl --unix-socket $S -X POST http://local/v1/mail/messages/<id>/archive
```

- A draft's `from` must be one of your addresses that can send; recipients
  are `{name, address}`; the body is `text` or `html`. For a reply or
  forward, `parent_id` names the message and `action` is `reply` (default),
  `reply_all` or `forward`; these are set on create only. Attachments are
  not supported. The body is encrypted and signed with the sending
  address's key, as Proton's apps do. The answer is `201` with `Location`
  pointing at the message.
- A new draft gets a random Message-ID at the sender's domain, shown as
  `message_id` (without angle brackets, like other messages'). Updates keep
  it; it cannot be set in the request.
- An event takes `summary`, `description`, `location`, `start`, `end`
  (local times in `tz`, an IANA name, default `UTC`, or RFC 3339 times; for
  `all_day`, dates with `end` exclusive and optional), `rrule`, `status`
  (`confirmed`, `tentative`, `cancelled`) and `transparency` (`opaque`,
  `transparent`). From iCalendar, times need an IANA TZID or UTC; alarms,
  attendees, organizers and edits of one occurrence are refused, and other
  properties Proton does not store are dropped and listed in `ignored`. The
  answer is `201` with the event as read back, including `verification`.
- Notifications are the calendar's defaults. The event is in the next read
  and on `/v1/events` straight away.
- Labels: a create takes `name` (at most 100 characters) and `color`,
  and answers `201` with the label; an update takes either or both and
  keeps what it leaves out. Deleting a label takes it off every message
  and deletes no mail. Applying, removing, archiving and deleting answer
  `204`; applying a label a message already has, or archiving an archived
  message, changes nothing. Archive keeps a message's labels.
- Only labels you created (type `label` in `/v1/mail/labels`) can be
  changed, applied or removed: a system label or a folder answers
  `400 not_a_user_label`. An unknown label is `404`. Proton answers a
  label action per message, so a message it refuses (one that no longer
  exists, say) is `422 refused`.
- `400` is a malformed or invalid body (`attendees_not_supported` for an
  invitation), `403 read_only` a calendar you cannot write to, `409
  not_a_draft` a PUT on a sent or received message, `415` a content type
  other than JSON or `text/calendar`.

## Credits

Built on [go-proton-api](https://github.com/ProtonMail/go-proton-api) (a
copy with a few additions lives in `third_party/`, see its README) and
[gopenpgp](https://github.com/ProtonMail/gopenpgp) (both MIT),
[go-ical](https://github.com/emersion/go-ical) and
[rrule-go](https://github.com/teambition/rrule-go). Proton's GPL clients were
read only to learn how the API behaves; no code was copied from them.

## License

MIT
