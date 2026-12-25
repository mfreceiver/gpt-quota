package server

import (
	"encoding/json"
	neturl "net/url"
	"strings"
	"testing"
	"time"

	"github.com/mfreceiver/gpt-quota/internal/store"
)

// insertDailyFixture writes the design §6.2 A–E rows (same quotaTZ day,
// same model) plus a legacy-only model.
func insertDailyFixture(t *testing.T, st *store.Store, model string) time.Time {
	t.Helper()
	mid := time.Unix(1789990000, 0).In(quotaTZ)
	mid = time.Date(mid.Year(), mid.Month(), mid.Day(), 0, 0, 0, 0, quotaTZ)
	i64 := func(v int64) *int64 { return &v }
	at := func(d time.Duration) time.Time { return mid.Add(d) }
	// A: complete SSE, speed 50
	st.InsertRequestTimed(at(time.Hour), model, 0, 0, 100, 0, true, 1, "", i64(100), i64(2000)) //nolint:errcheck
	// B: complete SSE, speed 40
	st.InsertRequestTimed(at(2*time.Hour), model, 0, 0, 40, 0, true, 1, "", i64(300), i64(1000)) //nolint:errcheck
	// C: non-streaming JSON (200)
	st.InsertRequestTimed(at(3*time.Hour), model, 0, 0, 20, 0, true, 200, "", i64(200), nil) //nolint:errcheck
	// D: incomplete SSE
	st.InsertRequestTimed(at(4*time.Hour), model, 0, 0, 0, 0, false, 1, "", i64(400), i64(500)) //nolint:errcheck
	// E: historical row (no timings)
	st.InsertRequestTimed(at(5*time.Hour), model, 0, 0, 10, 0, true, 1, "", nil, nil) //nolint:errcheck
	// legacy-only model: nothing derivable
	st.InsertRequestStatus(at(6*time.Hour), "legacy-only", 1, 0, 1, 0, true, 0) //nolint:errcheck
	return mid
}

// /usage/daily 固定算例：avg_ttft_s=0.3（A/B/C/D 四样本均值 250ms，
// 四舍五入到 0.1）、avg_tokens_per_sec=45（仅 A/B，整数）；原
// request/token 聚合不变。
func TestUsageDailyTimingMeans(t *testing.T) {
	srv, _ := setup(t, 200, whamPlusBody, true, func(st *store.Store) {
		insertDailyFixture(t, st, "example-model-4-alpha")
	})
	mid := time.Unix(1789990000, 0).In(quotaTZ)
	mid = time.Date(mid.Year(), mid.Month(), mid.Day(), 0, 0, 0, 0, quotaTZ)
	url := srv.URL + "/usage/daily?token=sekrit&from=" + neturl.QueryEscape(mid.Format(time.RFC3339)) + "&to=" + neturl.QueryEscape(mid.Add(24*time.Hour).Format(time.RFC3339))
	resp, err := jarClient(t).Get(url)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		t.Fatalf("status = %d", resp.StatusCode)
	}
	var daily UsageDaily
	if err := json.NewDecoder(resp.Body).Decode(&daily); err != nil {
		t.Fatal(err)
	}
	if len(daily.Days) != 1 {
		t.Fatalf("days = %d, want 1", len(daily.Days))
	}
	var small, legacy *DailyModelUsage
	for i := range daily.Days[0].Models {
		mu := &daily.Days[0].Models[i]
		if mu.Model == "example-model-4-alpha" {
			small = mu
		}
		if mu.Model == "legacy-only" {
			legacy = mu
		}
	}
	if small == nil || legacy == nil {
		t.Fatalf("models missing: %+v", daily.Days[0].Models)
	}
	if small.AvgTTFTS == nil || *small.AvgTTFTS != 0.3 {
		t.Errorf("avg_ttft_s = %v, want 0.3 (mean 250ms rounded to 0.1s)", small.AvgTTFTS)
	}
	if small.AvgTokensPerSec == nil || *small.AvgTokensPerSec != 45 {
		t.Errorf("avg_tokens_per_sec = %v, want 45 (arithmetic mean of A=50,B=40)", small.AvgTokensPerSec)
	}
	// 原 token/请求聚合不变：small 5 行（A–E），completion 合计 170。
	if small.Requests != 5 || small.Completion != 170 {
		t.Errorf("small base agg = %+v", small.ModelUsage)
	}
	// 无有效样本的模型两个均值都为 null。
	if legacy.AvgTTFTS != nil || legacy.AvgTokensPerSec != nil {
		t.Errorf("legacy-only means = %v/%v, want nil/nil", legacy.AvgTTFTS, legacy.AvgTokensPerSec)
	}
}

// /usage/requests 新行三个字段准确；历史/非流式行显式 JSON null。
func TestUsageRequestsTimingJSON(t *testing.T) {
	srv, _ := setup(t, 200, whamPlusBody, true, func(st *store.Store) {
		insertDailyFixture(t, st, "example-model-4-alpha")
	})
	mid := time.Unix(1789990000, 0).In(quotaTZ)
	mid = time.Date(mid.Year(), mid.Month(), mid.Day(), 0, 0, 0, 0, quotaTZ)
	url := srv.URL + "/usage/requests?token=sekrit&from=" + neturl.QueryEscape(mid.Format(time.RFC3339)) + "&to=" + neturl.QueryEscape(mid.Add(24*time.Hour).Format(time.RFC3339))
	resp, err := jarClient(t).Get(url)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	body := readAll(t, resp)
	if !strings.Contains(body, `"ttft_s":0.1`) || !strings.Contains(body, `"gen_ms":2000`) || !strings.Contains(body, `"tokens_per_sec":50`) {
		t.Errorf("row A timing fields missing:\n%s", body)
	}
	// 历史行 E 与非流式行 C 必须显式 null（不是 0/NaN/缺字段）。
	if !strings.Contains(body, `"ttft_s":null`) || !strings.Contains(body, `"gen_ms":null`) || !strings.Contains(body, `"tokens_per_sec":null`) {
		t.Errorf("null timings not rendered explicitly:\n%s", body)
	}
	if strings.Contains(body, "NaN") {
		t.Error("NaN leaked into JSON")
	}
}

// /usage 双窗口的 models 不携带 daily 专用字段（扩展范围不泄漏）。
func TestUsageWindowsNoDailyFieldsLeak(t *testing.T) {
	srv, _ := setup(t, 200, whamPlusBody, true, func(st *store.Store) {
		insertDailyFixture(t, st, "example-model-4-alpha")
	})
	resp, err := jarClient(t).Get(srv.URL + "/usage?token=sekrit")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	body := readAll(t, resp)
	for _, banned := range []string{"avg_ttft_s", "avg_tokens_per_sec", "ttft_s"} {
		if strings.Contains(body, banned) {
			t.Errorf("/usage leaked daily/timing field %q", banned)
		}
	}
	// 正向断言：种子数据确实落入窗口（models 非空含 small），上面的
	// "无泄漏"不是空响应造成的假阳性。
	var usage struct {
		Meter struct {
			Windows []struct {
				Models []struct {
					Model string `json:"model"`
				} `json:"models"`
			} `json:"windows"`
		} `json:"meter"`
	}
	if err := json.Unmarshal([]byte(body), &usage); err != nil {
		t.Fatalf("decode /usage: %v", err)
	}
	if len(usage.Meter.Windows) == 0 {
		t.Fatal("meter.windows empty, want seeded windows")
	}
	foundLuna := false
	for _, w := range usage.Meter.Windows {
		for _, mu := range w.Models {
			if mu.Model == "example-model-4-alpha" {
				foundLuna = true
			}
		}
	}
	if !foundLuna {
		t.Errorf("no window carries seeded model example-model-4-alpha: %s", body)
	}
}
