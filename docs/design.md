# proton-local-api design

proton-local-api holds one Proton session and its keys on the machine you work
on and serves decrypted mail and calendar data to local readers (scripts,
agents, plugins) over a small JSON API. It reads; the only writes it makes,
and only when started with `--allow-writes`, are saving mail drafts,
managing and applying user labels, moving mail to Archive, and
creating calendar events without attendees. It never sends mail.

Nothing open source serves decrypted Proton Calendar today, so calendar
comes first.

## Principles

- **Sealed by default.** Only the session's refresh token (plus its UID and
  user ID) is written to disk. Private keys exist only in memory. After a
  restart the service is *sealed*: the session is alive, but every data
  endpoint answers `423 Locked` until someone enters the mailbox password on
  the admin page.
- **Behave like a desktop client.** Stay in sync through Proton's event stream,
  fetch what a reader asks for, keep request rates near what a desktop app
  does, and offer no bulk export.
- **Local by default; off loopback only behind a token.** The data API
  listens on a Unix socket by default, and on TCP only when asked: on
  loopback with a generated token, off loopback only with a token the
  operator configures (or, explicitly, none). The admin page listens on
  loopback, and off it only behind an admin token of its own, with no
  unguarded option.
- **Clean-room.** Built on `go-proton-api` and `gopenpgp` (both MIT).
  go-proton-api is a thin in-repo copy (`third_party/go-proton-api`, see its
  README) so that fields and calls it lacks can be added to it directly.
  proton-bridge and WebClients (GPL) are read for API facts (endpoint names,
  query parameters, field meanings) and nothing is copied from them.
- **Undocumented API.** Proton does not publish or support this API. It can
  change without notice, and Proton can rate-limit or block accounts that use
  it. The README says so up front.

## Session states

```
            login(user, pass [, totp])
 logged_out ───────────────────────────► sealed ──unseal(mailbox pass)──► unsealed
     ▲                                    ▲  │                                │
     │            revoke                  │  └────────── seal ◄───────────────┘
     └────────────────────────────────────┴───────────────────────────────────┘
```

| State | On disk | In memory | Data API |
|---|---|---|---|
| `logged_out` | nothing | nothing | `423`, `state: logged_out` |
| `awaiting_2fa` | nothing yet | half-authenticated client | `423` |
| `sealed` | UID, refresh token, user ID, key salts; the encrypted index | API client | `423`, `state: sealed` |
| `unsealed` | same | client, user and address keyrings, calendar keyrings, index key | served |

- **Login** runs SRP through `go-proton-api` (`Manager.NewClientWithLogin`),
  then TOTP if the account has it (`Client.Auth2FA`). FIDO2-only accounts are
  reported as errors for now. When Proton answers with human verification
  (code 9001), the admin page links to `verify.proton.me` with Proton's token
  and holds the login password in memory (at most 10 minutes) so the user
  need not type it again. After they complete the challenge in a browser,
  Continue retries the login with the token
  (`x-pm-human-verification-token`), as Bridge does. Proton's page cannot be
  framed here (its `frame-ancestors` lists only Proton origins), and in a
  separate tab it neither signals the opener nor closes, so the user clicks
  Continue themselves. In
  one-password mode the login password is also the mailbox password, so login
  unseals straight away. The password is never stored.
- **Refresh tokens rotate.** Every refresh, at startup through
  `NewClientWithRefresh` or mid-session through the client's auth handler,
  rewrites `session.json` atomically (temp file, fsync, rename, mode 0600)
  before anything else runs.
- **Unseal** fetches the user and addresses, derives the key passphrase from
  the password and the primary key's salt (`Salts.SaltForKey`), and unlocks
  the user and address keys (`proton.Unlock`). A wrong password leaves the
  service sealed.
- **Key salts are kept in `session.json`.** Proton serves
  `/core/v4/keys/salts` only to a freshly logged-in session; a session
  resumed from its refresh token gets `403` with code 9101 (insufficient
  scope). The web client fetches salts only at login, and Bridge keeps the
  derived passphrase in its vault. We keep only the salts, saved after the
  first successful unseal: a salt opens nothing without the mailbox password,
  and the private keys never touch disk. If unlocking with a saved salt fails,
  fresh salts are tried once (keys may have changed); if Proton refuses them,
  the password is reported wrong. With no saved salts and a refused request,
  unseal asks for a new login.
- **Seal** drops every keyring (`ClearPrivateParams`), the index key and
  cached plaintext, and stops the event loop.
  Go cannot promise the memory is overwritten; sealing makes the data
  unreachable, it does not scrub RAM.
- **Revoke** deletes the session on Proton's side (`Client.AuthDelete`), then
  removes `session.json` and the local index.
- **Deauth from Proton** (a revoked or expired refresh token) has the same
  local effect as revoke.

## Local index

Decrypted data is cached in a local index, encrypted at rest
(`internal/index`). Unsealing opens it; sealing closes it and drops its key.

- **Key.** A random 256-bit key. It is stored only wrapped: encrypted to the
  user's primary key and signed with it, as an armored PGP message
  (`$STATE/cache/index.key`). Unsealing unlocks the user keys, which unwrap
  it; the signature is checked against them, so a key file planted with the
  public key alone is refused. Because the wrap is to the user key, not the
  password, the index survives a password change. If no user key can open
  the wrap (another account, or the key was removed), the index is thrown
  away and a fresh one started: it is a cache, Proton holds the data.
- **Engine.** [bbolt](https://github.com/etcd-io/bbolt), a single-file B+tree
  in pure Go (no cgo), with atomic, durable transactions and nested buckets
  (`$STATE/cache/index.db`, mode 0600). Chosen over a hand-written
  append-only file because it gives crash-safe updates, compaction-free
  deletes and prefix-free grouping (a calendar is one bucket, dropped in one
  call) for one small dependency (it needs only `golang.org/x/sys`).
- **Records.** The API is generic: nested buckets of keyed records
  (`Tx.Bucket(path...)`, `Get`, `Put`, `Delete`, `ForEach`), used by
  calendar and mail alike. Every value is sealed with XChaCha20-Poly1305
  (random 192-bit nonces never need counting), with the bucket path and
  record key as associated data, so a record moved to another key fails
  authentication. A sealed check record proves the database and key belong
  together. Bucket names and record keys are stored in the clear and are
  only ever opaque IDs (Proton calendar, event and message IDs, fixed
  names), never dates, labels or anything else that says something about
  the data; nothing decrypted is written unencrypted.
- **Wipe cache** closes the index, deletes `index.db` and `index.key`, and,
  while unsealed, starts a fresh one at once. **Revoke** and a deauth from
  Proton seal first, then delete them.

## Event stream

`internal/eventloop` follows Proton's event stream while unsealed, the way
the desktop and web clients do: one poll every 30 seconds plus up to 5
seconds of jitter (Proton's clients use 30 seconds; this never goes
faster), backing off to 1, 2, 3, 5 and 8 intervals after consecutive
failures. Each tick:

1. **Core events.** `GET /core/v4/events/{id}` from the last event ID,
   following `More` (at most 50 pages a tick). The ID is kept in the index
   and saved only after every component has applied the page, so a failed
   page is retried. A fresh index starts from `/core/v4/events/latest`:
   there is nothing cached to catch up. The library copy's `Event` decodes
   `Calendars`, `CalendarMembers` (`{ID, Action, ...}`) and
   `MessageCounts`, and keeps each `Messages` item as sent
   (`MessageEvent.RawMessage`), since an update may carry only the fields
   that changed.
2. **Component polls.** Each component then follows its own loops. For
   calendar these are the per-calendar model events; mail has none (its
   backfill runs on its own, see [Mail in the index](#mail-in-the-index)).

Endpoints upstream go-proton-api has no method for (model events here;
conversations and filtered message lists for mail) are methods of the
library copy (`GetCalendarModelEvents`, `ListConversations`,
`GetConversation`, `ListMessageMetadata`), so they keep the client's auth,
refresh, retry, pacing and error handling like any other call.

If Proton refuses an event ID for good (a 4xx other than 401, 408 or 429),
the loop starts again from the latest ID and treats it as a full refresh.

Calendar changes are signalled in two places, as in the web client:

- The **core** stream carries calendar and membership changes. A deleted
  calendar is dropped from the index; any calendar or member change clears
  the in-memory calendar list, and a member change re-unlocks that
  calendar's keys on the next read. A core `Refresh` beyond mail drops every
  cached calendar.
- Each calendar has its own **model event** stream,
  `GET /calendar/v1/{id}/modelevents/{eventID}` (and `.../latest`), answering
  `CalendarEvents` (`{ID, Action, Event}`, where `Event` is the event's
  unencrypted metadata without its parts), `CalendarKeys`, `Refresh`, `More`
  and `CalendarModelEventID`.

### Calendar in the index

A calendar is tracked from its first read. Its latest model event ID is
taken *before* anything is fetched, so nothing that changes during the fetch
is missed. Under `calendar/{calID}` the index keeps a `meta` record (cache
version, model event ID, covered ranges) and an `events` bucket of decrypted
events (the decrypted parts with their signature status, Proton's start and
end times, attendee status tokens, and whether the event recurs or edits an
occurrence). An invitation Proton sealed to an address key keeps its
`AddressKeyPacket` and `AddressID` with it, so a retry after a restart can
open it even from an entry cached before the library decoded them.

- **Reads.** A range is widened by a day on each side (full-day events are
  placed by the query's time zone), and only the parts not yet covered are
  fetched, with the same 42-day windows and four query types as before. The
  answer is then built from the index for the reader's time zone. After the
  first read of a year, the same or a narrower range makes no requests.
- **Model events.** A created or updated event is fetched again
  (`GET /calendar/v1/{id}/events/{eventID}`) if it is already cached or its
  metadata falls in a covered range (a recurring series whose start is
  before a covered range's end; an edited occurrence by its original time
  too); otherwise it is ignored. Deletions are dropped. The page's changes
  and its new model event ID are written in one transaction. `CalendarKeys`
  re-unlocks the calendar's keys. `Refresh` drops the calendar's events and
  ranges, which the next read fetches again.
- Reads and model events for one calendar are serialized, so a range
  fetched before a change cannot be stored after it.
- An event that cannot be decrypted is cached with its encrypted form, and
  decryption is retried on every read, so a later fix reaches it. Changing
  what is cached bumps a cache version, which drops old calendars.
- Without an index (it could not be opened), reads stay live, fetched on
  every request.

### Mail in the index

The index holds every message's metadata, never a body or an attachment:
subject, sender, To, CC, BCC, Reply-To, time, size, the unread, replied,
replied-all and forwarded flags, Proton's message flags (draft and sent are
read from them), label IDs, conversation ID, attachment count, address ID
and the external Message-ID. Under `mail`, the `state` record holds the
backfill's progress; `mail/messages` holds one record per message, keyed by
Proton's message ID only; `mail/touched` exists only while a backfill runs
(see below).

- **Backfill.** The first core event page applied to an index with no mail
  starts it, and its event ID is recorded as the start point: everything
  older comes from the backfill, everything newer from the event stream.
  It runs in the background and pages the whole mailbox newest first,
  `GET /mail/v4/messages` with `Page=0`, `PageSize=128`, `Sort=Time`,
  `Desc=1`, and from the second page on `EndID` (the last message of the
  page before) with `End` (its time). `EndID` is inclusive, as Bridge notes,
  so that message comes back first and is stored again; `End` keeps the
  page in place if that message was deleted in between. A page shorter than
  128 ends it. The cursor, page count and total are saved with each page in
  one transaction, so a seal or a restart resumes where it stopped. The
  total for progress is All Mail's count from `GET /mail/v4/messages/count`,
  read once when a backfill starts or resumes and then from the event
  stream's counts. A page Proton marks `Stale` is asked for again (up to
  five times at the backfill's pace, then with the error backoff); a page
  that does not move the cursor stops the backfill with an error instead of
  asking forever. Other failures are retried after 30 seconds, growing to
  5 minutes.
- **Pacing.** The backfill has its own limiter, at most one request every
  2 seconds (`BackfillInterval`), and every request still passes the
  session's limiter (2 per second by default). The backfill therefore uses
  at most a quarter of the budget, and a reader's request never waits on
  the backfill's own limiter. A mailbox of 100,000 messages takes about
  800 pages, roughly half an hour.
- **Events win.** While a backfill runs, every message an event creates,
  updates or deletes is recorded in `mail/touched` (and in memory). A
  backfill page fetched before such an event and stored after it skips
  those IDs, so it can neither overwrite a newer state nor bring a deleted
  message back. The record is dropped when the backfill completes.
- **Events.** A create stores the message's metadata. An update is merged
  field by field: only the fields the event carries replace the stored
  ones, and `LabelIDsAdded` and `LabelIDsRemoved` are applied when present.
  An update with only some fields, for a message not stored yet, is left
  for the backfill. A delete removes the record. The page's changes are
  written in one transaction before the core event ID is saved, so a
  failure retries the page.
- **Refresh.** A core `Refresh` that includes mail (or a refused core event
  ID) drops `mail` and starts the backfill again; a page of the old
  backfill still in flight is discarded.
- **Table.** Unsealing decrypts every record into an in-memory table, in
  the background (until it is loaded, queries go to Proton and core events
  wait for it). Sealing drops it. A cache version bump, or a record that
  fails authentication, drops `mail` and starts over.
- **Search.** Once the backfill is complete, `mail.Sync` answers message
  queries from the table (see [Mail reads](#mail-reads)); until then
  `ProtonSearcher` does. Without an index everything stays live.
- **Labels and counts** are fetched on the first read of an unseal and then
  changed by the core stream's `Labels` events and `MessageCounts` (merged
  per label, as an event may list only the labels whose counts changed).
  When a page has message events but no counts, the counts are read again
  on the next request. They are kept in memory only.
- **Conversations stay live.** Proton's conversation answers carry
  per-label context (the time, message and unread counts as seen from the
  label being listed) that message metadata alone does not settle without
  checking against a real account, so conversation lists and threads are
  still read from Proton.

### Server-sent events

`GET /v1/events` streams what the event loop applied, as `text/event-stream`:
`event: calendar_event` (`create`, `update`, `delete`, with `calendar_id` and
`event_id`), `event: calendar` (`create`, `update`, `delete`, `refresh`),
`event: mail_message` (`create`, `update`, `delete`, with `message_id`),
`event: mail_label` (`create`, `update`, `delete`, with `label_id`),
`event: mail` (`refresh`) and `event: session` (`sealed`, `wiped`, after
which the stream ends). Events carry IDs only; readers fetch content through
the API. Mail changes are published whether or not the backfill is
complete. An
idle stream gets a comment every 25 seconds. A reader that falls 64 changes
behind is disconnected and should reconnect and re-read.

## Calendar reads

Per calendar, once per unseal:

1. `GetCalendars` lists calendars; `GetCalendarMembers` finds the member whose
   email is one of the user's addresses (that gives the member ID and the
   address keyring to use).
2. `GetCalendarPassphrase` returns the passphrase encrypted to that member's
   address key; `CalendarPassphrase.Decrypt` decrypts it and verifies the
   signature.
3. `GetCalendarKeys` plus the passphrase gives the calendar keyring
   (`CalendarKeys.Unlock`).

Events for a range (live; with the index, only the ranges not yet covered
are fetched this way, see [Calendar in the index](#calendar-in-the-index)):

- Ask `/calendar/v1/{id}/events` with `Start`, `End`, `Timezone` and each of
  the four query types (part-day and full-day events inside the window, and
  recurring events whose series began before it), paging 100 at a time until
  a page comes back short. That is how the web client asks.
  `GetAllCalendarEvents` is not used for ranges: it counts every event in the
  calendar, ignoring the filter, and requests every page in parallel.
- Each event's parts are decrypted with the session key that belongs to them:
  shared parts and attendee parts with `SharedKeyPacket`, calendar parts with
  `CalendarKeyPacket`, both unlocked by the calendar keyring.
  `CalendarEventPart.Decode` does the decryption.
- An invitation Proton added to the calendar by itself carries
  `AddressKeyPacket` and `AddressID` instead of `SharedKeyPacket`: the
  organizer could seal the session key only to the invitee's address key.
  The library copy decodes these fields on `CalendarEvent`, and the service
  opens that event's key packets with the address keyring, as the web
  client does. An address the session has not unlocked (in a shared
  calendar, typically another member's invitation) is reported as that
  event's error, and the event is still served as private busy time: its
  signed parts are plain iCalendar, so times, recurrence, status and
  transparency are known while the summary and other encrypted fields stay
  empty (`private: true`). Free/busy counts it. Signature checks are done
  separately so an unverifiable part (an organizer outside the account, or an
  older event signed in text mode) still reads, with its status reported
  (`verified`, `unverified`, `failed`) instead of the event going missing.
- The parts' VEVENT properties are merged into one VEVENT. Attendee status
  comes from the event's `Attendees` list, matched by `X-PM-TOKEN`.
- Recurring events are expanded with `rrule-go` (through `go-ical`). An
  occurrence overridden by an edited single occurrence (same UID with
  `RECURRENCE-ID`) is replaced by it.

Free/busy is computed locally from the expanded occurrences: cancelled and
`TRANSP:TRANSPARENT` events are skipped and overlapping intervals merged.

## Mail reads

Mail is read live from Proton, one request (or a few) per API call, and
nothing is written to the account. The routes, filters and field names
follow what the web client sends:

| Reader asks for | Proton calls |
|---|---|
| labels | `GET /core/v4/labels?Type=4`, `3`, `1` (system, folders, labels) and `GET /mail/v4/messages/count` for totals and unread; with the event loop running, once per unseal and then from the event stream |
| message list | the local index once its backfill is complete; until then `GET /mail/v4/messages` with `Page`, `PageSize`, `Sort=Time`, `Desc=1` and the filters `LabelID`, `Keyword`, `From`, `Recipients`, `Subject`, `Begin`, `End`, `Unread` |
| one message | `GET /mail/v4/messages/{id}`, plus `GET /core/v4/keys?Email=` once per sender per unseal when the body is signed by someone outside the account |
| conversation list | `GET /mail/v4/conversations` with the same filters |
| one conversation | `GET /mail/v4/conversations/{id}`, then `GET /mail/v4/messages/{id}` for each message whose body it leaves out (bodies only on request, at most 50) |
| attachment | `GET /mail/v4/messages/{id}` for the key packets, then `GET /mail/v4/attachments/{id}` |

- **No read side effects.** Reading a message or conversation does not mark
  it read: the web client fetches a message and then marks it read with a
  separate `PUT /mail/v4/messages/read` (or `.../conversations/read`), and
  this service never makes those calls. The fake Proton in the tests refuses
  every method but GET, and the tests check that a read leaves a message
  unread.
- **Routes go-proton-api lacks.** Upstream go-proton-api has no
  conversation calls, its `MessageFilter` has no sender, recipient, date or
  unread filter, and its message types drop `ConversationID`. The library
  copy adds them (`ListConversations`, `GetConversation`,
  `ListMessageMetadata` with the web client's query parameters,
  `MessageMetadata.ConversationID`), so they share the client's rate
  limiter, headers, retries and token refresh: an expired access token is
  refreshed and the read retried as for any other call.
- **Decryption.** The body is decrypted with the keyring of the address that
  received it (`AddressID`). Most bodies are a bare `text/plain` or
  `text/html` document; mail that arrived PGP/MIME-encrypted is the whole
  MIME tree, which is walked for its text and HTML parts (charsets decoded)
  and its attachments, listed as `embedded`. An HTML-only body also gets a
  plain-text rendering. A body that does not decrypt is reported in the
  message's `error` with its metadata and headers still returned.
- **Signatures** are reported, never fatal, as for calendar: `verified`,
  `unverified` (signed, but by no key known for the sender: an outside
  sender, or a key Proton no longer lists), `failed`, or `unsigned`. The
  body's embedded signature is checked against the account's own keys for
  mail it sent, otherwise against the sender's keys from
  `/core/v4/keys` (fetched only when the body turns out to be signed).
  Attachments carry a detached armored signature, checked the same way. A
  PGP/MIME `multipart/signed` part is not checked and reads `unverified`.
- **Attachments** are decrypted from their key packets and data packet in
  memory, at most 32 MiB (Proton caps a message's attachments at 25 MB).
- **Search.** Message queries go through `mail.Searcher`. `ProtonSearcher`
  passes them to Proton's own filters, and free text (`q`) becomes
  `Keyword`, which Proton matches against metadata only (subject, sender,
  recipients): bodies are encrypted on Proton's side. `mail.Sync`
  (installed with `Service.UseSync`) answers from the index once its
  backfill is complete and hands queries to `ProtonSearcher` until then.
  It applies the same filters to the same metadata: label; sender name or
  address; To, CC or BCC name or address; subject; time from `after` to
  `before`, both inclusive; unread; and `q`, split into words that must each
  appear in the subject or an address (one word behaves as Proton's
  `Keyword`). Results are newest first (ties by ID), paged the same way,
  with the same fields; `source` says which answered (`index` or `proton`).
  Bodies are not searched: they are not stored.
- **No bulk export.** Lists are pages of at most 100 (default 50), and a
  conversation decrypts at most 50 bodies per request.

## Data API (v1)

JSON over HTTP on the Unix socket (`$XDG_RUNTIME_DIR/proton-local-api/api.sock`,
mode 0600 in a 0700 directory), which needs no token: the directory is the
gate. With `--api-listen HOST:PORT` it also listens on TCP, behind
`api.Guard`:

- **Token.** Every request but the health check (below) needs
  `Authorization: Bearer <token>`, compared
  in constant time; a query-string token is never read, and the event stream
  takes the header like every other route. The token is the first set of
  `--api-token-file` (trailing newline trimmed), `--api-token` (or its
  environment form; the README steers to the file or the environment, since
  arguments show in `ps`), and a random token generated into
  `$STATE/api-token`. A configured token must be at least 32 printable
  characters without spaces. Every token failure answers the same `401
  unauthorized` body.
- **Leaving loopback.** A listener off loopback (including an empty host,
  which is every interface) starts only with a configured token. The
  generated token is for loopback only: it sits next to the session, and a
  listener others can reach should hold a secret the operator chose and can
  rotate. Config validation fails closed, so a misconfigured listener never
  starts.
- **Host.** On loopback the Host must be a loopback name, against DNS
  rebinding. `--api-hosts` names further hosts (port ignored) the listener
  answers to; off loopback with a token it is an extra check, and without
  it any Host passes there, since the token is the gate.
- **No auth.** `--insecure-no-auth` serves TCP with no API token, for a
  listener something else already guards. It cannot be combined with an API
  token, needs `--api-hosts` off loopback, logs a warning at start and puts
  a warning on the admin page.
- **Write token.** `--write-token-file` or `--write-token` sets a second
  token with the same rules, which must differ from the API token. When set,
  requests other than GET and HEAD (the write routes are the only such
  routes) accept only the write token, and the write token is accepted for
  nothing else, so a reader can hold a token that cannot write and a writer
  needs the API token as well to read. The API token on a write route is a
  token failure like any other (`401`, not `403`): the guard does not say
  which tokens exist. Without a write token the API token does both. With
  `--insecure-no-auth`, a write token still guards the writes. The socket
  ignores the write token. `--allow-writes` stays the master switch behind
  the guard.
- **Health check.** A GET or HEAD of exactly `/healthz` skips the token,
  so a liveness probe needs no secret. The guard compares the path before
  any cleaning and refuses a percent-encoded spelling, so `/healthz/`,
  `/healthzX` and `/healthz/../v1/status` still need the token. The Origin
  and Host checks still apply: a web page reached through DNS rebinding
  learns nothing, not even the session state, and a probe off loopback with
  `--api-hosts` must send one of those names. It answers only
  `{"state": "..."}`, with `200` in every state.

Requests with a browser `Origin` header are refused on every transport.

| Method and path | Step | Returns |
|---|---|---|
| `GET /healthz` | 5 | `{"state": ...}` only, `200` in every state, no token (liveness) |
| `GET /v1/status` | 2 | state, account email, sync state (event loop, index, cached calendars and ranges, mail backfill progress and last sync) |
| `GET /v1/calendars` | 2 | calendars with ID, name, color, owner address |
| `GET /v1/calendars/{id}/events?start=&end=&tz=` | 2 | occurrences as JSON, or `text/calendar` with `Accept: text/calendar` or `format=ics` |
| `GET /v1/freebusy?start=&end=&calendars=` | 2 | merged busy intervals |
| `GET /v1/mail/labels` | 3 | system folders, folders and labels with total and unread counts |
| `GET /v1/mail/messages?q=&label=&from=&to=&subject=&after=&before=&tz=&unread=&page=&page_size=` | 3 | one page of message metadata, newest first, through `mail.Searcher` (`source`: `index` or `proton`) |
| `GET /v1/mail/messages/{id}` | 3 | decrypted message: metadata, headers, text, HTML, attachment list, signature status |
| `GET /v1/mail/messages/{id}/attachments/{att}` | 3 | the decrypted attachment as a download; `X-Signature-Verification` gives its signature status |
| `GET /v1/mail/conversations?` (same filters) | 3 | one page of conversations, newest first |
| `GET /v1/mail/conversations/{id}?bodies=` | 3 | a conversation's messages, oldest first; decrypted bodies with `bodies=true` |
| `POST /v1/mail/drafts` | 4 | saves a new draft (writes only); there is no send endpoint |
| `PUT /v1/mail/drafts/{id}` | 4 | replaces a draft's sender, recipients, subject and body (writes only) |
| `POST /v1/calendars/{id}/events` | 4 | creates an event from JSON or one iCalendar VEVENT, without attendees (writes only) |
| `POST /v1/mail/labels`, `PUT /v1/mail/labels/{id}`, `DELETE /v1/mail/labels/{id}` | 4 | creates, renames or recolours, and deletes a user label (writes only) |
| `PUT`, `DELETE /v1/mail/messages/{id}/labels/{label}` | 4 | applies or removes a user label on a message (writes only) |
| `POST /v1/mail/messages/{id}/archive` | 4 | moves a message to Archive (writes only) |
| `GET /v1/events` | 3 | server-sent events: changes as the event stream reports them |
| ICS feed, CalDAV | later | read-only |

`/healthz` is for liveness only: the process answers. Readiness must not
depend on being unsealed. Sealed is the normal state after every restart,
and a reader routed away from a sealed service would get a connection error
instead of the `423 sealed` that tells it to wait for the mailbox password;
a restart to fix it would only seal it again.

Errors are `{"error": {"code": "...", "message": "..."}}`. `423` means sealed or
logged out; `404` an unknown calendar, message, conversation or attachment;
`413` an attachment over the download limit or a write body over 4 MiB;
`502` means Proton answered with an error. Writes add `403 writes_disabled`,
`403 read_only`, `400 bad_request`, `400 attendees_not_supported`,
`400 not_a_user_label`, `409 not_a_draft`, `415` and `422 refused` (see
[Writes](#writes)).

## Writes

Three kinds of write exist: saving mail drafts, user labels and Archive, and
creating calendar events. All are off unless the service starts with `--allow-writes`
(`PROTON_LOCAL_API_ALLOW_WRITES=true`). Without it the write routes answer
`403` with code `writes_disabled`, and the session's write methods
(`CreateDraft`, `UpdateDraft`, `CreateCalendarEvent`, `CreateLabel`,
`UpdateLabel`, `DeleteLabel`, `LabelMessages` and `UnlabelMessages` on
`session.Manager`),
the only path that sends a non-GET data request, refuse as well. Writes use the same
API auth as reads (the Unix socket, or TCP with the bearer token), or over
TCP the write token when one is set (see [Data API](#data-api-v1)), and
work only while unsealed (`423` otherwise). The admin page and
`/v1/status` (`session.writes_enabled`) show whether writes are on.

The session writes these routes and no others: `POST /mail/v4/messages`
(create a draft), `PUT /mail/v4/messages/{id}` with an ID-shaped `{id}`
(update a draft), `PUT /calendar/v1/{id}/events/sync` (create events),
`POST /core/v4/labels`, `PUT` and `DELETE /core/v4/labels/{id}` with an
ID-shaped `{id}` (labels), and `PUT /mail/v4/messages/label` and
`/unlabel` (apply or remove a label). Each write method checks its route
against that list before calling the library. Sending mail is `POST /mail/v4/messages/{id}`, which none of them
match; the session has no send method, and no code calls go-proton-api's
`SendDraft`: a test checks the sources, and the tests fail if the fake
sees a send request. Writes are ordinary client calls, so they keep the
client's auth, refresh, pacing and retries.

**Drafts.** The request is what the web client sends: `Message` with
`AddressID`, `Sender` (the address's display name and email), `ToList`,
`CCList`, `BCCList`, `Subject`, `Body`, `MIMEType` (`text/plain` or
`text/html`) and `Unread: 0`, plus `ExternalID` (below); on create,
`ParentID` and `Action` (0 reply, 1 reply all, 2 forward) for a reply or
forward. The body is encrypted to the sending address's primary key and
signed with it, after trailing spaces are stripped from each line, as the
web client does. This goes through
go-proton-api's `CreateDraft` and `UpdateDraft`; the library copy signs the
body (upstream only encrypts it), adds `AddressID`, and sends `Action` only
with a `ParentID`.

- `from` must be one of the account's addresses, enabled and allowed to
  send. Recipients must be bare email addresses, with an optional name.
- Proton's draft API takes no headers: a reply names its parent message
  (`parent_id`, which must exist) and Proton derives `In-Reply-To` and
  `References` from it. There is no `in_reply_to` or `references` field.
- A new draft gets a Message-ID: `ExternalID`, 21 random bytes (base64url)
  at the sending address's domain, without angle brackets, the form Proton
  reports for received mail and Proton Bridge sends for a draft it saves.
  Without it a draft has no Message-ID until it is sent, so a reader cannot
  recognise it or thread on it. An update sends the draft's `ExternalID`
  back unchanged and never makes a new one. Readers cannot set it.
- An update replaces the draft's sender, recipients, subject and body. Only
  a draft (neither sent nor received) can be updated. Attachments are out of
  scope; a draft that has some (added elsewhere) keeps them, and its sender
  cannot change, since their key packets are sealed to the old address.
- The answer is the draft read back through the normal read path, so its
  `verification` shows that what Proton stored verifies.

**Labels and Archive.** Proton files messages by label: system labels
(numeric IDs: `0` Inbox, `3` Trash, `4` Spam, `6` Archive and the rest),
user folders and user labels. A folder is exclusive, so labelling a message
with Archive moves it out of Inbox; that is how the web client archives.
Because Trash and Spam are labels too, the label routes would move mail to
Trash if they took any label, so two layers refuse that:

- The session's `LabelMessages` takes a label only if it is ID-shaped (no
  system label passes) or Archive; `UnlabelMessages`, `UpdateLabel` and
  `DeleteLabel` take ID-shaped labels only, and every message ID must be
  ID-shaped. `CreateLabel` creates top-level labels only, never folders.
- The mail service asks Proton for the account's labels before each change
  and accepts only a user label (type 1) for update, delete, apply and
  remove, so user folders are refused as well (`400 not_a_user_label`).
  Archive has its own route and no other folder is reachable.

Label actions answer per message; the library reports a refused message as
a plain error, which the API gives as `422 refused`, apart from Proton
errors for the whole call (`502`). Proton requires a
colour, so a new label without one gets `#8080FF`. Like a draft, a label
change reaches the index and `/v1/events` through the event stream
(message events with the new `LabelIDs`, label events for the label list),
and the API runs one event loop tick before it answers.

**Calendar events.** An event comes as JSON (summary, description,
location, start and end in an IANA time zone or as all-day dates, RRULE,
status, transparency) or as one iCalendar VEVENT. It is built as the web
client builds a new event:

1. UID (21 random bytes, `@proton-local-api`), DTSTAMP and `SEQUENCE:0` are
   added when missing; DURATION becomes DTEND; a DTEND that says no more
   than DTSTART (a one-day all-day event, or a zero-length one) is left out.
   Times must carry an IANA TZID or be UTC; floating times, VALARMs,
   RECURRENCE-ID and `X-PM-*` properties are refused. Other unsupported
   properties are dropped and listed in the answer (`ignored`).
2. The properties are split as Proton stores them: shared signed (UID,
   DTSTAMP, DTSTART, DTEND, RRULE, EXDATE, SEQUENCE), shared encrypted
   (UID, DTSTAMP, CREATED, SUMMARY, DESCRIPTION, LOCATION), calendar signed
   (UID, DTSTAMP, EXDATE, STATUS, TRANSP) and calendar encrypted (UID,
   DTSTAMP, COMMENT). Shared parts are always sent; calendar parts only
   when they hold more than UID and DTSTAMP. Each part is a VCALENDAR
   (`PRODID:-//proton-local-api//EN`) with lines folded at 75 octets and no
   final line break.
3. The shared parts get a new session key, and the calendar encrypted part
   (when there is one) another; each is sealed to the calendar's primary
   key (`SharedKeyPacket`, `CalendarKeyPacket`). Every part is signed,
   detached and over its bytes, by the primary key of the member's
   address; an encrypted part is the binary data packet, base64.
4. `PUT /calendar/v1/{id}/events/sync` with `MemberID` and one
   `{Overwrite: 0, Event: {Permissions: 1, IsPersonalSingleEdit: false,
   Notifications: null, Color: null, VideoConferencingData: null,
   SharedKeyPacket, SharedEventContent, CalendarKeyPacket?,
   CalendarEventContent?, Attendees: []}}`. `Notifications: null` means the
   calendar's default notifications. Proton answers per event; anything but
   code 1000 with an event is an error. The library copy's
   `CreateCalendarEvent` sends it.

The answer is the created event, decrypted from Proton's answer through the
normal read path with its signature status. The calendar must be a normal
calendar the member may write to (`403 read_only` otherwise).

**Why no attendees.** An event with attendees is an invitation: saving it
means sending invitation email (the web client sends it, as iCalendar mail,
right after the save), and every later change or reply sends more. Sending
mail is out of scope, so an event with `ATTENDEE` or `ORGANIZER` is refused
with `400 attendees_not_supported` before anything reaches Proton.

**Writes and the index.** Nothing is put into the index by hand. A create
changes the calendar's model events like any other change, so the event
reaches the index (when its calendar is tracked and the event falls in a
covered range) and `/v1/events` through the normal model event path. So
that the next read sees it, the API runs one event loop tick (`Loop.Sync`)
before it answers, as the web client calls its event manager after a save;
if that tick fails, the next regular one catches up.

## Admin page

`http://127.0.0.1:4530/` by default. It shows the session state, the
account, whether writes are enabled, and sync state (event loop state, last sync and change, index,
what calendar has cached, and mail as one row: `backfilling n/total` or
`ready, n messages`, with its last sync), and it offers login, 2FA, unseal, seal, revoke session,
and wipe cache.

- **Host.** Every request's Host must be a loopback name (`localhost`,
  `127.0.0.1`, `[::1]`, any port) or one named in `--admin-hosts` (bare
  names or IPs, port ignored, case-insensitive, parsed like `--api-hosts`),
  against DNS rebinding; otherwise `403`. `--admin-hosts` does not move the
  listener off loopback; it is for a local alias, the name a port forward
  uses, or the names the page is reached by once an admin token lets it
  leave loopback. The check comes first, so a foreign Host gets `403`
  without a password prompt. A listener off loopback with no
  `--admin-hosts` logs a warning at start, since browsers reaching it by
  its address would be refused.
- **Admin token.** `--admin-token-file` or `--admin-token` (or their
  environment forms, which the README steers to) sets a token with the API
  token's rules. When set, every request, GET pages and form posts alike,
  needs HTTP Basic auth with the token as the password; the user name is
  ignored. Basic rather than a bearer token because the page has no
  scripts, and a browser attaches Basic credentials to its own form posts
  and redirects but cannot add a bearer header to them. The password is
  compared in constant time, and every failure (no header, another scheme,
  a malformed header, a wrong password) answers the same `401` with
  `WWW-Authenticate: Basic realm="proton-local-api admin"`, so the browser
  prompts. Only with a token may `--admin-listen` leave loopback; without
  one, config validation refuses to start, and there is no
  `--insecure` escape, since the page takes the account and mailbox
  passwords. The token must differ from the API token (configured or
  generated) and the write token, so that a data API client cannot revoke
  the session through the page. The Host, cross-site and form token checks
  apply with or without it. Token failures are logged, not throttled: the
  throttle is process-wide, so counting them would let anyone who reaches
  the port lock the operator out of login and unseal, and a token of at
  least 32 characters is not guessed online.
- **Cross-site requests.** Every request other than GET and HEAD needs
  `Sec-Fetch-Site: same-origin` when the browser sends that header, and an
  `Origin` naming the page's own scheme, host and port whenever one is sent
  (`null` never matches). `same-site`, `cross-site` and `none` are refused
  with `403`. A request with neither header is accepted: browsers send
  `Origin` on every cross-origin POST, so only a client that is not a
  browser (curl, a script) sends neither, and a web page gains nothing by
  it. Every POST also needs the per-process form token from the page. The
  page sets `Referrer-Policy: same-origin`, since under `no-referrer`
  browsers send `Origin: null` on its own forms.
- **Throttle.** Login, 2FA and unseal test a secret, so their failures are
  counted, process-wide and in memory (there is one operator). Five failures
  within a minute are free; the fifth starts a one-minute wait, and each
  failure after it doubles the wait, up to fifteen minutes. Any failure
  counts, since the page cannot always tell a wrong secret from another
  error. A success clears the count, except a password still waiting on its
  2FA code, which would otherwise let codes be guessed a few at a time
  between fresh logins. An hour without a failure also clears it. During a
  wait those routes answer `429` with `Retry-After` and a plain page giving
  the wait, before anything is sent to Proton or tried against the keys.
  Attempts run one at a time, so parallel requests cannot slip past the
  count.

## Request behavior

- The service does not present itself as an official Proton client. It sends
  `x-pm-appversion: Other` (the value hydroxide has used since 2023) and the
  User-Agent `proton-local-api/<version>`; both can be overridden. The Drive
  SDK's third-party shape with `mail` for `drive`
  (`external-mail-proton_local_api@0.1.0-alpha+<commit>`) was refused by the
  mail API with code 5002, "Invalid app version".
- A refresh refused for any reason other than an invalid refresh token (code
  10013) keeps the saved session, so a rejected header costs no login.
- A token bucket in front of the client caps sustained outgoing requests
  (default 2 per second, burst 10). `go-proton-api` already honors
  `429`/`503` with `Retry-After`.
- Calendar keyrings are cached for the life of an unseal. Event ranges are
  fetched once, on request, and then kept current through the event stream:
  per tick, one core events request plus one model events request per
  tracked calendar, and one event fetch per change in a cached range. There
  is no prefetch beyond what readers ask for.
- Mail bodies and attachments are fetched on request, decrypted in memory
  and never written to disk. Message metadata is fetched once by the
  backfill (one request every 2 seconds at most, see
  [Mail in the index](#mail-in-the-index)) and then kept current by the
  core event stream, which needs no mail requests of its own. Senders'
  public keys are cached for the life of an unseal.

## Package layout

```
cmd/proton-local-api/   main: flags, wiring, listeners, signal handling
internal/config/        flags and environment, state and runtime directories
internal/store/         session.json and other on-disk state (atomic, 0600)
internal/session/       state machine: login, 2FA, refresh persistence, unseal, seal, revoke;
                        outgoing request pacing; the write gate and route list (write.go)
internal/index/         encrypted local index: wrapped key, sealed records in bbolt
internal/eventloop/     core event loop, index lifecycle, change broadcast
internal/calendar/      calendar keyrings, range queries, part decryption, VEVENT merge,
                        recurrence expansion, free/busy, iCalendar output; indexed
                        ranges and model event sync (sync.go); event creation (create.go)
internal/mail/          labels, message and conversation queries (Searcher), message and
                        attachment decryption, signature status, MIME bodies; drafts
                        (draft.go); metadata backfill, mail events and local search
                        (sync.go, localsearch.go)
internal/api/           data API handlers and the transport guard (Unix socket, TCP)
internal/admin/         admin page and its handlers
internal/protontest/    test fixtures: go-proton-api's fake server, plus calendar and mail
                        backends that encrypt events, messages and attachments the way
                        Proton stores them, and fakes of the draft and event writes
```

## Testing

- Unit tests per package.
- `internal/protontest` starts `go-proton-api`'s fake server (SRP login,
  refresh, users, addresses, keys, salts) behind a front handler that adds
  `/calendar/v1` routes. The calendar fixture creates a calendar key, encrypts
  its passphrase to the user's address key, and stores events split into parts
  the way Proton does (optionally sealed to the address key, as invitations
  are), so the full login, refresh, unseal, calendar read path runs in
  `go test` with no network. It also keeps a model event log per calendar
  (create, update, delete, refresh), and adds calendar deletions to the
  fake's core events.
- Mail has its own fake backend under `/mail/v4` (go-proton-api's fake has no
  conversations and few filters): messages are encrypted to the user's
  address key, optionally signed by the user, another fake Proton user (whose
  keys `/core/v4/keys` publishes) or an outside key, with attachments as key
  and data packets. It applies the list filters and paging (including the
  `EndID` cursor), groups conversations, answers a conversation with
  message metadata only, and refuses every method but GET. It announces
  created, updated (whole or partial) and deleted messages, their counts
  and a mail refresh in the next core events answer, can mark list answers
  `Stale`, records when each request arrived (to check the backfill's
  pacing), and can hold a page back while a test changes the mailbox.
- Writes have their own fakes in front (`protontest/writes.go`): draft
  create and update check the sender against the user's addresses and store
  the draft for the mail fake to serve (its `ExternalID` as `Message-Id`, an
  update without one keeping the old, and a reply's `In-Reply-To` and
  `References` from its parent); the event sync endpoint opens the key
  packets with the calendar key, checks every part's signature against the
  member's address key, stores the event and logs a model event. Every
  write body is recorded, and `SendRequests` lists anything that would send.
- Manual checks run against a real account only with its owner's go-ahead. Mail
  can be cross-checked against Proton Bridge's local IMAP; the service never
  reads Bridge's vault or keychain and does not depend on Bridge.

## Open items

- **Mail search over bodies** would need bodies, which are not stored.
  Conversations are read live (see [Mail in the index](#mail-in-the-index)).
- **Not handled from the core stream yet:** address and user key changes
  (keys are re-read at the next unseal), calendar settings, alarms,
  subscriptions and shared-calendar URLs.
- **No eviction:** covered ranges only grow until a refresh or a wipe.
- **To confirm with the first real writes** (the fake implements what the
  web client sends): that Proton accepts the draft request as built here
  and fills `In-Reply-To` and `References` from `ParentID`; that it keeps
  a draft's `ExternalID` through an update and sends the message with it
  as its Message-ID; that the event sync accepts this payload (this
  service's `PRODID` and UID suffix, `Permissions: 1`,
  `Notifications: null`); and how both show in Proton's web apps.
- **To confirm on a real account** (the fake implements what the web client
  expects): that `/core/v4/events` carries `Calendars` and `CalendarMembers`
  (the web client reads them from `/core/v5/events`); the exact shape of
  model event `Event` metadata (`StartTime`, `EndTime`, `RRule`,
  `RecurrenceID`); whether an attendee's reply produces a model event
  update; and how Proton answers an expired core or model event ID
  (`Refresh` or a 4xx; both are handled).
- **To confirm for mail on a real account:** that a GET of
  `/mail/v4/messages` takes `EndID` with `Sort=Time` and `Desc=1` (Bridge
  sends `Sort=ID` in a method-override body; the web client pairs `End` and
  `EndID`), that `EndID` is inclusive and is a tiebreak inside `End`'s
  second rather than an ID bound, and that `PageSize=128` is accepted
  (go-proton-api pages metadata by 150); whether answers carry `Stale`;
  the shape of message events (whole metadata, or only changed fields with
  Action 3, and whether `LabelIDsAdded` and `LabelIDsRemoved` appear); that
  `/core/v4/events` carries `MessageCounts`, and whether it lists every
  label or only the changed ones; and that All Mail's total matches the
  number of messages the backfill finds (it is used only for progress).
