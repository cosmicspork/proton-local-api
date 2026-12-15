package proton

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"

	"github.com/go-resty/resty/v2"
)

// CreateCalendarEventReq is a new event as the web client sends it to the
// events sync endpoint. Its parts are already encrypted and signed.
type CreateCalendarEventReq struct {
	Permissions          CalendarPermissions
	IsPersonalSingleEdit bool

	// Notifications nil means the calendar's defaults.
	Notifications         []CalendarNotification
	Color                 *string
	VideoConferencingData json.RawMessage

	SharedKeyPacket      string
	SharedEventContent   []CalendarEventContent
	CalendarKeyPacket    string                 `json:",omitempty"`
	CalendarEventContent []CalendarEventContent `json:",omitempty"`

	Attendees []CalendarAttendee
}

// CalendarEventContent is one part of an event being written.
type CalendarEventContent struct {
	Type      CalendarEventType
	Data      string
	Signature string
}

// CalendarNotification is a reminder: Type 0 is an email, 1 a device
// notification; Trigger an iCalendar duration.
type CalendarNotification struct {
	Type    int
	Trigger string
}

// CreateCalendarEvent creates one event in a calendar as the member
// memberID and returns it as Proton stored it.
func (c *Client) CreateCalendarEvent(ctx context.Context, calendarID, memberID string, event CreateCalendarEventReq) (CalendarEvent, error) {
	type create struct {
		Overwrite int
		Event     CreateCalendarEventReq
	}

	req := struct {
		MemberID string
		Events   []create
	}{MemberID: memberID, Events: []create{{Event: event}}}

	var res struct {
		Responses []struct {
			Index    int
			Response struct {
				Code  Code
				Error string
				Event *CalendarEvent
			}
		}
	}

	if err := c.do(ctx, func(r *resty.Request) (*resty.Response, error) {
		return r.SetBody(req).SetResult(&res).Put("/calendar/v1/" + url.PathEscape(calendarID) + "/events/sync")
	}); err != nil {
		return CalendarEvent{}, err
	}

	if len(res.Responses) != 1 {
		return CalendarEvent{}, fmt.Errorf("event sync answered %d responses for one event", len(res.Responses))
	}

	r := res.Responses[0].Response
	if r.Code != SuccessCode || r.Event == nil {
		msg := r.Error
		if msg == "" {
			msg = "event was not created"
		}

		return CalendarEvent{}, &APIError{Status: http.StatusUnprocessableEntity, Code: r.Code, Message: msg}
	}

	return *r.Event, nil
}
