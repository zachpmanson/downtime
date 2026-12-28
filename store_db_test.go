package main

import (
	"path/filepath"
	"testing"
	"time"
)

// TestStoreSeedsAndAllTimeUptimeFromDB verifies the restart path: persisted
// history re-seeds the in-memory bar window and uptime_pct is all-time.
func TestStoreSeedsAndAllTimeUptimeFromDB(t *testing.T) {
	path := filepath.Join(t.TempDir(), "h.db")
	db, err := OpenDB(path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()

	// 10 past checks: 9 up, 1 down -> 90% all-time.
	now := time.Now().Add(-time.Hour)
	for i := 0; i < 10; i++ {
		db.Append("web", Result{Time: now.Add(time.Duration(i) * time.Minute), Up: i != 5, Latency: 10 * time.Millisecond})
	}

	cfg := []MonitorConfig{{Name: "web", Type: "http", URL: "http://x", Interval: Duration(time.Minute)}}
	// Simulate a restart: fresh store with no in-memory data, same DB.
	st := NewStore(cfg, 100, 3, map[string]time.Time{}, db, now.Add(2*time.Hour))

	snap := st.Snapshot(now.Add(2*time.Hour), "index")
	if len(snap.Monitors) != 1 {
		t.Fatalf("expected 1 monitor, got %d", len(snap.Monitors))
	}
	m := snap.Monitors[0]
	if m.UptimePct != 90 {
		t.Fatalf("all-time uptime = %v, want 90", m.UptimePct)
	}
	if len(m.History) != 10 {
		t.Fatalf("seeded history len = %d, want 10", len(m.History))
	}
}

func TestDailyGapAfterRecoveryAndRestart(t *testing.T) {
	path := filepath.Join(t.TempDir(), "history.db")
	open := func() *DB {
		db, err := OpenDB(path)
		if err != nil {
			t.Fatal(err)
		}
		return db
	}
	db := open()
	cfg := []MonitorConfig{{Name: "web", Interval: Duration(time.Minute)}}
	before := time.Date(2026, 12, 20, 11, 33, 0, 0, time.Local)
	after := time.Date(2026, 12, 27, 17, 28, 0, 0, time.Local)
	db.Append("web", Result{Time: before, Up: true})
	st := NewStore(cfg, 1, 3, map[string]time.Time{"web": before}, db, after)
	st.Record("web", Result{Time: after, Up: true})
	check := func(st *Store) {
		t.Helper()
		m := st.Snapshot(after, "index").Monitors[0]
		if m.Status != "up" || m.UptimePct != 100 || len(m.Daily) != 8 {
			t.Fatalf("unexpected recovery: %+v", m)
		}
		for i, b := range m.Daily[1:7] {
			want := DayBucket{Day: before.AddDate(0, 0, i+1).Format(time.DateOnly)}
			if b != want {
				t.Errorf("unmonitored day: got %+v, want %+v", b, want)
			}
		}
	}
	check(st)
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	db = open()
	defer db.Close()
	check(NewStore(cfg, 1, 3, map[string]time.Time{"web": after}, db, after))

	// The gap remains as the pre-outage check falls outside the chart.
	now := before.AddDate(0, 0, dailyWindowDays)
	db.Append("web", Result{Time: now, Up: true})
	days, err := db.Daily("web", now)
	if err != nil || len(days) != dailyWindowDays || days[0].Day != "2026-12-21" || days[0].Pct != nil {
		t.Fatalf("window edge: %+v, %v", days, err)
	}
}

func TestStoreUptimeWindowedWithoutDB(t *testing.T) {
	cfg := []MonitorConfig{{Name: "a", Type: "http", URL: "http://x", Interval: Duration(time.Minute)}}
	st := NewStore(cfg, 100, 3, map[string]time.Time{}, nil, time.Now())
	for i := 0; i < 4; i++ {
		st.Record("a", Result{Time: time.Now().Add(time.Duration(i) * time.Second), Up: i != 1})
	}
	snap := st.Snapshot(time.Now(), "index")
	// 3 up of 4 -> 75%, computed from the in-memory window (no DB).
	if snap.Monitors[0].UptimePct != 75 {
		t.Fatalf("windowed uptime = %v, want 75", snap.Monitors[0].UptimePct)
	}
}
