package timeparser_test

import (
	"mynews/internal/pkg/timeparser"
	"testing"
	"time"
)

func TestParseUTCZones(t *testing.T) {
	t.Parallel()

	for input, hour := range map[string]int{
		"Mon,02 January 2006 15:30:00 UTC":    15,
		"Mon,2 Jan 2006 15:04:05 UTC":         15,
		"Mon, Jan 2 2006 09:00:00 -0700":      16,
		"Wed, 26 Aug 2026 09:00:00 PDT":       16,
		"Wed, 26 Aug 2026 09:00:00 PST":       17,
		"Wed, 5 Aug 2026 09:00:00 EDT":        13,
		"Wed, 26 Aug 2026 09:00:00 -0200 PDT": 11,
		"Wed, 26 Aug 2026 09:00:00 PST +0300": 6,
		"Wed, 26 Aug 2026 09:00:00 UTC +0300": 6,
		"Wed, 26 Aug 2026 09:00:00 -0200 UTC": 11,
		"Wed, 26 Aug 2026 09:00:00 XYZ +0300": 6,
		"Wed, 26 Aug 2026 09:00:00 GMT+03:00": 6,
		"Wed, 26 Aug 2026 09:00:00":           9,
		"2026-08-26T09:00:00+05:00":           4,
		"2026-08-26 09:00:00 JST":             0,
	} {
		got, err := timeparser.ParseUTC(input)
		if err != nil || got.Location() != time.UTC || got.Hour() != hour {
			t.Errorf("ParseUTC(%q) = %v, %v; want hour %d UTC", input, got, err, hour)
		}
	}
}

func TestNamedZones(t *testing.T) {
	t.Parallel()

	for zone, hour := range map[string]int{
		"UTC": 12, "GMT": 12, "JST": 3, "CET": 11, "CEST": 10, "EET": 10, "EEST": 9,
		"AEST": 2, "AEDT": 1, "EST": 17, "CST": 18, "CDT": 17, "MST": 19, "MDT": 18,
	} {
		got, err := timeparser.ParseUTC("Wed, 26 Aug 2026 12:00:00 " + zone)
		if err != nil || !got.Equal(time.Date(2026, time.August, 26, hour, 0, 0, 0, time.UTC)) {
			t.Errorf("%s: got %v, %v; want hour %d UTC", zone, got, err, hour)
		}
	}

	for _, zone := range []string{"XYZ", "IST"} {
		_, err := timeparser.ParseUTC("Wed, 26 Aug 2026 12:00:00 " + zone)
		if err == nil {
			t.Errorf("accepted ambiguous or unknown zone %s", zone)
		}
	}
}
