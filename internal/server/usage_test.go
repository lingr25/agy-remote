package server

import (
	"path/filepath"
	"testing"
	"time"

	"agy-remote/internal/proto"
)

func TestUsageStoreAndQuotaParser(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "usage.jsonl")
	st, err := OpenUsageStore(path)
	if err != nil {
		t.Fatalf("open empty: %v", err)
	}

	now := time.Now()
	recs := []UsageRecord{
		// mac: within 5h
		{TS: now.Add(-1 * time.Hour).Unix(), Slot: "mac", Model: "gemini-4-neon", Tokens: proto.TokenUsage{InputTokens: 1000, OutputTokens: 200, ThoughtTokens: 100, CachedReadTokens: 500, TotalTokens: 1200}},
		// mac: 2 days ago (in 7d & 30d, not 5h)
		{TS: now.Add(-48 * time.Hour).Unix(), Slot: "mac", Model: "claude-opus-5-5", Tokens: proto.TokenUsage{InputTokens: 3000, OutputTokens: 500, TotalTokens: 3500}},
		// mac: 15 days ago (in 30d, not 7d)
		{TS: now.Add(-15 * 24 * time.Hour).Unix(), Slot: "mac", Model: "gemini-4-hydrogen", Tokens: proto.TokenUsage{InputTokens: 4000, OutputTokens: 100, TotalTokens: 4100}},
		// mac: 45 days ago (only in Total)
		{TS: now.Add(-45 * 24 * time.Hour).Unix(), Slot: "mac", Model: "gemini-4-carbon", Tokens: proto.TokenUsage{InputTokens: 9000, OutputTokens: 1000, TotalTokens: 10000}},
		// win-a: within 5h (must not leak into mac)
		{TS: now.Add(-30 * time.Minute).Unix(), Slot: "win-a", Model: "gemini-4-neon", Tokens: proto.TokenUsage{InputTokens: 700, OutputTokens: 300, TotalTokens: 1000}},
	}
	for _, r := range recs {
		if err := st.Record(r); err != nil {
			t.Fatalf("record: %v", err)
		}
	}

	// Re-open to verify persistence & cutoff loading.
	st2, err := OpenUsageStore(path)
	if err != nil {
		t.Fatalf("reopen: %v", err)
	}
	mac := st2.SummaryForSlot("mac", now)
	if mac.FiveHour.Tokens.TotalTokens != 1200 || mac.FiveHour.Turns != 1 {
		t.Fatalf("mac 5h mismatch: %+v", mac.FiveHour)
	}
	if mac.Weekly.Tokens.TotalTokens != 4700 || mac.Weekly.Turns != 2 {
		t.Fatalf("mac 7d mismatch: %+v", mac.Weekly)
	}
	if mac.Weekly.ByGroup["gemini"] != 1200 || mac.Weekly.ByGroup["claude_gpt"] != 3500 {
		t.Fatalf("mac 7d by_group mismatch: %+v", mac.Weekly.ByGroup)
	}
	if mac.Monthly.Tokens.TotalTokens != 8800 || mac.Monthly.Turns != 3 {
		t.Fatalf("mac 30d mismatch: %+v", mac.Monthly)
	}
	if mac.Total.Tokens.TotalTokens != 18800 || mac.Total.Turns != 4 {
		t.Fatalf("mac total mismatch: %+v", mac.Total)
	}

	win := st2.SummaryForSlot("win-a", now)
	if win.FiveHour.Tokens.TotalTokens != 1000 || win.Total.Turns != 1 {
		t.Fatalf("win-a mismatch: %+v", win)
	}

	// Verify exact agy 1.5.28 `agy usage --json` payload parsing.
	sample := []byte(`{"status":"SUCCESS","command":{"name":"usage","data":{"groups":[{"name":"Gemini Models","buckets":[{"id":"gemini-weekly","name":"Weekly Limit Remaining","window":"weekly","remaining_fraction":0.8193,"reset_time":"2026-12-20T00:15:33Z"},{"id":"gemini-5h","name":"Five Hour Limit Remaining","window":"5h","remaining_fraction":0.9119,"reset_time":"2026-12-18T11:21:30Z"}]},{"name":"Claude and GPT models","buckets":[{"id":"3p-weekly","name":"Weekly Limit Remaining","window":"weekly","remaining_fraction":1},{"id":"3p-5h","name":"Five Hour Limit Remaining","window":"5h","remaining_fraction":1}]}]}}}`)
	groups, err := parseAgyUsageJSON(sample)
	if err != nil {
		t.Fatalf("parse quota: %v", err)
	}
	if len(groups) != 2 || len(groups[0].Buckets) != 2 || groups[0].Buckets[0].ResetTime != "2026-12-20T00:15:33Z" {
		t.Fatalf("unexpected parsed groups: %+v", groups)
	}

	// Verify PromptResponse.usage extraction (exact agy 1.5.28 camelCase).
	sr, u, ok := extractPromptUsage(map[string]any{
		"stopReason": "end_turn",
		"usage": map[string]any{
			"inputTokens":       float64(10017),
			"outputTokens":      float64(21),
			"cachedReadTokens":  float64(500),
			"cachedWriteTokens": float64(0),
			"thoughtTokens":     float64(19),
			"totalTokens":       float64(10038),
		},
	})
	if !ok || sr != "end_turn" || u.InputTokens != 10017 || u.ThoughtTokens != 19 || u.CachedReadTokens != 500 || u.TotalTokens != 10038 {
		t.Fatalf("extractPromptUsage mismatch: ok=%v sr=%q u=%+v", ok, sr, u)
	}
}
