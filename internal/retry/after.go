package retry

import (
	"math"
	"net/http"
	"strconv"
	"strings"
	"time"
)

// AfterDeadline parses Retry-After seconds or an HTTP date.
func AfterDeadline(now time.Time, header string) (time.Time, bool) {
	header = strings.TrimSpace(header)
	if seconds, err := strconv.ParseInt(header, 10, 64); err == nil &&
		seconds >= 0 && seconds <= math.MaxInt64/int64(time.Second) {
		return now.Add(time.Duration(seconds) * time.Second), true
	}
	if date, err := http.ParseTime(header); err == nil {
		if date.Before(now) {
			return now, true
		}
		return date, true
	}
	return time.Time{}, false
}
