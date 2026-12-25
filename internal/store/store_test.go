package store

import (
	"path/filepath"
	"sort"
	"strings"
	"testing"
	"time"
)

func open(t *testing.T) *Store {
	t.Helper()
	s, err := Open(filepath.Join(t.TempDir(), "m.db"), 90*24*time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	return s
}

func TestInsertAggregateWindowBucketing(t *testing.T) {
	s := open(t)
	base := time.Date(2026, 10, 30, 0, 0, 0, 0, time.UTC)
	// window: reset_at=base+5h, window=5h → start = base
	// in-window requests
	s.InsertRequest(base.Add(1*time.Hour), "m", 100, 0, 50, 1000, true) //nolint:errcheck
	s.InsertRequest(base.Add(2*time.Hour), "m", 0, 0, 0, 0, false)      //nolint:errcheck
	// out-of-window (before window start)
	s.InsertRequest(base.Add(-1*time.Hour), "m", 999, 0, 999, 9999, true) //nolint:errcheck

	agg, err := s.Aggregate(base)
	if err != nil {
		t.Fatal(err)
	}
	if agg.Tokens != 150 || agg.CostMicro != 1000 || agg.Count != 2 {
		t.Errorf("agg = %+v, want tokens=150 cost=1000 count=2", agg)
	}

	// bucketing must include requests after a reset boundary: window
	// resetting to base+10h with 5h window starts at base+5h; the two
	// earlier in-window rows must now be excluded.
	agg, err = s.Aggregate(base.Add(5 * time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	if agg.Count != 0 {
		t.Errorf("agg after reset boundary = %+v, want count=0", agg)
	}
}

func TestRecentNewestFirst(t *testing.T) {
	s := open(t)
	base := time.Date(2026, 10, 30, 0, 0, 0, 0, time.UTC)
	for i := 0; i < 5; i++ {
		s.InsertRequest(base.Add(time.Duration(i)*time.Minute), "m", int64(i), 0, 0, 0, true) //nolint:errcheck
	}
	rows, err := s.Recent(3)
	if err != nil {
		t.Fatal(err)
	}
	if len(rows) != 3 {
		t.Fatalf("len=%d want 3", len(rows))
	}
	if rows[0].Model != "m" || rows[0].PromptTokens != 4 {
		t.Errorf("newest-first violated: %+v", rows[0])
	}
	if rows[2].PromptTokens != 2 {
		t.Errorf("oldest of window wrong: %+v", rows[2])
	}
}

func TestPrune(t *testing.T) {
	s, err := Open(filepath.Join(t.TempDir(), "m.db"), 24*time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	now := time.Date(2026, 10, 30, 12, 0, 0, 0, time.UTC)
	s.InsertRequest(now.Add(-48*time.Hour), "m", 1, 0, 0, 0, true) //nolint:errcheck
	s.InsertRequest(now.Add(-2*time.Hour), "m", 2, 0, 0, 0, true)  //nolint:errcheck
	n, err := s.Prune(now)
	if err != nil {
		t.Fatal(err)
	}
	if n != 1 {
		t.Errorf("pruned %d, want 1", n)
	}
	rows, _ := s.Recent(10)
	if len(rows) != 1 || rows[0].PromptTokens != 2 {
		t.Errorf("survivor wrong: %+v", rows)
	}
}

func TestPruneDisabled(t *testing.T) {
	s, err := Open(filepath.Join(t.TempDir(), "m.db"), 0)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	s.InsertRequest(time.Now().Add(-365*24*time.Hour), "m", 1, 0, 0, 0, true) //nolint:errcheck
	n, err := s.Prune(time.Now())
	if err != nil || n != 0 {
		t.Errorf("prune with retention<=0 = %d, %v; want 0, nil", n, err)
	}
}

func TestAggregateByModel(t *testing.T) {
	s := open(t)
	base := time.Date(2026, 10, 30, 0, 0, 0, 0, time.UTC)
	s.InsertRequest(base.Add(time.Hour), "b", 100, 10, 50, 1000, true)    //nolint:errcheck
	s.InsertRequest(base.Add(2*time.Hour), "a", 200, 20, 100, 2000, true) //nolint:errcheck
	s.InsertRequest(base.Add(3*time.Hour), "b", 1, 0, 1, 5, false)        //nolint:errcheck
	s.InsertRequest(base.Add(-time.Hour), "a", 999, 0, 0, 9999, true)     //nolint:errcheck // before window

	rows, err := s.AggregateByModel(base)
	if err != nil {
		t.Fatal(err)
	}
	if len(rows) != 2 {
		t.Fatalf("len=%d want 2: %+v", len(rows), rows)
	}
	// sorted by model name
	if rows[0].Model != "a" || rows[0].Count != 1 || rows[0].PromptTokens != 200 ||
		rows[0].CachedTokens != 20 || rows[0].CompletionTokens != 100 || rows[0].CostMicro != 2000 {
		t.Errorf("row a = %+v", rows[0])
	}
	if rows[1].Model != "b" || rows[1].Count != 2 || rows[1].PromptTokens != 101 ||
		rows[1].CachedTokens != 10 || rows[1].CompletionTokens != 51 || rows[1].CostMicro != 1005 {
		t.Errorf("row b = %+v", rows[1])
	}

	// after a reset boundary: nothing in window
	rows, err = s.AggregateByModel(base.Add(4 * time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	if len(rows) != 0 {
		t.Errorf("after boundary rows = %+v, want empty", rows)
	}
}

func TestAggregateRangeSplit(t *testing.T) {
	s := open(t)
	base := time.Date(2026, 10, 30, 0, 0, 0, 0, time.UTC)
	s.InsertRequest(base.Add(time.Hour), "a", 100, 10, 50, 1000, true)     //nolint:errcheck
	s.InsertRequest(base.Add(2*time.Hour), "b", 200, 20, 100, 2000, false) //nolint:errcheck
	s.InsertRequest(base.Add(3*time.Hour), "c", 999, 0, 0, 9999, true)     //nolint:errcheck // outside until
	s.InsertRequest(base.Add(-time.Hour), "d", 1, 0, 0, 1, true)           //nolint:errcheck // before since

	a, err := s.AggregateRange(base, base.Add(2*time.Hour+30*time.Minute))
	if err != nil {
		t.Fatal(err)
	}
	if a.Count != 2 || a.PromptTokens != 300 || a.CachedTokens != 30 || a.CompletionTokens != 150 || a.CostMicro != 3000 {
		t.Errorf("agg = %+v, want count=2 prompt=300 cached=30 completion=150 cost=3000", a)
	}
}

func TestAggregateByDay(t *testing.T) {
	s := open(t)
	d1 := time.Date(2026, 10, 28, 23, 30, 0, 0, time.UTC)
	s.InsertRequest(d1, "a", 100, 0, 0, 100, true)                 //nolint:errcheck
	s.InsertRequest(d1.Add(time.Hour), "a", 50, 0, 25, 50, true)   //nolint:errcheck // 10-29 00:30 UTC
	s.InsertRequest(d1.Add(25*time.Hour), "b", 10, 0, 5, 10, true) //nolint:errcheck // 10-29 00:30+? no: 28th 23:30+25h = 30th 00:30 UTC
	s.InsertRequest(d1.Add(-time.Hour), "c", 999, 0, 0, 999, true) //nolint:errcheck // before range

	days, err := s.AggregateByDay(d1, d1.Add(48*time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	want := []DayAgg{
		{Day: "2026-10-28", Count: 1, PromptTokens: 100, CompletionTokens: 0, CostMicro: 100},
		{Day: "2026-10-29", Count: 1, PromptTokens: 50, CompletionTokens: 25, CostMicro: 50},
		{Day: "2026-10-30", Count: 1, PromptTokens: 10, CompletionTokens: 5, CostMicro: 10},
	}
	if len(days) != len(want) {
		t.Fatalf("days = %+v, want %+v", days, want)
	}
	for i, w := range want {
		if days[i] != w {
			t.Errorf("day[%d] = %+v, want %+v", i, days[i], w)
		}
	}
}

func TestRequestsPageAndFilter(t *testing.T) {
	s := open(t)
	base := time.Date(2026, 10, 30, 0, 0, 0, 0, time.UTC)
	for i := 0; i < 120; i++ {
		mdl := "example-model-4-alpha"
		if i%2 == 0 {
			mdl = "example-model-4-beta"
		}
		s.InsertRequest(base.Add(time.Duration(i)*time.Minute), mdl, int64(i), 0, 0, 0, true) //nolint:errcheck
	}
	// prefix filter matches all 120 (shared prefix)
	rows, total, err := s.RequestsPage(base, time.Time{}, "example-model-4", 50, 0)
	if err != nil {
		t.Fatal(err)
	}
	if total != 120 || len(rows) != 50 {
		t.Errorf("prefix: total=%d len=%d, want 120/50", total, len(rows))
	}
	if rows[0].ID <= rows[49].ID {
		t.Errorf("newest-first violated")
	}
	// exact-prefix filter "example-model-4-alpha" (must NOT match example-model-4-beta)
	_, total, err = s.RequestsPage(base, time.Time{}, "example-model-4-alpha", 50, 0)
	if err != nil {
		t.Fatal(err)
	}
	if total != 60 {
		t.Errorf("example-model-4-alpha total=%d, want 60", total)
	}
	// paging: page 3 = last 20
	rows, total, err = s.RequestsPage(base, time.Time{}, "", 50, 100)
	if err != nil {
		t.Fatal(err)
	}
	if total != 120 || len(rows) != 20 {
		t.Errorf("page3: total=%d len=%d, want 120/20", total, len(rows))
	}
	// until bound excludes
	_, total, err = s.RequestsPage(base, base.Add(60*time.Minute), "", 50, 0)
	if err != nil {
		t.Fatal(err)
	}
	if total != 60 {
		t.Errorf("bounded total=%d, want 60", total)
	}
}

func TestDistinctModels(t *testing.T) {
	s := open(t)
	base := time.Date(2026, 10, 30, 0, 0, 0, 0, time.UTC)
	s.InsertRequest(base, "b", 1, 0, 0, 0, true)                 //nolint:errcheck
	s.InsertRequest(base, "a", 1, 0, 0, 0, true)                 //nolint:errcheck
	s.InsertRequest(base, "b", 1, 0, 0, 0, true)                 //nolint:errcheck
	s.InsertRequest(base.Add(-time.Hour), "z", 1, 0, 0, 0, true) //nolint:errcheck // outside
	ms, err := s.DistinctModels(base, time.Time{})
	if err != nil {
		t.Fatal(err)
	}
	if len(ms) != 2 || ms[0] != "a" || ms[1] != "b" {
		t.Errorf("models = %v, want [a b]", ms)
	}
}

func TestTSFormatCanonicalFixedWidth(t *testing.T) {
	base := time.Date(2026, 10, 30, 12, 0, 0, 0, time.UTC)
	cases := []time.Time{
		base,
		base.Add(500 * time.Millisecond), // sub-second, trailing zeros trimmed by RFC3339Nano
		base.Add(123456789 * time.Nanosecond),
	}
	for _, c := range cases {
		s := fmtTS(c)
		if len(s) != tsLen {
			t.Errorf("fmtTS(%v) = %q len=%d, want %d", c, s, len(s), tsLen)
		}
		if !strings.HasSuffix(s, "Z") {
			t.Errorf("fmtTS(%v) = %q must end in Z (UTC)", c, s)
		}
	}
}

func TestTSMigrationAndBoundaryOrdering(t *testing.T) {
	path := filepath.Join(t.TempDir(), "m.db")
	s, err := Open(path, 90*24*time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	// Plant legacy variable-width rows directly.
	legacy := []string{
		"2026-10-30T12:00:00Z",     // no fraction
		"2026-10-30T12:00:00.5Z",   // sub-second, same second
		"2026-10-30T12:00:00.123Z", // sub-second, more digits
		"2026-10-30T11:00:00.000000001Z",
	}
	for _, ts := range legacy {
		if _, err := s.db.Exec(`INSERT INTO requests (ts, model) VALUES (?, 'm')`, ts); err != nil {
			t.Fatal(err)
		}
	}
	s.Close()

	// Reopen: Open must migrate every legacy row to the canonical format.
	s2, err := Open(path, 90*24*time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	defer s2.Close()
	rows, err := s2.db.Query(`SELECT ts FROM requests ORDER BY ts`)
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for rows.Next() {
		var ts string
		if err := rows.Scan(&ts); err != nil {
			rows.Close()
			t.Fatal(err)
		}
		got = append(got, ts)
	}
	rows.Close()
	if len(got) != len(legacy) {
		t.Fatalf("migrated rows = %d, want %d", len(got), len(legacy))
	}
	for _, ts := range got {
		if len(ts) != tsLen {
			t.Errorf("row not migrated to fixed width: %q", ts)
		}
	}
	// lexicographic order must equal chronological order
	sorted := append([]string(nil), got...)
	sort.Strings(sorted)
	for i := range sorted {
		if sorted[i] != got[i] {
			t.Errorf("lexicographic != chronological at %d: %v", i, got)
			break
		}
	}

	// Window boundary: since = 12:00:00.5 must include the .5 row but
	// exclude the .0 row of the same second (previously broken because
	// "…00Z" > "…00.5Z" lexicographically).
	boundary := time.Date(2026, 10, 30, 12, 0, 0, 500000000, time.UTC)
	agg, err := s2.Aggregate(boundary)
	if err != nil {
		t.Fatal(err)
	}
	// Only the .5 row is >= 12:00:00.5. With legacy variable-width
	// storage the same-second .0 row ("...00Z") would ALSO match
	// because 'Z' > '.' — leaking a row across the window boundary.
	if agg.Count != 1 {
		t.Errorf("boundary agg count = %d, want 1 (only the .5 row)", agg.Count)
	}
}
