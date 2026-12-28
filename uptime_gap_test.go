package main

import (
	"path/filepath"
	"reflect"
	"testing"
	"time"
)

func TestGapAccountingPerMonitor(t *testing.T) {
	cfg := []MonitorConfig{
		{Name: "local", Interval: Duration(time.Minute), CountUnmonitoredAsDown: true},
		{Name: "external", Interval: Duration(time.Minute)},
	}
	base := time.Date(2026, 12, 20, 11, 33, 0, 0, time.Local)
	after := base.Add(7*24*time.Hour + 5*time.Hour + 55*time.Minute)
	db, err := OpenDB(filepath.Join(t.TempDir(), "history.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	last := map[string]time.Time{}
	for _, c := range cfg {
		db.Append(c.Name, Result{Time: base, Up: true})
		last[c.Name] = base
	}
	st := NewStore(cfg, 1, 3, last, db, after)
	for _, c := range cfg {
		if tr := st.Record(c.Name, Result{Time: after, Up: true}); tr != nil {
			t.Fatalf("unexpected transition: %+v", tr)
		}
	}
	check := func(s *Store) {
		t.Helper()
		ms := s.Snapshot(after, "index").Monitors
		local, external := ms[0], ms[1]
		missed := int64(after.Sub(base)/time.Minute) - 1
		if local.MissedChecks != missed || local.UptimePct != 2/float64(2+missed)*100 {
			t.Fatalf("adjusted uptime %v, missed %d, want %d missed", local.UptimePct, local.MissedChecks, missed)
		}
		if external.UptimePct != 100 || external.MissedChecks != 0 {
			t.Fatalf("external monitor changed: %+v", external)
		}
		if len(local.Daily) != 8 || local.Daily[1].Pct != nil || !reflect.DeepEqual(local.Daily, external.Daily) {
			t.Fatal("gap accounting must not change the chart")
		}
	}
	check(st)
	check(NewStore(cfg, 1, 3, nil, db, after))
	stats, err := db.AllTime("local")
	if err != nil || stats.Total != 2 || stats.Up != 2 {
		t.Fatalf("stored observations changed: %+v, %v", stats, err)
	}
}

func TestGapAccountingWindow(t *testing.T) {
	cfg := []MonitorConfig{{Name: "test", Interval: Duration(time.Minute), CountUnmonitoredAsDown: true}}
	now := time.Now()
	st := NewStore(cfg, 2, 3, nil, nil, now)
	st.Record("test", Result{Time: now, Up: true})
	if m := st.Snapshot(now.Add(3*time.Minute), "index").Monitors[0]; m.MissedChecks != 2 {
		t.Fatalf("open gap: %+v", m)
	}
	st.Record("test", Result{Time: now.Add(181 * time.Second), Up: false})
	if m := st.Snapshot(now.Add(181*time.Second), "index").Monitors[0]; m.UptimePct != 25 {
		t.Fatalf("one up, two missed, one failed: %+v", m)
	}
	st.Record("test", Result{Time: now.Add(242 * time.Second), Up: true})
	if m := st.Snapshot(now.Add(242*time.Second), "index").Monitors[0]; m.UptimePct != 50 || m.MissedChecks != 0 {
		t.Fatalf("evicted gap or scheduling jitter counted: %+v", m)
	}
}
