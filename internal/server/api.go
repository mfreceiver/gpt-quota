// api.go implements the /usage sub-resource query API (same auth as
// /usage: Bearer / ?token=). All business logic — time-range parsing,
// aggregation anchoring, pool-estimate calibration, pagination clamping —
// lives here or in BuildMeter; the HTML page is a thin renderer reusing
// the same builder functions. /usage itself gains only additive fields.
package server

import (
	"errors"
	"fmt"
	"math"
	"net/url"
	"sort"
	"strconv"
	"time"

	"github.com/mfreceiver/gpt-quota/internal/prices"
	"github.com/mfreceiver/gpt-quota/internal/store"
)

// requestsPageSize is the fixed page size of GET /usage/requests.
const requestsPageSize = 20

// ModelUsage is one model's aggregate row (meter windows, daily days).
type ModelUsage struct {
	Model               string `json:"model"`
	Requests            int64  `json:"requests"`
	Prompt              int64  `json:"prompt"`
	Cached              int64  `json:"cached"`
	Completion          int64  `json:"completion"`
	CostMicro           int64  `json:"cost_micro"`
	CurrentPriceMissing bool   `json:"current_price_missing"` // model absent from the CURRENT price table (judged now, not a historical pricing fact); its cost rows were priced with the fallback entry
}

// buildModelUsages converts store aggregates into API rows, marking models
// absent from the current price table (their rows were priced with the
// fallback entry — a present-day judgement, not a historical fact).
func (s *Server) buildModelUsages(aggs []store.ModelAgg) []ModelUsage {
	rows := make([]ModelUsage, 0, len(aggs))
	for _, a := range aggs {
		_, ok := s.opt.Prices.Model(a.Model)
		rows = append(rows, ModelUsage{
			Model: a.Model, Requests: a.Count, Prompt: a.PromptTokens, Cached: a.CachedTokens,
			Completion: a.CompletionTokens, CostMicro: a.CostMicro, CurrentPriceMissing: !ok,
		})
	}
	return rows
}

// errBadTime reports an invalid from/to query value.
var errBadTime = errors.New("invalid time argument")

// quotaTZ is the fixed timezone behind every date notion in the API and
// the page: window display, calendar-day bucketing, YYYY-MM-DD parsing
// and the default "today" bound. Always Asia/Shanghai (UTC+8), never the
// host environment's local zone.
var quotaTZ = time.FixedZone("CST", 8*3600)

// parseTimeArg parses one from/to query value. "" means "not supplied".
// Accepted forms: RFC3339(Nano), "2006-01-02" (quotaTZ midnight),
// "2006-01-02 15:04" (quotaTZ).
func parseTimeArg(v string) (time.Time, error) {
	if v == "" {
		return time.Time{}, nil
	}
	for _, layout := range []string{time.RFC3339Nano, "2006-01-02 15:04", "2006-01-02"} {
		if t, err := time.ParseInLocation(layout, v, quotaTZ); err == nil {
			return t, nil
		}
	}
	return time.Time{}, errBadTime
}

// rangeFromQuery resolves the shared from/to bounds. A missing from
// defaults to "today" 00:00 in quotaTZ (default view = today, not
// all-time); a missing to stays unbounded.
func (s *Server) rangeFromQuery(q url.Values) (since, until time.Time, err error) {
	if since, err = parseTimeArg(q.Get("from")); err != nil {
		return time.Time{}, time.Time{}, fmt.Errorf("from: %w", errBadTime)
	}
	if until, err = parseTimeArg(q.Get("to")); err != nil {
		return time.Time{}, time.Time{}, fmt.Errorf("to: %w", errBadTime)
	}
	if since.IsZero() {
		n := s.opt.Now().In(quotaTZ)
		since = time.Date(n.Year(), n.Month(), n.Day(), 0, 0, 0, 0, quotaTZ)
	}
	return since, until, nil
}

// UsageRequests is the GET /usage/requests response body.
type UsageRequests struct {
	From     string          `json:"from,omitempty"` // echoed parsed lower bound, RFC3339; absent = unbounded
	To       string          `json:"to,omitempty"`   // echoed parsed upper bound, RFC3339; absent = unbounded
	Model    string          `json:"model,omitempty"`
	Page     int             `json:"page"`
	PageSize int             `json:"page_size"`
	Pages    int             `json:"pages"`
	Total    int64           `json:"total"`
	Requests []store.Request `json:"requests"`
	Models   []string        `json:"models"` // distinct models in range (filter dropdowns)
}

// buildUsageRequests assembles the paged request list; shared by the
// /usage/requests handler and the HTML page.
func (s *Server) buildUsageRequests(q url.Values) (*UsageRequests, error) {
	since, until, err := s.rangeFromQuery(q)
	if err != nil {
		return nil, err
	}
	model := q.Get("model")
	page := 1
	if p, err := strconv.Atoi(q.Get("page")); err == nil && p > 0 {
		page = p
	}
	// Guard (page-1)*pageSize against int overflow / huge offsets.
	if page > math.MaxInt/requestsPageSize {
		page = math.MaxInt / requestsPageSize
	}
	rows, total, err := s.opt.Store.RequestsPage(since, until, model, requestsPageSize, (page-1)*requestsPageSize)
	if err != nil {
		return nil, err
	}
	pages := int((total + requestsPageSize - 1) / requestsPageSize)
	if pages < 1 {
		pages = 1
	}
	// Out-of-range page: clamp to the LAST page with data and re-query so
	// an over-large page number still shows rows.
	if page > pages {
		page = pages
		// Adopt the re-query's total so echoed total/pages describe the
		// data actually returned (same snapshot as the clamped page).
		var total2 int64
		rows, total2, err = s.opt.Store.RequestsPage(since, until, model, requestsPageSize, (page-1)*requestsPageSize)
		if err != nil {
			return nil, err
		}
		total = total2
		pages = int((total + requestsPageSize - 1) / requestsPageSize)
		if pages < 1 {
			pages = 1
		}
	}
	var models []string
	if ms, err := s.opt.Store.DistinctModels(since, until); err == nil {
		models = ms
	}
	r := &UsageRequests{
		Model: model, Page: page, PageSize: requestsPageSize, Pages: pages,
		Total: total, Requests: rows, Models: models,
	}
	if !since.IsZero() {
		r.From = since.In(quotaTZ).Format(time.RFC3339)
	}
	if !until.IsZero() {
		r.To = until.In(quotaTZ).Format(time.RFC3339)
	}
	if r.Requests == nil {
		r.Requests = []store.Request{}
	}
	if r.Models == nil {
		r.Models = []string{}
	}
	return r, nil
}

// UsageDailyDay is one natural day of the GET /usage/daily response.
type UsageDailyDay struct {
	Date   string            `json:"date"` // YYYY-MM-DD, days cut in quotaTZ (Asia/Shanghai)
	Models []DailyModelUsage `json:"models"`
}

// DailyModelUsage is one model's daily aggregate: the flat ModelUsage
// fields plus per-request-mean timing metrics. The means are arithmetic
// averages over the requests that HAVE a sample (independent
// denominators), not over request_count.
type DailyModelUsage struct {
	ModelUsage
	AvgTTFTS        *float64 `json:"avg_ttft_s"` // per-request mean TTFT, seconds, 1-decimal rounding
	AvgTokensPerSec *float64 `json:"avg_tokens_per_sec"`
}

// dailyModelAgg accumulates one day×model's ModelAgg plus the timing
// sample sums. TTFT samples and valid-speed samples are counted
// independently.
type dailyModelAgg struct {
	store.ModelAgg
	ttftSumMS  float64
	ttftCount  int64
	speedSum   float64
	speedCount int64
}

// meanPtr returns sum/count, or nil when count is 0 (no sample must
// surface as JSON null, not 0).
func meanPtr(sum float64, count int64) *float64 {
	if count == 0 {
		return nil
	}
	v := sum / float64(count)
	return &v
}

// meanSecPtr is meanPtr for a millisecond sum, emitting seconds at
// 1-decimal precision (nil when count is 0).
func meanSecPtr(sumMS float64, count int64) *float64 {
	v := meanPtr(sumMS, count)
	if v == nil {
		return nil
	}
	s := math.Round(*v/100) / 10 // ms→s at 1-decimal precision
	return &s
}

// meanIntRoundPtr is meanPtr rounded to a whole number (nil when
// count is 0), so speed means surface as integers like the per-row
// values.
func meanIntRoundPtr(sum float64, count int64) *float64 {
	v := meanPtr(sum, count)
	if v == nil {
		return nil
	}
	r := math.Round(*v)
	return &r
}

// UsageDaily is the GET /usage/daily response body.
type UsageDaily struct {
	From string          `json:"from,omitempty"` // echoed parsed bound, RFC3339 (quotaTZ)
	To   string          `json:"to,omitempty"`
	Days []UsageDailyDay `json:"days"`
}

// dailyMaxSpan caps the from/to span of GET /usage/daily: the endpoint
// buckets raw rows in Go, so the query must stay bounded. 90 days far
// exceeds the default 30-day retention; larger spans get a 400.
const dailyMaxSpan = 90 * 24 * time.Hour

// buildUsageDaily aggregates usage by quotaTZ (Asia/Shanghai) calendar
// day × model, strictly within [from, to). One bounded SQL query fetches
// the rows; day bucketing happens in Go because ts is stored as a UTC
// string (a SQL GROUP BY would cut days in UTC).
func (s *Server) buildUsageDaily(q url.Values) (*UsageDaily, error) {
	since, until, err := s.rangeFromQuery(q)
	if err != nil {
		return nil, err
	}
	suppliedTo := q.Get("to") != ""
	if until.IsZero() {
		// Unbounded to: no future data can exist past the clock.
		until = s.opt.Now()
	}
	if until.Sub(since) > dailyMaxSpan {
		return nil, fmt.Errorf("from/to span exceeds 90 days: %w", errBadTime)
	}
	buckets := map[string][]dailyModelAgg{} // day "2006-01-02" -> per-model aggregates
	idx := map[string]map[string]int{}      // day -> model -> slice index
	// Rows stream in and bucket incrementally — the whole range is never
	// held in memory at once.
	err = s.opt.Store.ScanAggRows(since, until, func(r store.AggRow) error {
		day := r.TS.In(quotaTZ).Format("2006-01-02")
		mi, ok := idx[day]
		if !ok {
			mi = map[string]int{}
			idx[day] = mi
			buckets[day] = []dailyModelAgg{}
		}
		i, ok := mi[r.Model]
		if !ok {
			i = len(buckets[day])
			mi[r.Model] = i
			buckets[day] = append(buckets[day], dailyModelAgg{ModelAgg: store.ModelAgg{Model: r.Model}})
		}
		a := &buckets[day][i]
		a.Count++
		a.PromptTokens += r.PromptTokens
		a.CachedTokens += r.CachedTokens
		a.CompletionTokens += r.CompletionTokens
		a.CostMicro += r.CostMicro
		// TTFT needs no SSE/usage_complete gate: non-streaming,
		// incomplete and compressed responses still have a valid
		// first-byte time. Speed samples already passed the store's
		// full-SSE gen_ms>0 gate.
		if r.TTFTMs != nil {
			a.ttftSumMS += float64(*r.TTFTMs)
			a.ttftCount++
		}
		if r.TokensPerSec != nil {
			a.speedSum += *r.TokensPerSec
			a.speedCount++
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	days := make([]string, 0, len(buckets))
	for day := range buckets {
		days = append(days, day)
	}
	sort.Strings(days)
	d := &UsageDaily{Days: []UsageDailyDay{}}
	d.From = since.In(quotaTZ).Format(time.RFC3339)
	if suppliedTo {
		d.To = until.In(quotaTZ).Format(time.RFC3339)
	}
	for _, day := range days {
		aggs := buckets[day]
		sort.Slice(aggs, func(i, j int) bool { return aggs[i].Model < aggs[j].Model })
		means := make(map[string]*dailyModelAgg, len(aggs))
		baseAggs := make([]store.ModelAgg, len(aggs))
		for i := range aggs {
			means[aggs[i].Model] = &aggs[i]
			baseAggs[i] = aggs[i].ModelAgg
		}
		// Wrap each sorted ModelUsage with its model's accumulator —
		// matched by model name, never by pre-sort position.
		mus := s.buildModelUsages(baseAggs)
		dmus := make([]DailyModelUsage, len(mus))
		for i, mu := range mus {
			dm := DailyModelUsage{ModelUsage: mu}
			if a := means[mu.Model]; a != nil {
				dm.AvgTTFTS = meanSecPtr(a.ttftSumMS, a.ttftCount)
				dm.AvgTokensPerSec = meanIntRoundPtr(a.speedSum, a.speedCount)
			}
			dmus[i] = dm
		}
		d.Days = append(d.Days, UsageDailyDay{Date: day, Models: dmus})
	}
	return d, nil
}

// UsagePrices is the GET /usage/prices response body.
type UsagePrices struct {
	PriceTableSHA256 string                       `json:"price_table_sha256"`
	FallbackModel    string                       `json:"fallback_model"` // price applied to unknown models
	Models           map[string]prices.ModelPrice `json:"models"`
}

func (s *Server) buildUsagePrices() *UsagePrices {
	models := s.opt.Prices.Snapshot()
	for n, p := range models {
		if p.InMicro == 0 && p.CachedMicro == 0 && p.OutMicro == 0 {
			delete(models, n) // zero-priced models (operator decision) stay out of the table
		}
	}
	return &UsagePrices{
		PriceTableSHA256: s.opt.Prices.SHA256(),
		FallbackModel:    s.opt.Prices.Fallback(),
		Models:           models,
	}
}
