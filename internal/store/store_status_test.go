package store

import (
	"path/filepath"
	"testing"
	"time"
)

// 老库（无 status 列）重开时自动补列，历史行状态为 0（未知），
// 新写入可带状态并完整读回。
func TestStatusColumnMigrationAndRoundtrip(t *testing.T) {
	path := filepath.Join(t.TempDir(), "m.db")
	s, err := Open(path, 90*24*time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	// 模拟老库：手工删掉 status 列做不到（SQLite 不支持 DROP），改为
	// 直接建一个无 status 的表再重开。先清掉新表重建旧 schema。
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
		usage_complete INTEGER NOT NULL DEFAULT 0,
		source_ip TEXT NOT NULL DEFAULT ''
	)`); err != nil {
		t.Fatal(err)
	}
	// 历史行：无 status。
	if _, err := s.db.Exec(`INSERT INTO requests (ts, model, prompt_tokens) VALUES ('2026-10-30T12:00:00.000000000Z', 'old', 5)`); err != nil {
		t.Fatal(err)
	}
	s.Close()

	// 重开：status 列应被 ALTER 补上，默认 0。
	s2, err := Open(path, 90*24*time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	defer s2.Close()
	// 新写入带状态（1 = 200+SSE 哨兵）。
	if err := s2.InsertRequestStatus(time.Date(2026, 10, 30, 13, 0, 0, 0, time.UTC), "m1", 10, 0, 5, 3, true, 1, "1.2.3.4"); err != nil {
		t.Fatal(err)
	}
	// 旧接口仍可用，状态记 0（未知）。
	if err := s2.InsertRequest(time.Date(2026, 10, 30, 14, 0, 0, 0, time.UTC), "m2", 7, 0, 2, 1, true, "1.2.3.4"); err != nil {
		t.Fatal(err)
	}
	rows, err := s2.Recent(10)
	if err != nil {
		t.Fatal(err)
	}
	if len(rows) != 3 {
		t.Fatalf("rows = %d, want 3", len(rows))
	}
	// 最新优先：m2(0), m1(1), old(0)。
	if rows[0].Model != "m2" || rows[0].Status != 0 {
		t.Errorf("legacy-insert row = %+v", rows[0])
	}
	if rows[1].Model != "m1" || rows[1].Status != 1 {
		t.Errorf("status-insert row = %+v", rows[1])
	}
	if rows[2].Model != "old" || rows[2].Status != 0 {
		t.Errorf("pre-migration row = %+v (want Status 0)", rows[2])
	}

	// RequestsPage 也应带回 status。
	page, _, err := s2.RequestsPage(time.Time{}, time.Time{}, "", 10, 0)
	if err != nil {
		t.Fatal(err)
	}
	if len(page) != 3 || page[1].Status != 1 {
		t.Errorf("RequestsPage status = %+v", page)
	}
}
