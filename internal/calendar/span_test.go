package calendar

import (
	"reflect"
	"testing"

	"github.com/ProtonMail/go-proton-api"
)

func TestMissingAndCover(t *testing.T) {
	covered := []span{{10, 20}, {30, 40}}

	cases := []struct {
		want span
		gaps []span
	}{
		{span{12, 18}, nil},
		{span{0, 50}, []span{{0, 10}, {20, 30}, {40, 50}}},
		{span{15, 35}, []span{{20, 30}}},
		{span{40, 45}, []span{{40, 45}}},
		{span{0, 5}, []span{{0, 5}}},
	}

	for _, c := range cases {
		if got := missing(covered, c.want); !reflect.DeepEqual(got, c.gaps) {
			t.Errorf("missing(%v) = %v, want %v", c.want, got, c.gaps)
		}
	}

	if got := cover(covered, span{20, 30}, span{45, 50}, span{0, 5}); !reflect.DeepEqual(got, []span{{0, 5}, {10, 40}, {45, 50}}) {
		t.Errorf("cover = %v", got)
	}

	if got := missing(nil, span{1, 2}); !reflect.DeepEqual(got, []span{{1, 2}}) {
		t.Errorf("missing on empty = %v", got)
	}
}

func TestWants(t *testing.T) {
	m := calMeta{Covered: []span{{100, 200}}}
	rrule := "FREQ=DAILY"
	empty := ""
	rid := int64(150)

	cases := []struct {
		name string
		meta proton.CalendarEvent
		want bool
	}{
		{"inside", proton.CalendarEvent{StartTime: 120, EndTime: 130}, true},
		{"overlapping start", proton.CalendarEvent{StartTime: 90, EndTime: 110}, true},
		{"before", proton.CalendarEvent{StartTime: 10, EndTime: 100}, false},
		{"after", proton.CalendarEvent{StartTime: 200, EndTime: 300}, false},
		{"zero length inside", proton.CalendarEvent{StartTime: 150, EndTime: 150}, true},
		{"series started before", proton.CalendarEvent{StartTime: 10, EndTime: 20, RRule: &rrule}, true},
		{"series starting after", proton.CalendarEvent{StartTime: 300, EndTime: 310, RRule: &rrule}, false},
		{"empty rrule is single", proton.CalendarEvent{StartTime: 10, EndTime: 20, RRule: &empty}, false},
		{"edit moved out of range", proton.CalendarEvent{StartTime: 500, EndTime: 510, RecurrenceID: &rid}, true},
	}

	for _, c := range cases {
		if got := m.wants(c.meta); got != c.want {
			t.Errorf("%s: wants = %v", c.name, got)
		}
	}
}
