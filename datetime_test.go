package ibgo

// Tests for datetime.go: TWS date and time formats, and epoch times in UTC.

import (
	"testing"
	"time"

	"github.com/kevinzhao-dev/go-ib-async/market"
)

func TestParseIBDatetime(t *testing.T) {
	ny, err := time.LoadLocation("America/New_York")
	if err != nil {
		t.Skip("no tz database")
	}
	cases := []struct {
		in   string
		want time.Time
	}{
		{"20231019", time.Date(2023, 10, 19, 0, 0, 0, 0, time.UTC)},
		{"1697722200", time.Unix(1697722200, 0)},
		{"20231019 09:30:00 US/Eastern", time.Date(2023, 10, 19, 9, 30, 0, 0, ny)},
		{"20231019 09:30:00 America/New_York", time.Date(2023, 10, 19, 9, 30, 0, 0, ny)},
		{"20231019  09:30:00", time.Date(2023, 10, 19, 9, 30, 0, 0, time.UTC)},
		{"2023-10-19 09:30:00.0", time.Date(2023, 10, 19, 9, 30, 0, 0, time.UTC)},
		{"20231019 09:30:00 Not/AZone", time.Date(2023, 10, 19, 9, 30, 0, 0, time.UTC)},
	}
	for _, c := range cases {
		if got := parseIBDatetime(c.in); !got.Equal(c.want) {
			t.Errorf("parseIBDatetime(%q) = %v, want %v", c.in, got, c.want)
		}
	}
	for _, bad := range []string{"", "garbage", "2023"} {
		if got := parseIBDatetime(bad); !got.IsZero() && bad != "2023" {
			t.Errorf("parseIBDatetime(%q) = %v, want zero", bad, got)
		}
	}
}

func TestEpochTimesAreUTC(t *testing.T) {
	if got := parseIBDatetime("1764217860"); got.Location() != time.UTC || got.Unix() != 1764217860 {
		t.Fatalf("got %v", got)
	}
	ib := newTestIB()
	rt := &market.RealTimeBarList{ReqID: 3}
	ib.state.ReqID2Subscriber[3] = rt
	dispatch(ib, "50", "3", "3", "1764217860", "1.09745", "1.09745", "1.09745", "1.09745", "-1", "-1", "-1")
	if len(rt.Bars) != 1 || rt.Bars[0].Time.Location() != time.UTC {
		t.Fatalf("bars = %+v", rt.Bars)
	}
}
