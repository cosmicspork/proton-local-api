package proton

// CalendarModelEvents is one page of a calendar's model events: what
// changed in the calendar since a model event ID.
type CalendarModelEvents struct {
	CalendarModelEventID string

	// Refresh asks the client to refetch the calendar: Proton cannot list
	// what changed.
	Refresh Bool
	More    Bool

	CalendarEvents []CalendarModelEventChange

	// CalendarKeys lists calendar key changes; a change means the calendar
	// must be unlocked again.
	CalendarKeys []EventItem
}

// CalendarModelEventChange is an event created, updated or deleted. Event
// holds its unencrypted fields (times, recurrence), not its parts; it is
// nil for a deletion.
type CalendarModelEventChange struct {
	EventItem

	Event *CalendarEvent
}
