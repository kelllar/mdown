package mdown

import (
	"path/filepath"
	"testing"
	"time"
)

func TestUptimeRecentTicks(t *testing.T) {
	u := NewUptime(filepath.Join(t.TempDir(), "uptime.json"))
	base := time.Date(2026, 11, 26, 12, 0, 0, 0, time.UTC)
	clock := base
	u.now = func() time.Time { return clock }
	// 30 minutes of good checks, then 5 failed, then a 10-minute silence, then 4 good
	for i := 0; i < 30; i++ {
		u.RecordTimed(true, 100+i)
		clock = clock.Add(time.Minute)
	}
	for i := 0; i < 5; i++ {
		u.RecordTimed(false, 0)
		clock = clock.Add(time.Minute)
	}
	clock = clock.Add(10 * time.Minute)
	for i := 0; i < 4; i++ {
		u.RecordTimed(true, 200)
		clock = clock.Add(time.Minute)
	}
	clock = clock.Add(-time.Minute) // "now" is the last sample

	rec := u.Summary(30)["recent"].(map[string]any)
	ticks := rec["ticks"].([]any)
	if len(ticks) != 96 {
		t.Fatalf("want 96 ticks, got %d", len(ticks))
	}
	var seen []map[string]any
	nulls := 0
	for _, tk := range ticks {
		if tk == nil {
			nulls++
			continue
		}
		seen = append(seen, tk.(map[string]any))
	}
	if len(seen) != 4 || nulls != 92 {
		t.Fatalf("want 4 measured ticks after start, got %d (nulls %d)", len(seen), nulls)
	}
	if seen[0]["up"] != 15 || seen[0]["total"] != 15 {
		t.Fatalf("first tick: %v", seen[0])
	}
	if seen[2]["up"] != 0 || seen[2]["total"].(int) < 15 {
		// 12:30-12:45: 5 failed checks and 10 unmeasured minutes, all down
		t.Fatalf("third tick should be all down: %v", seen[2])
	}
	if rec["lastMs"] != 200 {
		t.Fatalf("lastMs: %v", rec["lastMs"])
	}

	// survives a restart
	u.Flush()
	again := NewUptime(u.path)
	again.now = func() time.Time { return clock }
	if got := len(again.recent); got != 39 {
		t.Fatalf("reloaded %d samples, want 39", got)
	}
}
