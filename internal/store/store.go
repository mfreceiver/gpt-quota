// Package store persists per-request metering records in SQLite.
package store

import (
	"database/sql"
	"fmt"
	"math"
	"strings"
	"time"

	_ "modernc.org/sqlite"
)

// Request is one metered upstream request.
type Request struct {
	ID               int64  `json:"id"`
	TS               string `json:"ts"`
	Model            string `json:"model"`
	PromptTokens     int64  `json:"prompt_tokens"`
	CachedTokens     int64  `json:"cached_tokens"`
	CompletionTokens int64  `json:"completion_tokens"`
	CostMicro        int64  `json:"cost_micro"`
	UsageComplete    bool   `json:"usage_complete"`
	SourceIP         string `json:"source_ip"`
	// Status is the upstream HTTP response status, encoded in one
	// column: 0 = unknown/legacy row; 1 = 200 + SSE stream (sentinel —
	// 1xx responses are never metered, so 1 cannot collide); any other
	// value is the literal status code (200, 404, 429, ...).
	Status int `json:"status"`
	// TTFTMs / GenMs are raw proxy-observed timings (may be NULL for
	// pre-migration rows or bodies with no readable bytes). TTFTS is
	// TTFTMs in seconds (1-decimal rounding), derived at read time for
	// the JSON surface; storage and the ms field stay untouched.
	// TokensPerSec is derived at read time (never persisted):
	// completion*1000/gen_ms (rounded to whole tokens/s), valid only
	// for usage_complete 200+SSE rows with gen_ms > 0.
	TTFTMs       *int64   `json:"-"`
	TTFTS        *float64 `json:"ttft_s"`
	GenMs        *int64   `json:"gen_ms"`
	TokensPerSec *float64 `json:"tokens_per_sec"`
}

// msToSecPtr converts an optional millisecond timing to seconds,
// rounded to 1 decimal (nil stays nil). Shared by the per-request
// read paths so ttft_s is derived identically everywhere.
func msToSecPtr(ms *int64) *float64 {
	if ms == nil {
		return nil
	}
	v := math.Round(float64(*ms)/100) / 10 // ms→s at 1-decimal precision
	return &v
}

// deriveTokensPerSec computes the per-request output speed at read time.
// All conditions from the design must hold: usage_complete, the 200+SSE
// status sentinel, and gen_ms present and > 0. completion=0 is a valid 0
// speed when the rest holds.
func deriveTokensPerSec(completion int64, genMS *int64, complete bool, status int) *float64 {
	if !complete || status != 1 || genMS == nil || *genMS <= 0 { // 1 = 200+SSE sentinel
		return nil
	}
	v := float64(completion) * 1000 / float64(*genMS)
	v = math.Round(v) // whole tokens/s
	return &v
}

// Agg is a window aggregate.
type Agg struct {
	Tokens    int64 `json:"tokens"` // prompt + completion
	CostMicro int64 `json:"cost_micro"`
	Count     int64 `json:"request_count"`
}

// Store wraps the SQLite DB.
type Store struct {
	db        *sql.DB
	retention time.Duration
}

// tsFormat is the canonical timestamp storage format: RFC3339 with a
// fixed 9-digit fractional-seconds field. Fixed width is load-bearing:
// ts values are compared as plain strings, and variable-width forms
// (RFC3339Nano drops trailing zeros; seconds without any fraction)
// break lexicographic window-boundary comparisons within the same
// second (e.g. "...00Z" > "...00.5Z" because 'Z' > '.').
const tsFormat = "2006-01-02T15:04:05.000000000Z07:00"

// tsLen is the length of a canonical UTC timestamp ("...T00:00:00.000000000Z").
const tsLen = 30

// fmtTS renders t in the canonical UTC storage format.
func fmtTS(t time.Time) string { return t.UTC().Format(tsFormat) }

// migrateTS rewrites legacy variable-width ts values (RFC3339Nano etc.)
// into the canonical fixed-width format so string comparisons are
// isomorphic to time comparisons. Unparseable rows are left untouched.
func migrateTS(db *sql.DB) error {
	rows, err := db.Query(`SELECT id, ts FROM requests WHERE length(ts) != ?`, tsLen)
	if err != nil {
		return err
	}
	type badRow struct {
		id int64
		ts string
	}
	var bad []badRow
	for rows.Next() {
		var b badRow
		if err := rows.Scan(&b.id, &b.ts); err != nil {
			rows.Close()
			return err
		}
		bad = append(bad, b)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return err
	}
	rows.Close()
	for _, b := range bad {
		t, err := time.Parse(time.RFC3339Nano, b.ts)
		if err != nil {
			continue // leave unparseable rows as-is
		}
		if _, err := db.Exec(`UPDATE requests SET ts = ? WHERE id = ?`, fmtTS(t), b.id); err != nil {
			return err
		}
	}
	return nil
}

// Open opens (creating if needed) the SQLite DB at path.
func Open(path string, retention time.Duration) (*Store, error) {
	db, err := sql.Open("sqlite", path+"?_pragma=busy_timeout(5000)&_pragma=journal_mode(WAL)&_pragma=synchronous(NORMAL)")
	if err != nil {
		return nil, err
	}
	if _, err := db.Exec(`CREATE TABLE IF NOT EXISTS requests (
		id INTEGER PRIMARY KEY AUTOINCREMENT,
		ts TEXT NOT NULL,
		model TEXT NOT NULL DEFAULT '',
		prompt_tokens INTEGER NOT NULL DEFAULT 0,
		cached_tokens INTEGER NOT NULL DEFAULT 0,
		completion_tokens INTEGER NOT NULL DEFAULT 0,
		cost_micro INTEGER NOT NULL DEFAULT 0,
		usage_complete INTEGER NOT NULL DEFAULT 0,
		source_ip TEXT NOT NULL DEFAULT '',
		status INTEGER NOT NULL DEFAULT 0,
		ttft_ms INTEGER NULL,
		gen_ms INTEGER NULL
	)`); err != nil {
		db.Close()
		return nil, fmt.Errorf("create table: %w", err)
	}
	// Legacy DBs predate source_ip/status: add the columns if absent.
	if _, err := db.Exec(`ALTER TABLE requests ADD COLUMN source_ip TEXT NOT NULL DEFAULT ''`); err != nil {
		if !strings.Contains(err.Error(), "duplicate column") {
			db.Close()
			return nil, fmt.Errorf("migrate source_ip: %w", err)
		}
	}
	if _, err := db.Exec(`ALTER TABLE requests ADD COLUMN status INTEGER NOT NULL DEFAULT 0`); err != nil {
		if !strings.Contains(err.Error(), "duplicate column") {
			db.Close()
			return nil, fmt.Errorf("migrate status: %w", err)
		}
	}
	if _, err := db.Exec(`ALTER TABLE requests ADD COLUMN ttft_ms INTEGER NULL`); err != nil {
		if !strings.Contains(err.Error(), "duplicate column") {
			db.Close()
			return nil, fmt.Errorf("migrate ttft_ms: %w", err)
		}
	}
	if _, err := db.Exec(`ALTER TABLE requests ADD COLUMN gen_ms INTEGER NULL`); err != nil {
		if !strings.Contains(err.Error(), "duplicate column") {
			db.Close()
			return nil, fmt.Errorf("migrate gen_ms: %w", err)
		}
	}
	if _, err := db.Exec(`CREATE INDEX IF NOT EXISTS idx_requests_ts ON requests(ts)`); err != nil {
		db.Close()
		return nil, fmt.Errorf("create index: %w", err)
	}
	if err := migrateTS(db); err != nil {
		db.Close()
		return nil, fmt.Errorf("migrate ts format: %w", err)
	}
	return &Store{db: db, retention: retention}, nil
}

// Close closes the DB.
func (s *Store) Close() error { return s.db.Close() }

// InsertRequest records one metered request with an unknown status
// (legacy rows / tests). See InsertRequestStatus.
func (s *Store) InsertRequest(ts time.Time, model string, prompt, cached, completion, costMicro int64, complete bool, sourceIP ...string) error {
	return s.InsertRequestStatus(ts, model, prompt, cached, completion, costMicro, complete, 0, sourceIP...)
}

// InsertRequestStatus records one metered request plus the upstream
// response status encoded in one column: 0 = unknown; 1 = 200 + SSE
// stream sentinel (1xx is never metered, so no collision); any other
// value is the literal HTTP status code.
func (s *Store) InsertRequestStatus(ts time.Time, model string, prompt, cached, completion, costMicro int64, complete bool, status int, sourceIP ...string) error {
	ip := ""
	if len(sourceIP) > 0 {
		ip = sourceIP[0]
	}
	return s.InsertRequestTimed(ts, model, prompt, cached, completion, costMicro, complete, status, ip, nil, nil)
}

// InsertRequestTimed records one metered request with the proxy-observed
// timings. ttftMS/genMS may be nil (unknown / not applicable): they bind
// to SQL NULL. Old rows keep NULL; 0 is a real measurable value.
func (s *Store) InsertRequestTimed(ts time.Time, model string, prompt, cached, completion, costMicro int64, complete bool, status int, sourceIP string, ttftMS, genMS *int64) error {
	_, err := s.db.Exec(`INSERT INTO requests
		(ts, model, prompt_tokens, cached_tokens, completion_tokens, cost_micro, usage_complete, source_ip, status, ttft_ms, gen_ms)
		VALUES (?,?,?,?,?,?,?,?,?,?,?)`,
		fmtTS(ts), model, prompt, cached, completion, costMicro, boolInt(complete), sourceIP, status, ttftMS, genMS)
	return err
}

func boolInt(b bool) int {
	if b {
		return 1
	}
	return 0
}

// Aggregate sums tokens and cost for requests with ts >= since.
// Tokens = prompt + completion (cached tokens ride inside prompt_tokens).
func (s *Store) Aggregate(since time.Time) (Agg, error) {
	var a Agg
	err := s.db.QueryRow(`SELECT
		COALESCE(SUM(prompt_tokens + completion_tokens), 0),
		COALESCE(SUM(cost_micro), 0),
		COUNT(*)
		FROM requests WHERE ts >= ?`, fmtTS(since)).Scan(&a.Tokens, &a.CostMicro, &a.Count)
	return a, err
}

// ModelAgg is a per-model window aggregate (GROUP BY model).
type ModelAgg struct {
	Model            string `json:"model"`
	Count            int64  `json:"request_count"`
	PromptTokens     int64  `json:"prompt_tokens"`
	CachedTokens     int64  `json:"cached_tokens"`
	CompletionTokens int64  `json:"completion_tokens"`
	CostMicro        int64  `json:"cost_micro"`
}

// AggregateByModel groups requests with ts >= since by model, returning
// rows sorted by model name.
func (s *Store) AggregateByModel(since time.Time) ([]ModelAgg, error) {
	return s.AggregateByModelRange(since, time.Time{})
}

// where builds an optional WHERE clause for the [since, until) window and
// an optional exact model-prefix filter. Zero times mean "no bound". All
// values are bound parameters.
func where(since, until time.Time, modelPrefix string) (string, []any) {
	var conds []string
	var args []any
	if !since.IsZero() {
		conds = append(conds, "ts >= ?")
		args = append(args, fmtTS(since))
	}
	if !until.IsZero() {
		conds = append(conds, "ts < ?")
		args = append(args, fmtTS(until))
	}
	if modelPrefix != "" {
		// prefix match via substr avoids LIKE metacharacter pitfalls
		conds = append(conds, "substr(model,1,length(?)) = ?")
		args = append(args, modelPrefix, modelPrefix)
	}
	if len(conds) == 0 {
		return "", args
	}
	return " WHERE " + strings.Join(conds, " AND "), args
}

// AggregateByModelRange groups requests in [since, until) by model
// (zero until = unbounded), returning rows sorted by model name.
func (s *Store) AggregateByModelRange(since, until time.Time) ([]ModelAgg, error) {
	wh, args := where(since, until, "")
	rows, err := s.db.Query(`SELECT
		model, COUNT(*),
		COALESCE(SUM(prompt_tokens), 0),
		COALESCE(SUM(cached_tokens), 0),
		COALESCE(SUM(completion_tokens), 0),
		COALESCE(SUM(cost_micro), 0)
		FROM requests`+wh+` GROUP BY model ORDER BY model`, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []ModelAgg
	for rows.Next() {
		var a ModelAgg
		if err := rows.Scan(&a.Model, &a.Count, &a.PromptTokens, &a.CachedTokens, &a.CompletionTokens, &a.CostMicro); err != nil {
			return nil, err
		}
		out = append(out, a)
	}
	return out, rows.Err()
}

// RangeAgg aggregates a [since, until) window with a full token breakdown.
type RangeAgg struct {
	Count            int64 `json:"request_count"`
	PromptTokens     int64 `json:"prompt_tokens"`
	CachedTokens     int64 `json:"cached_tokens"`
	CompletionTokens int64 `json:"completion_tokens"`
	CostMicro        int64 `json:"cost_micro"`
}

// AggregateRange sums tokens (split) and cost over [since, until).
func (s *Store) AggregateRange(since, until time.Time) (RangeAgg, error) {
	var a RangeAgg
	wh, args := where(since, until, "")
	err := s.db.QueryRow(`SELECT
		COUNT(*),
		COALESCE(SUM(prompt_tokens), 0),
		COALESCE(SUM(cached_tokens), 0),
		COALESCE(SUM(completion_tokens), 0),
		COALESCE(SUM(cost_micro), 0)
		FROM requests`+wh, args...).Scan(&a.Count, &a.PromptTokens, &a.CachedTokens, &a.CompletionTokens, &a.CostMicro)
	return a, err
}

// DayAgg is one UTC-day aggregate (ts is stored as fixed-width UTC
// substr(ts,1,10) is the UTC calendar date).
type DayAgg struct {
	Day              string `json:"day"` // YYYY-MM-DD (UTC)
	Count            int64  `json:"request_count"`
	PromptTokens     int64  `json:"prompt_tokens"`
	CachedTokens     int64  `json:"cached_tokens"`
	CompletionTokens int64  `json:"completion_tokens"`
	CostMicro        int64  `json:"cost_micro"`
}

// AggregateByDay groups requests in [since, until) by UTC calendar day,
// ascending. Zero-value days (no requests) are simply absent.
func (s *Store) AggregateByDay(since, until time.Time) ([]DayAgg, error) {
	wh, args := where(since, until, "")
	rows, err := s.db.Query(`SELECT
		substr(ts,1,10), COUNT(*),
		COALESCE(SUM(prompt_tokens), 0),
		COALESCE(SUM(cached_tokens), 0),
		COALESCE(SUM(completion_tokens), 0),
		COALESCE(SUM(cost_micro), 0)
		FROM requests`+wh+` GROUP BY substr(ts,1,10) ORDER BY substr(ts,1,10)`, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []DayAgg
	for rows.Next() {
		var d DayAgg
		if err := rows.Scan(&d.Day, &d.Count, &d.PromptTokens, &d.CachedTokens, &d.CompletionTokens, &d.CostMicro); err != nil {
			return nil, err
		}
		out = append(out, d)
	}
	return out, rows.Err()
}

// DistinctModels lists model names present in [since, until), sorted.
func (s *Store) DistinctModels(since, until time.Time) ([]string, error) {
	wh, args := where(since, until, "")
	rows, err := s.db.Query(`SELECT DISTINCT model FROM requests`+wh+` ORDER BY model`, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var m string
		if err := rows.Scan(&m); err != nil {
			return nil, err
		}
		out = append(out, m)
	}
	return out, rows.Err()
}

// RequestsPage returns newest-first requests in [since, until) matching
// the exact model prefix, plus the total matching count (for paging).
func (s *Store) RequestsPage(since, until time.Time, modelPrefix string, limit, offset int) ([]Request, int64, error) {
	wh, args := where(since, until, modelPrefix)
	var total int64
	if err := s.db.QueryRow(`SELECT COUNT(*) FROM requests`+wh, args...).Scan(&total); err != nil {
		return nil, 0, err
	}
	q := `SELECT id, ts, model, prompt_tokens, cached_tokens, completion_tokens, cost_micro, usage_complete, source_ip, status, ttft_ms, gen_ms
		FROM requests` + wh + ` ORDER BY id DESC LIMIT ? OFFSET ?`
	args = append(args, limit, offset)
	rows, err := s.db.Query(q, args...)
	if err != nil {
		return nil, 0, err
	}
	defer rows.Close()
	var out []Request
	for rows.Next() {
		var r Request
		var comp int
		if err := rows.Scan(&r.ID, &r.TS, &r.Model, &r.PromptTokens, &r.CachedTokens, &r.CompletionTokens, &r.CostMicro, &comp, &r.SourceIP, &r.Status, &r.TTFTMs, &r.GenMs); err != nil {
			return nil, 0, err
		}
		r.UsageComplete = comp == 1
		r.TTFTS = msToSecPtr(r.TTFTMs)
		r.TokensPerSec = deriveTokensPerSec(r.CompletionTokens, r.GenMs, r.UsageComplete, r.Status)
		out = append(out, r)
	}
	return out, total, rows.Err()
}

// AggRow is one request's metered fields with the parsed timestamp, for
// Go-side calendar-day bucketing (ts is stored as a UTC string, so a
// non-UTC day cut cannot be done in SQL).
type AggRow struct {
	TS               time.Time
	Model            string
	PromptTokens     int64
	CachedTokens     int64
	CompletionTokens int64
	CostMicro        int64
	TTFTMs           *int64
	TokensPerSec     *float64
}

// ScanAggRows streams every request in [since, until) to fn, one row at
// a time — callers aggregate incrementally instead of loading the whole
// range into memory. Volume is bounded by retention (default 30 days of
// one tenant).
func (s *Store) ScanAggRows(since, until time.Time, fn func(AggRow) error) error {
	wh, args := where(since, until, "")
	rows, err := s.db.Query(`SELECT ts, model, prompt_tokens, cached_tokens, completion_tokens, cost_micro, usage_complete, status, ttft_ms, gen_ms
		FROM requests`+wh, args...)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var r AggRow
		var ts string
		var comp, status int
		var genMS *int64
		if err := rows.Scan(&ts, &r.Model, &r.PromptTokens, &r.CachedTokens, &r.CompletionTokens, &r.CostMicro, &comp, &status, &r.TTFTMs, &genMS); err != nil {
			return err
		}
		r.TokensPerSec = deriveTokensPerSec(r.CompletionTokens, genMS, comp == 1, status)
		t, err := time.Parse(tsFormat, ts)
		if err != nil {
			return err
		}
		r.TS = t
		if err := fn(r); err != nil {
			return err
		}
	}
	return rows.Err()
}

// Prune deletes requests older than retention and returns rows removed.

// Recent returns up to limit latest requests, newest first.
func (s *Store) Recent(limit int) ([]Request, error) {
	rows, err := s.db.Query(`SELECT id, ts, model, prompt_tokens, cached_tokens, completion_tokens, cost_micro, usage_complete, source_ip, status, ttft_ms, gen_ms
		FROM requests ORDER BY id DESC LIMIT ?`, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Request
	for rows.Next() {
		var r Request
		var comp int
		if err := rows.Scan(&r.ID, &r.TS, &r.Model, &r.PromptTokens, &r.CachedTokens, &r.CompletionTokens, &r.CostMicro, &comp, &r.SourceIP, &r.Status, &r.TTFTMs, &r.GenMs); err != nil {
			return nil, err
		}
		r.UsageComplete = comp == 1
		r.TTFTS = msToSecPtr(r.TTFTMs)
		r.TokensPerSec = deriveTokensPerSec(r.CompletionTokens, r.GenMs, r.UsageComplete, r.Status)
		out = append(out, r)
	}
	return out, rows.Err()
}

// Prune deletes requests older than retention and returns rows removed.
func (s *Store) Prune(now time.Time) (int64, error) {
	if s.retention <= 0 {
		return 0, nil
	}
	cutoff := fmtTS(now.Add(-s.retention))
	res, err := s.db.Exec(`DELETE FROM requests WHERE ts < ?`, cutoff)
	if err != nil {
		return 0, err
	}
	return res.RowsAffected()
}
