package timeparser

import (
	"errors"
	"strings"
	"time"
)

var (
	errEmptyInputString  = errors.New("input string is empty")
	errFailedtoParseTime = errors.New("failed to parse time")
)

func ParseUTC(timestampString string) (time.Time, error) {
	datetime := strings.TrimSpace(timestampString)
	if datetime == "" {
		return time.Time{}, errEmptyInputString
	}

	datetime = preferNumericZone(datetime)

	for _, format := range &dateFormats {
		timestamp, err := time.ParseInLocation(format, datetime, time.UTC)
		if err != nil {
			continue
		}

		// Go assigns unknown abbreviations a zero offset. Only correct
		// name-only layouts: an explicit numeric offset takes precedence.
		if strings.Contains(format, "MST") && !strings.Contains(format, "-07") {
			zone, _ := timestamp.Zone()

			hours, known := zoneHours[zone]
			if !known {
				continue
			}

			timestamp = timestamp.Add(-time.Duration(hours) * time.Hour)
		}

		return timestamp.UTC(), nil
	}

	return time.Time{}, errFailedtoParseTime
}

// Go treats UTC specially even alongside an explicit offset, and consumes
// the hour in GMT+03:00. Strip redundant labels before parsing the offset.
func preferNumericZone(value string) string {
	sign := strings.LastIndexAny(value, "+-")
	if sign < 0 || !strings.Contains(value[:sign], ":") {
		return value
	}

	const letters = "ABCDEFGHIJKLMNOPQRSTUVWXYZ"

	before, after := value[:sign], value[sign:]
	label := strings.TrimRight(before, " ")

	prefix := strings.TrimRight(label, letters)
	if len(label)-len(prefix) >= len("UTC") && strings.HasSuffix(prefix, " ") {
		return prefix + after
	}

	offset := strings.TrimRight(after, letters)
	if strings.HasSuffix(offset, " ") && strings.Trim(offset, "+-0123456789: ") == "" {
		return before + strings.TrimSpace(offset)
	}

	return value
}

const (
	centralEurope = 1
	easternEurope = 2
	japan         = 9
	eastAustralia = 10
)

// Fixed feed abbreviations in hours east of UTC, independent of the host's local zone.
var zoneHours = map[string]int{ //nolint:gochecknoglobals // read-only lookup
	"UTC": 0, "GMT": 0, "JST": japan,
	"CET": centralEurope, "CEST": centralEurope + 1,
	"EET": easternEurope, "EEST": easternEurope + 1,
	"AEST": eastAustralia, "AEDT": eastAustralia + 1,
	"EST": -5, "EDT": -4, "CST": -6, "CDT": -5,
	"MST": -7, "MDT": -6, "PST": -8, "PDT": -7,
}
