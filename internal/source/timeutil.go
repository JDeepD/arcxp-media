package source

import (
	"fmt"
	"strings"
	"time"
)

// parseFlexibleTime parses RFC3339/RFC3339Nano, MySQL DATETIME (UTC), or YYYY-MM-DD (UTC).
func parseFlexibleTime(raw string) (t time.Time, dateOnly bool, ok bool) {
	s := strings.TrimSpace(raw)
	if s == "" || strings.HasPrefix(s, "0000-00-00") {
		return time.Time{}, false, false
	}
	if len(s) == 10 {
		if parsed, err := time.Parse("2006-01-02", s); err == nil {
			return parsed.UTC(), true, true
		}
	}
	for _, layout := range []string{
		time.RFC3339Nano,
		time.RFC3339,
		"2006-01-02 15:04:05.999999",
		"2006-01-02 15:04:05",
		"2006-01-02T15:04:05.999999",
		"2006-01-02T15:04:05",
	} {
		if parsed, err := time.Parse(layout, s); err == nil {
			return parsed.UTC(), false, true
		}
	}
	return time.Time{}, false, false
}

// NormalizeTimestampUTC normalizes MySQL or RFC3339 timestamps into fixed-width
// UTC RFC3339 ("2006-01-02T15:04:05Z") so SQLite lexicographic comparisons match
// chronological order across all seeding sources.
func NormalizeTimestampUTC(raw string) string {
	s := strings.TrimSpace(raw)
	if s == "" || strings.HasPrefix(s, "0000-00-00") {
		return ""
	}
	t, _, ok := parseFlexibleTime(s)
	if !ok {
		return s
	}
	return t.UTC().Format(time.RFC3339)
}

// ParseDateBound parses a --from or --to filter string into a UTC instant.
// When endOfDay is true and raw is a date-only YYYY-MM-DD string, the bound
// expands to 23:59:59.999999Z so that the entire day is included.
func ParseDateBound(raw string, endOfDay bool) (time.Time, bool, error) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return time.Time{}, false, nil
	}
	t, dateOnly, ok := parseFlexibleTime(s)
	if !ok {
		return time.Time{}, false, fmt.Errorf("invalid date/timestamp %q (expected YYYY-MM-DD or RFC3339)", raw)
	}
	if dateOnly && endOfDay {
		t = t.Add(24*time.Hour - time.Microsecond)
	}
	return t.UTC(), true, nil
}

// formatMySQLBound formats a parsed UTC bound for MySQL DATETIME(6) comparisons.
func formatMySQLBound(t time.Time) string {
	if t.Nanosecond() != 0 {
		return t.UTC().Format("2006-01-02 15:04:05.000000")
	}
	return t.UTC().Format("2006-01-02 15:04:05")
}
