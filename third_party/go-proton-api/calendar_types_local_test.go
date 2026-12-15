package proton

import (
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestCalendar_DecodesMembersAndAddressSeal(t *testing.T) {
	var cal Calendar

	require.NoError(t, json.Unmarshal([]byte(`{
		"ID": "c1",
		"Members": [{
			"ID": "m1", "Email": "a@example.com", "AddressID": "a1", "Name": "Work",
			"Description": "d", "Color": "#fff", "Display": 1, "Priority": 2, "Flags": 1, "CalendarID": "c1"
		}]
	}`), &cal))

	require.Equal(t, []CalendarMember{{
		ID: "m1", Email: "a@example.com", AddressID: "a1", Name: "Work", Description: "d",
		Color: "#fff", Display: true, Priority: 2, Flags: CalendarFlagActive, CalendarID: "c1",
	}}, cal.Members)

	var ev CalendarEvent

	require.NoError(t, json.Unmarshal([]byte(`{"ID": "e1", "AddressKeyPacket": "kp", "AddressID": "a1"}`), &ev))
	require.Equal(t, "kp", ev.AddressKeyPacket)
	require.Equal(t, "a1", ev.AddressID)
}
