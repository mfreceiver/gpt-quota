package store

import (
	"path/filepath"
	"testing"
	"time"
)

func i64(v int64) *int64     { return &v }
func f64(v float64) *float64 { return &v }

// 新建 DB 含 ttft_ms/gen_ms 可空列；重复 Open 幂等。
func TestTimingColumnsPresent(t *testing.T) {
	path := filepath.Join(t.TempDir(), "m.db")
	s, err := Open(path, 90*24*time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	s.Close()
	s2, err := Open(path, 90*24*time.Hour) // idempotent reopen
	if err != nil {
		t.Fatal(err)
	}
	defer s2.Close()
	rows, err := s2.db.Query(`PRAGMA table_info(requests)`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	cols := map[string]bool{}
	for rows.Next() {
		var cid int
		var name, typ string
		var notnull int
		var dflt any
		var pk int
		if err := rows.Scan(&cid, &name, &typ, &notnull, &dflt, &pk); err != nil {
			t.Fatal(err)
		}
		if name == "ttft_ms" || name == "gen_ms" {
			if notnull != 0 {
				t.Errorf("%s must be nullable", name)
			}
			cols[name] = true
		}
	}
	if !cols["ttft_ms"] || !cols["gen_ms"] {
		t.Errorf("missing timing columns: %v", cols)
	}
}

// 老库（连 status 也没有）重开自动补 ttft_ms/gen_ms，历史行保持 NULL。
func TestTimingColumnMigrationFromOldSchema(t *testing.T) {
	path := filepath.Join(t.TempDir(), "m.db")
	s, err := Open(path, 90*24*time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.db.Exec(`DROP TABLE requests`); err != nil {
		t.Fatal(err)
	}
	if _, err := s.db.Exec(`CREATE TABLE requests (
		id INTEGER PRIMARY KEY AUTOINCREMENT,
		ts TEXT NOT NULL,
		model TEXT NOT NULL DEFAULT '',
		prompt_tokens INTEGER NOT NULL DEFAULT 0,
		cached_tokens INTEGER NOT NULL DEFAULT 0,
		completion_tokens INTEGER NOT NULL DEFAULT 0,
		cost_micro INTEGER NOT NULL DEFAULT 0,
		usage_complete INTEGER NOT NULL DEFAULT 0
	)`); err != nil {
		t.Fatal(err)
	}
	if _, err := s.db.Exec(`INSERT INTO requests (ts, model, prompt_tokens) VALUES ('2026-10-30T12:00:00.000000000Z', 'old', 5)`); err != nil {
		t.Fatal(err)
	}
	s.Close()

	s2, err := Open(path, 90*24*time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	defer s2.Close()
	if err := s2.InsertRequestTimed(time.Date(2026, 10, 30, 13, 0, 0, 0, time.UTC), "m1", 10, 0, 5, 3, true, 1, "1.2.3.4", i64(120), i64(2000)); err != nil {
		t.Fatal(err)
	}
	rows, err := s2.Recent(10)
	if err != nil {
		t.Fatal(err)
	}
	if len(rows) != 2 {
		t.Fatalf("rows = %d, want 2", len(rows))
	}
	if rows[0].TTFTMs == nil || *rows[0].TTFTMs != 120 || rows[0].GenMs == nil || *rows[0].GenMs != 2000 {
		t.Errorf("timed insert row = %+v", rows[0])
	}
	if rows[1].Model != "old" || rows[1].TTFTMs != nil || rows[1].GenMs != nil || rows[1].TokensPerSec != nil {
		t.Errorf("historical row must keep NULL timings: %+v", rows[1])
	}
}

// InsertRequestTimed 值与 nil 往返；旧接口写出的新字段/速度均为 NULL；
// RequestsPage 与 Recent 一致。
func TestInsertRequestTimedRoundtrip(t *testing.T) {
	s, err := Open(filepath.Join(t.TempDir(), "m.db"), 90*24*time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	base := time.Date(2026, 10, 30, 12, 0, 0, 0, time.UTC)
	if err := s.InsertRequestTimed(base, "a", 10, 0, 100, 0, true, 1, "", i64(100), i64(2000)); err != nil {
		t.Fatal(err)
	}
	if err := s.InsertRequestTimed(base.Add(time.Second), "b", 1, 0, 1, 0, true, 1, "", nil, nil); err != nil {
		t.Fatal(err)
	}
	if err := s.InsertRequestStatus(base.Add(2*time.Second), "c", 2, 0, 2, 0, true, 1, ""); err != nil {
		t.Fatal(err)
	}
	if err := s.InsertRequest(base.Add(3*time.Second), "d", 3, 0, 3, 0, true); err != nil {
		t.Fatal(err)
	}
	for _, check := range []struct {
		model     string
		ttft, gen *int64
		speed     *float64
	}{
		{"a", i64(100), i64(2000), f64(50)},
		{"b", nil, nil, nil},
		{"c", nil, nil, nil},
		{"d", nil, nil, nil},
	} {
		rows, err := s.Recent(10)
		if err != nil {
			t.Fatal(err)
		}
		var got *Request
		for i := range rows {
			if rows[i].Model == check.model {
				got = &rows[i]
			}
		}
		if got == nil {
			t.Fatalf("row %q missing", check.model)
		}
		if !eqI64(got.TTFTMs, check.ttft) || !eqI64(got.GenMs, check.gen) || !eqF64(got.TokensPerSec, check.speed) {
			t.Errorf("row %q = ttft %v gen %v speed %v, want %v/%v/%v", check.model, got.TTFTMs, got.GenMs, got.TokensPerSec, check.ttft, check.gen, check.speed)
		}
	}
	page, _, err := s.RequestsPage(time.Time{}, time.Time{}, "", 10, 0)
	if err != nil {
		t.Fatal(err)
	}
	if len(page) != 4 || page[3].Model != "a" || page[3].TokensPerSec == nil || *page[3].TokensPerSec != 50 {
		t.Errorf("RequestsPage timed row = %+v", page[3])
	}
}

func eqI64(a, b *int64) bool {
	if a == nil || b == nil {
		return a == b
	}
	return *a == *b
}

func eqF64(a, b *float64) bool {
	if a == nil || b == nil {
		return a == b
	}
	return *a == *b
}

// 速度推导表驱动：完整 SSE 且 gen>0 才可算；completion=0 是有效 0。
func TestDeriveTokensPerSec(t *testing.T) {
	cases := []struct {
		completion int64
		gen        *int64
		complete   bool
		status     int
		want       *float64
	}{
		{100, i64(2000), true, 1, f64(50)},
		{100, i64(0), true, 1, nil},
		{100, nil, true, 1, nil},
		{100, i64(2000), true, 200, nil},
		{100, i64(2000), false, 1, nil},
		{0, i64(1000), true, 1, f64(0)},
		{100, i64(-5), true, 1, nil},
	}
	for i, c := range cases {
		got := deriveTokensPerSec(c.completion, c.gen, c.complete, c.status)
		if !eqF64(got, c.want) {
			t.Errorf("case %d: got %v want %v", i, got, c.want)
		}
	}
}

// ScanAggRows 与 Recent/RequestsPage 对同一行得到相同速度与 TTFT。
func TestScanAggRowsMatchesRecent(t *testing.T) {
	s, err := Open(filepath.Join(t.TempDir(), "m.db"), 90*24*time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	base := time.Date(2026, 10, 30, 12, 0, 0, 0, time.UTC)
	if err := s.InsertRequestTimed(base, "m", 10, 0, 300, 0, true, 1, "", i64(120), i64(2000)); err != nil {
		t.Fatal(err)
	}
	if err := s.InsertRequestTimed(base.Add(time.Second), "m", 1, 0, 1, 0, false, 1, "", i64(300), i64(600)); err != nil {
		t.Fatal(err)
	}
	byID := map[int64]AggRow{}
	err = s.ScanAggRows(time.Time{}, time.Time{}, func(r AggRow) error {
		byID[r.TS.Unix()] = r
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	rows, err := s.Recent(10)
	if err != nil {
		t.Fatal(err)
	}
	for _, rr := range rows {
		ar := byID[time.Unix(0, 0).Add(parseTS(t, rr.TS)).Unix()]
		if ar.TTFTMs == nil || !eqI64(ar.TTFTMs, rr.TTFTMs) {
			t.Errorf("AggRow ttft %v != Recent %v", ar.TTFTMs, rr.TTFTMs)
		}
		if !eqF64(ar.TokensPerSec, rr.TokensPerSec) {
			t.Errorf("AggRow speed %v != Recent %v (row %+v)", ar.TokensPerSec, rr.TokensPerSec, rr)
		}
	}
}

func parseTS(t *testing.T, ts string) time.Duration {
	tm, err := time.Parse(tsFormat, ts)
	if err != nil {
		t.Fatal(err)
	}
	return tm.Sub(time.Unix(0, 0))
}
