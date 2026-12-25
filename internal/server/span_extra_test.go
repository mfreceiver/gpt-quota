package server

import (
	"testing"
	"time"
)

func TestShortWindowSpanFormat(t *testing.T) {
	day := time.Date(2026, 10, 30, 22, 0, 0, 0, quotaTZ)
	reset := day.Add(5 * time.Hour) // 03:00 next day
	mw := MeterWindow{Kind: "primary", UsedPercent: ptrF(10), WindowSeconds: ptrI(18000),
		ResetAt: ptrI(reset.Unix()), ResetAfterSecs: ptrI(3600), StartedAt: ptrI(day.Unix())}
	pw := renderWindow(mw, day)
	if pw.SpanTxt != "22:00~03:00(+1)" {
		t.Errorf("cross-day span = %q, want 22:00~03:00(+1)", pw.SpanTxt)
	}
	// same-day window: no (+1)
	day2 := time.Date(2026, 10, 30, 9, 0, 0, 0, quotaTZ)
	reset2 := day2.Add(5 * time.Hour)
	mw2 := MeterWindow{Kind: "primary", UsedPercent: ptrF(10), WindowSeconds: ptrI(18000),
		ResetAt: ptrI(reset2.Unix()), ResetAfterSecs: ptrI(3600), StartedAt: ptrI(day2.Unix())}
	pw2 := renderWindow(mw2, day2)
	if pw2.SpanTxt != "09:00~14:00" {
		t.Errorf("same-day span = %q, want 09:00~14:00", pw2.SpanTxt)
	}
	// 7-day window keeps MM-DD format (SpanTxt empty)
	day3 := time.Date(2026, 10, 28, 14, 35, 0, 0, quotaTZ)
	mw3 := MeterWindow{Kind: "secondary", UsedPercent: ptrF(7), WindowSeconds: ptrI(604800),
		ResetAt: ptrI(day3.Add(7 * 24 * time.Hour).Unix()), ResetAfterSecs: ptrI(429516), StartedAt: ptrI(day3.Unix())}
	pw3 := renderWindow(mw3, day3)
	if pw3.SpanTxt != "" {
		t.Errorf("long window should keep MM-DD format, got SpanTxt %q", pw3.SpanTxt)
	}
}
func ptrF(v float64) *float64 { return &v }
func ptrI(v int64) *int64     { return &v }
