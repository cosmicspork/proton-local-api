package proton

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/ProtonMail/gopenpgp/v2/crypto"
	"github.com/stretchr/testify/require"
)

func TestCreateDraftReq_ActionOnlyWithParent(t *testing.T) {
	plain, err := json.Marshal(CreateDraftReq{Message: DraftTemplate{AddressID: "a1"}})
	require.NoError(t, err)

	var got map[string]any
	require.NoError(t, json.Unmarshal(plain, &got))
	require.NotContains(t, got, "Action")
	require.NotContains(t, got, "ParentID")
	require.NotContains(t, got, "AttachmentKeyPackets")
	require.Equal(t, "a1", got["Message"].(map[string]any)["AddressID"])

	reply, err := json.Marshal(CreateDraftReq{ParentID: "p1", Action: ReplyAction})
	require.NoError(t, err)

	got = nil
	require.NoError(t, json.Unmarshal(reply, &got))
	require.Equal(t, "p1", got["ParentID"])
	require.Equal(t, float64(ReplyAction), got["Action"])
}

func TestClient_CreateDraftSignsBody(t *testing.T) {
	key, err := crypto.GenerateKey("draft", "draft@example.com", "x25519", 0)
	require.NoError(t, err)

	kr, err := crypto.NewKeyRing(key)
	require.NoError(t, err)

	var body []byte

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ = io.ReadAll(r.Body)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"Code": 1000, "Message": {"ID": "d1"}}`))
	}))
	defer srv.Close()

	m := New(WithHostURL(srv.URL))
	defer m.Close()

	msg, err := m.NewClient("uid", "acc", "ref").CreateDraft(t.Context(), kr, CreateDraftReq{Message: DraftTemplate{Body: "hello"}})
	require.NoError(t, err)
	require.Equal(t, "d1", msg.ID)

	var req struct{ Message struct{ Body string } }
	require.NoError(t, json.Unmarshal(body, &req))

	enc, err := crypto.NewPGPMessageFromArmored(req.Message.Body)
	require.NoError(t, err)

	dec, err := kr.Decrypt(enc, kr, crypto.GetUnixTime())
	require.NoError(t, err, "the body must decrypt and verify with the address key")
	require.Equal(t, "hello", dec.GetString())
}

func TestClient_CreateCalendarEvent(t *testing.T) {
	var body []byte

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		require.Equal(t, http.MethodPut, r.Method)
		require.Equal(t, "/calendar/v1/cal/events/sync", r.URL.Path)

		body, _ = io.ReadAll(r.Body)
		w.Header().Set("Content-Type", "application/json")

		var req struct {
			Events []struct {
				Event struct{ SharedKeyPacket string }
			}
		}
		require.NoError(t, json.Unmarshal(body, &req))

		if req.Events[0].Event.SharedKeyPacket == "refuse" {
			_, _ = w.Write([]byte(`{"Code": 1001, "Responses": [{"Index": 0, "Response": {"Code": 2001, "Error": "bad event"}}]}`))
			return
		}

		_, _ = w.Write([]byte(`{"Code": 1001, "Responses": [{"Index": 0, "Response": {"Code": 1000, "Event": {"ID": "e1"}}}]}`))
	}))
	defer srv.Close()

	m := New(WithHostURL(srv.URL))
	defer m.Close()

	c := m.NewClient("uid", "acc", "ref")

	ev, err := c.CreateCalendarEvent(t.Context(), "cal", "mem", CreateCalendarEventReq{
		Permissions:        1,
		SharedKeyPacket:    "kp",
		SharedEventContent: []CalendarEventContent{{Type: CalendarEventTypeSigned, Data: "d", Signature: "s"}},
		Attendees:          []CalendarAttendee{},
	})
	require.NoError(t, err)
	require.Equal(t, "e1", ev.ID)

	require.JSONEq(t, `{
		"MemberID": "mem",
		"Events": [{"Overwrite": 0, "Event": {
			"Permissions": 1, "IsPersonalSingleEdit": false, "Notifications": null, "Color": null,
			"VideoConferencingData": null, "SharedKeyPacket": "kp",
			"SharedEventContent": [{"Type": 2, "Data": "d", "Signature": "s"}], "Attendees": []
		}}]
	}`, string(body))

	_, err = c.CreateCalendarEvent(t.Context(), "cal", "mem", CreateCalendarEventReq{SharedKeyPacket: "refuse"})

	var apiErr *APIError
	require.ErrorAs(t, err, &apiErr)
	require.Equal(t, Code(2001), apiErr.Code)
}
