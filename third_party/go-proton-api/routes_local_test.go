package proton

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"testing"

	"github.com/stretchr/testify/require"
)

// stubClient returns a client of a server that answers each path in
// answers with its JSON, and records the requests it got.
func stubClient(t *testing.T, answers map[string]any) (*Client, *[]*http.Request) {
	t.Helper()

	var got []*http.Request

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got = append(got, r)

		res, ok := answers[r.URL.Path]
		if !ok {
			w.WriteHeader(http.StatusNotFound)
			_, _ = w.Write([]byte(`{"Code": 2501, "Error": "not found"}`))

			return
		}

		w.Header().Set("Content-Type", "application/json")
		require.NoError(t, json.NewEncoder(w).Encode(res))
	}))
	t.Cleanup(srv.Close)

	m := New(WithHostURL(srv.URL))
	t.Cleanup(m.Close)

	return m.NewClient("uid", "acc", "ref"), &got
}

func TestClient_ListMessageMetadata(t *testing.T) {
	c, got := stubClient(t, map[string]any{
		"/mail/v4/messages": map[string]any{
			"Code":     SuccessCode,
			"Total":    7,
			"Stale":    1,
			"Messages": []map[string]any{{"ID": "m1", "ConversationID": "c1"}},
		},
	})

	q := url.Values{"Page": {"0"}, "PageSize": {"50"}, "From": {"a@example.com"}, "EndID": {"m0"}}

	res, err := c.ListMessageMetadata(t.Context(), q)
	require.NoError(t, err)
	require.Equal(t, 7, res.Total)
	require.True(t, bool(res.Stale))
	require.Equal(t, "c1", res.Messages[0].ConversationID)

	require.Len(t, *got, 1)
	require.Equal(t, http.MethodGet, (*got)[0].Method)
	require.Equal(t, q, (*got)[0].URL.Query())
}

func TestClient_Conversations(t *testing.T) {
	c, got := stubClient(t, map[string]any{
		"/mail/v4/conversations": map[string]any{
			"Code":          SuccessCode,
			"Total":         1,
			"Conversations": []map[string]any{{"ID": "c1", "Senders": []map[string]any{{"Name": "A", "Address": "a@example.com"}}}},
		},
		"/mail/v4/conversations/c1": map[string]any{
			"Code":         SuccessCode,
			"Conversation": map[string]any{"ID": "c1", "NumMessages": 2, "Labels": []map[string]any{{"ID": "0", "ContextNumUnread": 1}}},
			"Messages":     []map[string]any{{"ID": "m1", "ConversationID": "c1"}, {"ID": "m2", "ConversationID": "c1"}},
		},
	})

	page, err := c.ListConversations(t.Context(), url.Values{"LabelID": {"0"}})
	require.NoError(t, err)
	require.Equal(t, 1, page.Total)
	require.Equal(t, "a@example.com", page.Conversations[0].Senders[0].Address)
	require.Equal(t, "0", (*got)[0].URL.Query().Get("LabelID"))

	conv, msgs, err := c.GetConversation(t.Context(), "c1")
	require.NoError(t, err)
	require.Equal(t, 2, conv.NumMessages)
	require.Equal(t, []ConversationLabel{{ID: "0", ContextNumUnread: 1}}, conv.Labels)
	require.Len(t, msgs, 2)

	_, _, err = c.GetConversation(t.Context(), "a/b")
	require.Error(t, err)
	require.Equal(t, "/mail/v4/conversations/a%2Fb", (*got)[len(*got)-1].URL.EscapedPath())
}

func TestClient_CalendarModelEvents(t *testing.T) {
	c, _ := stubClient(t, map[string]any{
		"/calendar/v1/cal/modelevents/latest": map[string]any{"Code": SuccessCode, "CalendarModelEventID": "me1"},
		"/calendar/v1/cal/modelevents/me1": map[string]any{
			"Code":                 SuccessCode,
			"CalendarModelEventID": "me2",
			"More":                 1,
			"Refresh":              0,
			"CalendarEvents": []map[string]any{
				{"ID": "e1", "Action": 1, "Event": map[string]any{"ID": "e1", "StartTime": 10, "EndTime": 20, "RRule": "FREQ=DAILY", "RecurrenceID": nil}},
				{"ID": "e2", "Action": 0},
			},
			"CalendarKeys": []map[string]any{{"ID": "k1", "Action": 1}},
		},
	})

	latest, err := c.GetLatestCalendarModelEventID(t.Context(), "cal")
	require.NoError(t, err)
	require.Equal(t, "me1", latest)

	res, err := c.GetCalendarModelEvents(t.Context(), "cal", latest)
	require.NoError(t, err)
	require.Equal(t, "me2", res.CalendarModelEventID)
	require.True(t, bool(res.More))
	require.False(t, bool(res.Refresh))
	require.Len(t, res.CalendarEvents, 2)
	require.Equal(t, "FREQ=DAILY", *res.CalendarEvents[0].Event.RRule)
	require.Nil(t, res.CalendarEvents[0].Event.RecurrenceID)
	require.Nil(t, res.CalendarEvents[1].Event)
	require.Equal(t, EventDelete, res.CalendarEvents[1].Action)
	require.Len(t, res.CalendarKeys, 1)
}
