package run

import (
	"testing"
	"time"
)

func fptr(v float64) *float64 { return &v }

func TestExtractJSONPath(t *testing.T) {
	doc := map[string]any{
		"symbol": "BTCUSDT",
		"price":  "79500.50",
		"data": map[string]any{
			"items": []any{
				map[string]any{"tag_name": "v2.1.0", "score": float64(98)},
			},
		},
	}
	if v, ok := ExtractJSONPath(doc, "price"); !ok || v != "79500.50" {
		t.Fatalf("unexpected price: %v %v", v, ok)
	}
	if v, ok := ExtractJSONPath(doc, "$.data.items[0].tag_name"); !ok || v != "v2.1.0" {
		t.Fatalf("unexpected tag_name: %v %v", v, ok)
	}
	if _, ok := ExtractJSONPath(doc, "data.items[2].tag_name"); ok {
		t.Fatal("expected out-of-range index to fail")
	}
}

func TestEvaluateWatcherCondition(t *testing.T) {
	body1 := []byte(`{"price":"80000.00","status":"operational"}`)
	body2 := []byte(`{"price":"75000.00","status":"degraded"}`)

	// Numeric lt
	cfgLT := HTTPJSONWatcherConfig{URL: "https://api.example.com/p", ExtractPath: "price", Operator: WatcherOpLT, Threshold: fptr(79000)}
	trig, cur, _, err := EvaluateWatcherCondition(cfgLT, WatcherCursorState{}, body1, false)
	if err != nil || trig || cur.LastNumeric == nil || *cur.LastNumeric != 80000 {
		t.Fatalf("expected no trigger at 80000, got trig=%v cur=%+v err=%v", trig, cur, err)
	}
	trig, _, _, err = EvaluateWatcherCondition(cfgLT, cur, body2, false)
	if err != nil || !trig {
		t.Fatalf("expected trigger at 75000 < 79000, got trig=%v err=%v", trig, err)
	}

	// pct_change_lte (-6.25% <= -5%)
	cfgPct := HTTPJSONWatcherConfig{URL: "https://api.example.com/p", ExtractPath: "price", Operator: WatcherOpPctChangeLTE, Threshold: fptr(-5)}
	trig, cur, _, err = EvaluateWatcherCondition(cfgPct, WatcherCursorState{}, body1, true)
	if err != nil || trig {
		t.Fatalf("baseline should not trigger: trig=%v err=%v", trig, err)
	}
	trig, _, sig, err := EvaluateWatcherCondition(cfgPct, cur, body2, false)
	if err != nil || !trig {
		t.Fatalf("expected pct drop trigger, got trig=%v sig=%+v err=%v", trig, sig, err)
	}

	// changed operator
	cfgChanged := HTTPJSONWatcherConfig{URL: "https://api.example.com/p", ExtractPath: "status", Operator: WatcherOpChanged}
	trig, cur, _, err = EvaluateWatcherCondition(cfgChanged, WatcherCursorState{}, body1, false)
	if err != nil || trig {
		t.Fatalf("first sample changed should not trigger: trig=%v err=%v", trig, err)
	}
	trig, _, _, err = EvaluateWatcherCondition(cfgChanged, cur, body2, false)
	if err != nil || !trig {
		t.Fatalf("status change should trigger: trig=%v err=%v", trig, err)
	}

	// contains operator
	cfgContains := HTTPJSONWatcherConfig{URL: "https://api.example.com/p", ExtractPath: "status", Operator: WatcherOpContains, TargetValue: "DEGRAD"}
	trig, _, _, err = EvaluateWatcherCondition(cfgContains, WatcherCursorState{}, body2, false)
	if err != nil || !trig {
		t.Fatalf("contains should trigger case-insensitively: trig=%v err=%v", trig, err)
	}
}

func TestInActiveWindow(t *testing.T) {
	win := &WatcherActiveWindow{
		Timezone: "Asia/Shanghai",
		Days:     []int{1, 2, 3, 4, 5},
		Ranges:   []string{"09:25-11:35", "12:55-15:05"},
	}
	loc, _ := time.LoadLocation("Asia/Shanghai")
	// Monday 10:00 -> in
	if !InActiveWindow(win, "", time.Date(2026, 12, 28, 10, 0, 0, 0, loc)) {
		t.Fatal("expected Monday 10:00 inside window")
	}
	// Monday 12:00 (lunch break) -> out
	if InActiveWindow(win, "", time.Date(2026, 12, 28, 12, 0, 0, 0, loc)) {
		t.Fatal("expected Monday 12:00 outside lunch break window")
	}
	// Sunday 10:00 -> out
	if InActiveWindow(win, "", time.Date(2026, 12, 27, 10, 0, 0, 0, loc)) {
		t.Fatal("expected Sunday outside weekday window")
	}
}

func TestMatchWebhookFilter(t *testing.T) {
	payload := map[string]any{
		"action": "opened",
		"repo":   map[string]any{"name": "mass"},
	}
	if !MatchWebhookFilter(nil, payload) {
		t.Fatal("nil filter should match")
	}
	if !MatchWebhookFilter(map[string]any{"action": []any{"opened", "reopened"}, "repo.name": "mass"}, payload) {
		t.Fatal("expected compound filter to match")
	}
	if MatchWebhookFilter(map[string]any{"action": "closed"}, payload) {
		t.Fatal("expected mismatched filter to return false")
	}
}

func TestValidateHTTPJSONWatcherConfigMethodBodyAndHeaders(t *testing.T) {
	// Valid POST with JSON body and auth headers
	valid := HTTPJSONWatcherConfig{
		Method: "POST",
		URL:    "https://fosun.afinn.cn/api/v1/market/quote",
		Body:   []byte(`{"symbols":["00700.HK"]}`),
		Headers: map[string]string{
			"Authorization": "Bearer test-read-token",
		},
		ExtractPath: "data.quotes[0].lastPrice",
		Operator:    WatcherOpLT,
		Threshold:   fptr(390),
	}
	if err := ValidateHTTPJSONWatcherConfig(valid); err != nil {
		t.Fatalf("expected valid POST+headers config, got %v", err)
	}

	// Unsupported HTTP method rejected
	badMethod := valid
	badMethod.Method = "DELETE"
	if err := ValidateHTTPJSONWatcherConfig(badMethod); err == nil {
		t.Fatal("expected DELETE method to be rejected")
	}

	// GET with body rejected
	getWithBody := valid
	getWithBody.Method = "GET"
	if err := ValidateHTTPJSONWatcherConfig(getWithBody); err == nil {
		t.Fatal("expected GET with body to be rejected")
	}

	// Header injection characters rejected
	badHdr := valid
	badHdr.Headers = map[string]string{"Authorization": "Bearer bad\r\nX-Injected: 1"}
	if err := ValidateHTTPJSONWatcherConfig(badHdr); err == nil {
		t.Fatal("expected CRLF header value to be rejected")
	}

	// Redacted masks header values and strips encrypted header bytes
	w := CompanionWatcher{
		Config:            valid,
		HeadersKeyID:      "key-1",
		HeadersCiphertext: []byte("secret-bytes"),
	}.Redacted()
	if w.Config.Headers["Authorization"] != "***" {
		t.Fatalf("expected redacted header value ***, got %q", w.Config.Headers["Authorization"])
	}
	if w.HeadersKeyID != "" || len(w.HeadersCiphertext) != 0 {
		t.Fatalf("expected encrypted fields cleared after Redacted(), got key=%q len=%d", w.HeadersKeyID, len(w.HeadersCiphertext))
	}
}
