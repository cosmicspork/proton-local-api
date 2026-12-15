# proton-local-api

A self-hosted service that holds one Proton session on your own machine and
serves your decrypted Proton Calendar and Mail to local programs over a small
JSON API.

It is for scripts, agents and plugins that need to read your calendar or mail
without a browser. It reads, and, only when you allow writes, saves mail
drafts and creates calendar events. It never sends mail.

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
- Writes, off unless started with `--allow-writes`: saving mail drafts and
  creating calendar events without attendees. Not yet tried against
  Proton itself.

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
- **Local only.** The data API listens on a Unix socket (mode 0600). It can
  also listen on loopback TCP, behind a bearer token. The admin page listens
  on loopback only. Requests from browsers (with an `Origin` header) are
  refused by the data API.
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
| `--api-listen` | off | also serve the data API on loopback TCP, e.g. `127.0.0.1:4531` |
| `--admin-listen` | `127.0.0.1:4530` | admin page (loopback only) |
| `--app-version` | `Other` | `x-pm-appversion` header |
| `--user-agent` | `proton-local-api/<version>` | User-Agent header |
| `--rate`, `--burst` | `2`, `10` | pacing of requests to Proton |
| `--allow-writes` | off | allow saving drafts and creating events |
| `--debug` | off | debug logs |

Every flag can also be set as `PROTON_LOCAL_API_<FLAG>`, for example
`PROTON_LOCAL_API_API_LISTEN`.

## API

```sh
S=$XDG_RUNTIME_DIR/proton-local-api/api.sock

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

Over loopback TCP, add `-H "Authorization: Bearer $(cat $STATE/api-token)"`.

- `start` and `end` are RFC 3339 times or `YYYY-MM-DD` dates in `tz`
  (IANA name, default `UTC`). A range can be at most 366 days.
- Events come back with each event's merged fields and the list of
  occurrences in the range, with recurring series expanded. Each event says
  whether its signatures verified (`verified`, `unverified` when the signer is
  outside your account, `failed`). An event that cannot be decrypted is
  listed under `errors` and the rest are still returned.
- `format=ics` or `Accept: text/calendar` returns one VCALENDAR. Recurring
  series keep their RRULE. VTIMEZONE components are not included yet; TZIDs
  are IANA names.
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

### Writes

Off unless the service starts with `--allow-writes`
(`PROTON_LOCAL_API_ALLOW_WRITES=true`); otherwise these answer
`403 writes_disabled`. They need the same auth as reads and an unsealed
session. There is no way to send mail: drafts are only saved, and events
with attendees (invitations, which mean email) are refused.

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
```

- A draft's `from` must be one of your addresses that can send; recipients
  are `{name, address}`; the body is `text` or `html`. For a reply or
  forward, `parent_id` names the message and `action` is `reply` (default),
  `reply_all` or `forward`; these are set on create only. Attachments are
  not supported. The body is encrypted and signed with the sending
  address's key, as Proton's apps do. The answer is `201` with `Location`
  pointing at the message.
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
