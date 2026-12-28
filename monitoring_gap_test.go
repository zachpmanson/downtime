package main

import (
	"context"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"downtime/notify"
)

type gapNotifications chan notify.Event

func (ch gapNotifications) Notify(event notify.Event) error {
	ch <- event
	return nil
}

func TestMonitoringResumed(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()
	path := filepath.Join(t.TempDir(), "state.json")
	st := NewStateFile(path)
	cfg := []MonitorConfig{
		{Name: "a", Type: "http", URL: srv.URL, Interval: Duration(time.Minute), Timeout: Duration(time.Second)},
		{Name: "b", Type: "http", URL: srv.URL, Interval: Duration(2 * time.Minute), Timeout: Duration(time.Second)},
	}
	last := time.Now().Add(-7*24*time.Hour - 5*time.Hour)
	for name, at := range map[string]time.Time{"a": last, "b": last.Add(-time.Hour)} {
		if err := st.Set(name, at); err != nil {
			t.Fatal(err)
		}
	}
	st = NewStateFile(path)
	store := NewStore(cfg, 10, 3, st.LastChecks(), nil, time.Now())
	alerts := make(gapNotifications, 4)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan struct{})
	go func() {
		runMonitors(ctx, cfg, store, alerts, st)
		close(done)
	}()
	select {
	case e := <-alerts:
		if e.MonitoringGap != e.Time.Sub(last.Round(0)) || !strings.Contains(e.Message(), "Monitoring gap: 7d 5h") {
			t.Fatalf("wrong gap: %+v, %s", e, e.Message())
		}
	case <-time.After(5 * time.Second):
		t.Fatal("missing monitoring alert")
	}
	cancel()
	<-done
	restarted := NewStore(cfg, 10, 3, NewStateFile(path).LastChecks(), nil, time.Now())
	if gap := restarted.probeGap(time.Now()); gap != 0 {
		t.Fatalf("immediate restart reported the same gap: %s", gap)
	}
}

func TestMonitoringGapClaimedOnce(t *testing.T) {
	now := time.Now().Round(0)
	cfg := []MonitorConfig{
		{Name: "fast", Interval: Duration(time.Minute)},
		{Name: "slow", Interval: Duration(time.Hour)},
		{Name: "off", Disabled: true},
		{Name: "silent", Notify: new(false)},
	}
	st := NewStore(cfg, 1, 3, map[string]time.Time{
		"fast": now, "slow": now.Add(-time.Hour), "off": now.Add(time.Minute), "silent": now.Add(time.Minute),
	}, nil, now.Add(time.Minute))
	if gap := st.probeGap(now.Add(5 * time.Minute)); gap != 0 {
		t.Fatalf("short restart or stale individual monitor reported a gap: %v", gap)
	}
	// All checkers may finish at once, including one with an older start time.
	var wg sync.WaitGroup
	gaps := make(chan time.Duration, 20)
	for range cap(gaps) {
		wg.Go(func() { gaps <- st.probeGap(now.Add(15 * time.Minute)) })
	}
	wg.Wait()
	close(gaps)
	var count int
	for gap := range gaps {
		if gap != 0 {
			count++
			if gap != 10*time.Minute {
				t.Fatalf("gap = %v", gap)
			}
		}
	}
	if count != 1 || st.probeGap(now) != 0 || st.probeGap(now.Add(16*time.Minute)) != 0 {
		t.Fatalf("got %d claims or stale check rewound the heartbeat", count)
	}
}

func TestMonitoringGapSilentBaselines(t *testing.T) {
	now := time.Now()
	cfg := []MonitorConfig{{Name: "slow", Interval: Duration(time.Hour)}}
	st := NewStore(cfg, 1, 3, nil, nil, now)
	if st.probeGap(now) != 0 || st.probeGap(now.Add(time.Hour)) != 0 {
		t.Fatal("first run and normal hourly checks must stay silent")
	}
}
