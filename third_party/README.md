# third_party

## go-proton-api

`go-proton-api/` is a copy of
[ProtonMail/go-proton-api](https://github.com/ProtonMail/go-proton-api)
(MIT, see `go-proton-api/LICENSE`) at
`v0.0.0-20261211135803-5efde1c630f5`, the module as `go mod download`
fetches it. `go.mod` points the import path at it with a `replace`, so the
rest of the code imports `github.com/ProtonMail/go-proton-api` as before.

Upstream does not take outside contributions, and the service needs fields
and calls the library lacks. Keeping a thin copy lets those be ordinary
library code instead of workarounds in our own packages.

### Changes from upstream

Each change lands as its own commit touching only this directory (and the
code that uses it), and is listed here.

1. **Core events.** `Event` decodes `MessageCounts`, `Calendars`
   (`CalendarListEvent`) and `CalendarMembers` (`CalendarMemberEvent`);
   `MessageEvent.RawMessage` keeps the message as sent, since an update may
   carry only the fields that changed; `Client.GetEventPage` fetches one
   page without following `More`. (`event.go`, `event_types.go`)
2. **Conversation ID.** `MessageMetadata.ConversationID`.
   (`message_types.go`)
3. **Calendar members and address seals.** `CalendarMember` gains
   `AddressID`, `Name`, `Description`, `Priority` and `Flags` (after
   [buehler/go-proton-api](https://github.com/buehler/go-proton-api)'s
   calendar commit); `Calendar.Members` as the list sends them;
   `CalendarEvent.AddressKeyPacket` and `AddressID` for invitations sealed
   to an address key. (`calendar_types.go`, `calendar_event_types.go`)
4. **Routes upstream has no call for.** Calendar model events
   (`GetLatestCalendarModelEventID`, `GetCalendarModelEvents`, after
   buehler/go-proton-api), with `CalendarEvent.RRule` and `RecurrenceID`;
   conversations (`ListConversations`, `GetConversation`); and message
   lists with the web client's query parameters (`ListMessageMetadata`).
   New files `calendar_model_event*.go`, `conversation*.go`,
   `message_query.go`; two fields in `calendar_event_types.go`.
5. **Writes.** `CreateDraft` and `UpdateDraft` sign the body with the key
   they encrypt it to; `DraftTemplate.AddressID`; `CreateDraftReq` sends
   `Action` only with a `ParentID` (its `MarshalJSON`), and neither request
   sends an empty `AttachmentKeyPackets`. `CreateCalendarEvent` creates one
   event through the events sync endpoint, as the web client sends it.
   There is still no change to `SendDraft`, and nothing here calls it.
   (`message_send.go`, `message_draft_types.go`, `calendar_event_create.go`)

### Checks

It is upstream code, so our linters skip it (it is its own module, outside
`./...`). `make third-party` runs its `go vet` and race tests, and CI runs
them in the `go-proton-api` job. govulncheck covers the parts we import.

### Updating

Upstream moves about monthly, mostly dependency bumps. To move to a new
version: replace this directory with the new module
(`go mod download -json github.com/ProtonMail/go-proton-api@<version>`
gives its path), reapply the changes listed above, update the version here,
and move the `-proton` pins in the root `go.mod` to what its `go.mod` names.
