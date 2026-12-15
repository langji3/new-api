package service

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestUsageCalendarWindows(t *testing.T) {
	for _, tc := range []struct{ now, period, start, end string }{
		{"2026-12-15 13:45:00", "last_month_rolling", "2026-11-15 13:45:00", "2026-12-15 13:45:01"},
		{"2026-12-15 13:45:00", "last_month", "2026-11-01 00:00:00", "2026-12-01 00:00:00"},
		{"2024-03-31 09:02:03", "last_month_rolling", "2024-02-29 09:02:03", "2024-03-31 09:02:04"},
		{"2025-03-31 09:02:03", "last_month_rolling", "2025-02-28 09:02:03", "2025-03-31 09:02:04"},
		{"2026-01-30 19:00:00", "last_month_rolling", "2025-12-30 19:00:00", "2026-01-30 19:00:01"},
	} {
		now, err := time.ParseInLocation(time.DateTime, tc.now, reportLocation)
		require.NoError(t, err)
		window, err := (ReportPeriod{Period: tc.period}).window(now.UTC(), 365*86400)
		require.NoError(t, err)
		assert.Equal(t, tc.start, time.Unix(window.From, 0).In(reportLocation).Format(time.DateTime))
		assert.Equal(t, tc.end, time.Unix(window.To, 0).In(reportLocation).Format(time.DateTime))
	}
}
