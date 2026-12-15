package proton

import (
	"context"
	"net/url"

	"github.com/go-resty/resty/v2"
)

// GetLatestCalendarModelEventID returns where a calendar's model event
// stream is now.
func (c *Client) GetLatestCalendarModelEventID(ctx context.Context, calendarID string) (string, error) {
	var res struct {
		CalendarModelEventID string
	}

	if err := c.do(ctx, func(r *resty.Request) (*resty.Response, error) {
		return r.SetResult(&res).Get("/calendar/v1/" + url.PathEscape(calendarID) + "/modelevents/latest")
	}); err != nil {
		return "", err
	}

	return res.CalendarModelEventID, nil
}

// GetCalendarModelEvents returns one page of a calendar's model events
// after modelEventID.
func (c *Client) GetCalendarModelEvents(ctx context.Context, calendarID, modelEventID string) (CalendarModelEvents, error) {
	var res CalendarModelEvents

	if err := c.do(ctx, func(r *resty.Request) (*resty.Response, error) {
		return r.SetResult(&res).Get("/calendar/v1/" + url.PathEscape(calendarID) + "/modelevents/" + url.PathEscape(modelEventID))
	}); err != nil {
		return CalendarModelEvents{}, err
	}

	return res, nil
}
