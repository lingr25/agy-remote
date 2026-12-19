package server

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"agy-remote/internal/proto"
)

const (
	usageRetainWindow = 35 * 24 * time.Hour
	quotaCacheTTL     = 60 * time.Second
	quotaMinRefresh   = 3 * time.Second
)

// UsageRecord represents one completed ACP session/prompt turn recorded in usage.jsonl.
type UsageRecord struct {
	TS         int64            `json:"ts"`
	Slot       string           `json:"slot"`
	SessionID  string           `json:"session_id,omitempty"`
	ChatID     string           `json:"chat_id,omitempty"`
	Model      string           `json:"model,omitempty"`
	Thought    string           `json:"thought,omitempty"`
	StopReason string           `json:"stop_reason,omitempty"`
	DurationMs int64            `json:"duration_ms,omitempty"`
	Tokens     proto.TokenUsage `json:"tokens"`
}

type UsageStore struct {
	path string

	mu       sync.Mutex
	recent   []UsageRecord // records within usageRetainWindow
	totals   map[string]proto.UsageWindow
	earliest int64
}

func OpenUsageStore(path string) (*UsageStore, error) {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return nil, err
	}
	s := &UsageStore{
		path:   path,
		totals: map[string]proto.UsageWindow{},
	}
	f, err := os.Open(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return s, nil
		}
		return nil, err
	}
	defer f.Close()

	cutoff := time.Now().Add(-usageRetainWindow).Unix()
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 0, 64*1024), 4*1024*1024)
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" {
			continue
		}
		var rec UsageRecord
		if err := json.Unmarshal([]byte(line), &rec); err != nil || rec.Slot == "" {
			continue
		}
		s.ingestLocked(rec, cutoff)
	}
	return s, nil
}

func modelGroupKey(model string) string {
	m := strings.ToLower(strings.TrimSpace(model))
	switch {
	case strings.Contains(m, "claude"), strings.Contains(m, "gpt"):
		return "claude_gpt"
	case strings.Contains(m, "gemini"):
		return "gemini"
	case m == "":
		return "other"
	default:
		return "other"
	}
}

func addToWindow(w *proto.UsageWindow, rec UsageRecord) {
	w.Turns++
	w.Tokens.InputTokens += rec.Tokens.InputTokens
	w.Tokens.OutputTokens += rec.Tokens.OutputTokens
	w.Tokens.ThoughtTokens += rec.Tokens.ThoughtTokens
	w.Tokens.CachedReadTokens += rec.Tokens.CachedReadTokens
	w.Tokens.CachedWriteTokens += rec.Tokens.CachedWriteTokens
	tot := rec.Tokens.TotalTokens
	if tot == 0 {
		tot = rec.Tokens.InputTokens + rec.Tokens.OutputTokens
	}
	w.Tokens.TotalTokens += tot
	if w.ByGroup == nil {
		w.ByGroup = map[string]int64{}
	}
	w.ByGroup[modelGroupKey(rec.Model)] += tot
}

func cloneWindow(w proto.UsageWindow) proto.UsageWindow {
	out := w
	if len(w.ByGroup) > 0 {
		out.ByGroup = make(map[string]int64, len(w.ByGroup))
		for k, v := range w.ByGroup {
			out.ByGroup[k] = v
		}
	}
	return out
}

func (s *UsageStore) ingestLocked(rec UsageRecord, cutoff int64) {
	if s.earliest == 0 || (rec.TS > 0 && rec.TS < s.earliest) {
		s.earliest = rec.TS
	}
	tw := s.totals[rec.Slot]
	addToWindow(&tw, rec)
	s.totals[rec.Slot] = tw
	if rec.TS >= cutoff {
		s.recent = append(s.recent, rec)
	}
}

func (s *UsageStore) Record(rec UsageRecord) error {
	if rec.Slot == "" {
		return nil
	}
	if rec.TS == 0 {
		rec.TS = time.Now().Unix()
	}
	if rec.Tokens.TotalTokens == 0 {
		rec.Tokens.TotalTokens = rec.Tokens.InputTokens + rec.Tokens.OutputTokens
	}
	b, err := json.Marshal(rec)
	if err != nil {
		return err
	}
	b = append(b, '\n')

	s.mu.Lock()
	defer s.mu.Unlock()

	f, err := os.OpenFile(s.path, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	_, werr := f.Write(b)
	cerr := f.Close()
	if werr != nil {
		return werr
	}
	if cerr != nil {
		return cerr
	}

	cutoff := time.Now().Add(-usageRetainWindow).Unix()
	s.ingestLocked(rec, cutoff)
	// Periodically trim expired records from the head of s.recent.
	if len(s.recent) > 1024 && s.recent[0].TS < cutoff {
		kept := s.recent[:0]
		for _, r := range s.recent {
			if r.TS >= cutoff {
				kept = append(kept, r)
			}
		}
		s.recent = kept
	}
	return nil
}

func (s *UsageStore) Since() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.earliest == 0 {
		return ""
	}
	return time.Unix(s.earliest, 0).UTC().Format(time.RFC3339)
}

func (s *UsageStore) SummaryForSlot(slot string, now time.Time) proto.AccountUsageSummary {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.summaryForSlotLocked(slot, now)
}

func (s *UsageStore) summaryForSlotLocked(slot string, now time.Time) proto.AccountUsageSummary {
	c5h := now.Add(-5 * time.Hour).Unix()
	c7d := now.Add(-7 * 24 * time.Hour).Unix()
	c30d := now.Add(-30 * 24 * time.Hour).Unix()
	out := proto.AccountUsageSummary{
		Slot:  slot,
		Total: cloneWindow(s.totals[slot]),
	}
	for _, r := range s.recent {
		if r.Slot != slot {
			continue
		}
		if r.TS >= c30d {
			addToWindow(&out.Monthly, r)
		}
		if r.TS >= c7d {
			addToWindow(&out.Weekly, r)
		}
		if r.TS >= c5h {
			addToWindow(&out.FiveHour, r)
		}
	}
	return out
}

func (s *UsageStore) SummaryAll(now time.Time) []proto.AccountUsageSummary {
	s.mu.Lock()
	defer s.mu.Unlock()
	slots := make([]string, 0, len(s.totals))
	for k := range s.totals {
		slots = append(slots, k)
	}
	sort.Strings(slots)
	out := make([]proto.AccountUsageSummary, 0, len(slots))
	for _, sl := range slots {
		out = append(out, s.summaryForSlotLocked(sl, now))
	}
	return out
}

// quotaCache wraps `agy usage --json` with a short TTL and singleflight mutex.
type quotaCache struct {
	agyBin  string
	homeDir string

	mu        sync.Mutex
	cached    proto.QuotaInfo
	fetchedAt time.Time
	stale     bool

	fetchMu sync.Mutex
}

func newQuotaCache(agyBin, homeDir string) *quotaCache {
	return &quotaCache{agyBin: agyBin, homeDir: homeDir}
}

func (q *quotaCache) MarkStale() {
	q.mu.Lock()
	q.stale = true
	q.mu.Unlock()
}

func (q *quotaCache) Get(ctx context.Context, force bool) proto.QuotaInfo {
	q.mu.Lock()
	fresh := !q.fetchedAt.IsZero() && !q.stale && time.Since(q.fetchedAt) < quotaCacheTTL && q.cached.Error == ""
	tooSoon := !q.fetchedAt.IsZero() && time.Since(q.fetchedAt) < quotaMinRefresh && len(q.cached.Groups) > 0
	prev := q.cached
	q.mu.Unlock()
	if (fresh && !force) || (force && tooSoon) {
		return prev
	}

	q.fetchMu.Lock()
	defer q.fetchMu.Unlock()

	// Re-check after acquiring fetchMu in case another caller just refreshed.
	q.mu.Lock()
	fresh = !q.fetchedAt.IsZero() && !q.stale && time.Since(q.fetchedAt) < quotaCacheTTL && q.cached.Error == ""
	tooSoon = !q.fetchedAt.IsZero() && time.Since(q.fetchedAt) < quotaMinRefresh && len(q.cached.Groups) > 0
	prev = q.cached
	q.mu.Unlock()
	if (fresh && !force) || (force && tooSoon) {
		return prev
	}

	groups, err := fetchAgyQuota(ctx, q.agyBin, q.homeDir)
	now := time.Now().UTC()
	q.mu.Lock()
	defer q.mu.Unlock()
	if err != nil {
		res := q.cached
		res.Error = err.Error()
		q.cached = res
		return res
	}
	q.cached = proto.QuotaInfo{
		Groups:    groups,
		FetchedAt: now.Format(time.RFC3339),
	}
	q.fetchedAt = now
	q.stale = false
	return q.cached
}

func fetchAgyQuota(ctx context.Context, agyBin, homeDir string) ([]proto.QuotaGroup, error) {
	if agyBin == "" {
		return nil, errors.New("agy binary not configured")
	}
	cctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	cmd := exec.CommandContext(cctx, agyBin, "usage", "--json")
	if homeDir != "" {
		env := make([]string, 0, len(os.Environ())+1)
		for _, e := range os.Environ() {
			if !strings.HasPrefix(e, "HOME=") {
				env = append(env, e)
			}
		}
		env = append(env, "HOME="+homeDir)
		cmd.Env = env
	}
	out, err := cmd.CombinedOutput()
	if err != nil {
		msg := strings.TrimSpace(string(out))
		if len(msg) > 200 {
			msg = msg[:200]
		}
		if msg == "" {
			return nil, fmt.Errorf("agy usage failed: %w", err)
		}
		return nil, fmt.Errorf("agy usage failed: %s", msg)
	}
	return parseAgyUsageJSON(out)
}

func parseAgyUsageJSON(raw []byte) ([]proto.QuotaGroup, error) {
	var env struct {
		Status  string `json:"status"`
		Command struct {
			Data struct {
				Groups []struct {
					Name    string `json:"name"`
					Buckets []struct {
						ID                string  `json:"id"`
						Name              string  `json:"name"`
						Window            string  `json:"window"`
						RemainingFraction float64 `json:"remaining_fraction"`
						ResetTime         string  `json:"reset_time"`
					} `json:"buckets"`
				} `json:"groups"`
			} `json:"data"`
		} `json:"command"`
	}
	if err := json.Unmarshal(raw, &env); err != nil {
		return nil, fmt.Errorf("parse agy usage json: %w", err)
	}
	groups := make([]proto.QuotaGroup, 0, len(env.Command.Data.Groups))
	for _, g := range env.Command.Data.Groups {
		buckets := make([]proto.QuotaBucket, 0, len(g.Buckets))
		for _, b := range g.Buckets {
			frac := b.RemainingFraction
			if frac < 0 {
				frac = 0
			} else if frac > 1 {
				frac = 1
			}
			buckets = append(buckets, proto.QuotaBucket{
				ID:                b.ID,
				Name:              b.Name,
				Window:            b.Window,
				RemainingFraction: frac,
				ResetTime:         b.ResetTime,
			})
		}
		groups = append(groups, proto.QuotaGroup{Name: g.Name, Buckets: buckets})
	}
	return groups, nil
}
