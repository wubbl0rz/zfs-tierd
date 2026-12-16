package main

import (
	"encoding/json"
	"io"
	"math"
	"time"
)

// jsonVersion is the "version" of every --json document. It changes
// when a field is renamed, removed or changes its meaning; new fields
// keep it.
const jsonVersion = 1

// jsonTime is a time in RFC 3339 with the offset, to the second; the
// zero time is null.
type jsonTime time.Time

func (t jsonTime) MarshalJSON() ([]byte, error) {
	if time.Time(t).IsZero() {
		return []byte("null"), nil
	}
	return json.Marshal(time.Time(t).Format(time.RFC3339))
}

// jsonSeconds is a duration in whole seconds.
func jsonSeconds(d time.Duration) int64 { return int64(d.Round(time.Second) / time.Second) }

// jsonPct rounds a percentage to one decimal.
func jsonPct(p float64) float64 { return math.Round(p*10) / 10 }

// jsonDays rounds a number of days to one decimal.
func jsonDays(d float64) float64 { return math.Round(d*10) / 10 }

// optString is s, nil (null) if empty.
func optString(s string) *string {
	if s == "" {
		return nil
	}
	return &s
}

// nonNil returns s, an empty slice if nil: an empty list is [], not null.
func nonNil[T any](s []T) []T {
	if s == nil {
		return []T{}
	}
	return s
}

// writeJSON writes v as one compact JSON document and a newline: one
// line per invocation, so the output of repeated calls can be appended
// to a file and read back line by line (JSON Lines).
func writeJSON(w io.Writer, v any) error {
	enc := json.NewEncoder(w)
	enc.SetEscapeHTML(false)
	return enc.Encode(v)
}
