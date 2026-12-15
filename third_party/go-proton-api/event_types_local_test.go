package proton

import (
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestEvent_DecodesCalendarsAndCounts(t *testing.T) {
	const page = `{
		"EventID": "ev2",
		"More": 1,
		"Messages": [
			{"ID": "m1", "Action": 2, "Message": {"ID": "m1", "Unread": 0}},
			{"ID": "m2", "Action": 0}
		],
		"MessageCounts": [{"LabelID": "0", "Total": 3, "Unread": 1}],
		"Calendars": [
			{"ID": "c1", "Action": 1, "Calendar": {"ID": "c1", "Type": 0}},
			{"ID": "c2", "Action": 0}
		],
		"CalendarMembers": [{"ID": "mem1", "Action": 2, "Member": {"ID": "mem1", "CalendarID": "c1"}}]
	}`

	var res struct {
		Event

		More Bool
	}

	require.NoError(t, json.Unmarshal([]byte(page), &res))

	require.Equal(t, "ev2", res.EventID)
	require.True(t, bool(res.More))

	require.Len(t, res.Messages, 2)
	require.Equal(t, "m1", res.Messages[0].ID)
	require.Equal(t, EventUpdate, res.Messages[0].Action)
	require.JSONEq(t, `{"ID": "m1", "Unread": 0}`, string(res.Messages[0].RawMessage))
	require.Equal(t, EventDelete, res.Messages[1].Action)
	require.Nil(t, res.Messages[1].RawMessage)

	require.Equal(t, []MessageGroupCount{{LabelID: "0", Total: 3, Unread: 1}}, res.MessageCounts)

	require.Len(t, res.Calendars, 2)
	require.Equal(t, "c1", res.Calendars[0].Calendar.ID)
	require.Equal(t, EventCreate, res.Calendars[0].Action)
	require.Equal(t, EventDelete, res.Calendars[1].Action)

	require.Len(t, res.CalendarMembers, 1)
	require.Equal(t, "c1", res.CalendarMembers[0].Member.CalendarID)
}
