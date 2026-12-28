package main

import (
	"log"
	"sync"
	"time"
)

// Transition describes a status flip worth notifying about.
type Transition struct {
	Monitor  string
	Up       bool          // true = recovered, false = went down
	Err      string        // last error (when going down)
	Downtime time.Duration // how long it was down (on recovery)
	Time     time.Time
}

// monitorState is the mutable per-monitor record held in memory.
type monitorState struct {
	cfg             MonitorConfig
	status          string // "up", "down", "pending", "unknown", "disabled"
	history         []Result
	gaps            gapCount // persisted history only; in-memory windows can evict checks
	consecutiveFail int
	lastCheck       time.Time
	since           time.Time // when the current status began
	downSince       time.Time // set while down, used to compute downtime
}

// gapFactor is how many check intervals may pass before a monitor is judged
// to have an unaccounted gap (i.e. downtime itself was likely down). Tolerates
// small scheduling jitter while still catching a real outage window.
const gapFactor = 2

type Store struct {
	mu          sync.RWMutex
	monitors    map[string]*monitorState
	order       []string // preserves config order for display
	historySize int
	threshold   int
	lastProbe   time.Time     // newest heartbeat across enabled, alerting monitors
	gapLimit    time.Duration // based on the fastest such monitor
	db          *DB           // optional SQLite persistence for all-time history
	// pages is the ordered page list ("index" always first) and pageMonitors
	// maps each page name to its monitor names in config order.
	pages        []string
	pageMonitors map[string][]string
}

// NewStore builds the in-memory store. lastChecks holds the persisted
// pre-restart last-check timestamps (nil/empty if none); any monitor whose
// last check is older than gapFactor check-intervals is seeded as "unknown"
// so the crossed window is shown as an honest gap rather than a guessed state.
// db seeds the in-memory bar window from persisted history (may be nil).
func NewStore(cfgs []MonitorConfig, historySize, threshold int, lastChecks map[string]time.Time, db *DB, now time.Time) *Store {
	s := &Store{
		monitors:     make(map[string]*monitorState),
		historySize:  historySize,
		threshold:    threshold,
		db:           db,
		pages:        []string{"index"}, // the default page always exists
		pageMonitors: make(map[string][]string),
	}
	for _, c := range cfgs {
		status := "pending"
		if c.Disabled {
			status = "disabled"
		}
		ms := &monitorState{cfg: c, status: status}
		if !c.Disabled {
			if c.ShouldNotify() {
				limit := max(5*time.Minute, gapFactor*c.Interval.D())
				if s.gapLimit == 0 || limit < s.gapLimit {
					s.gapLimit = limit
				}
				if lc := lastChecks[c.Name]; lc.After(s.lastProbe) && !lc.After(now) {
					s.lastProbe = lc
				}
			}
			// Seed the last check from the persisted heartbeat so a coverage
			// gap can be reconstructed across the restart.
			if lc, ok := lastChecks[c.Name]; ok && !lc.IsZero() {
				ms.lastCheck = lc
				gap := now.Sub(lc)
				if gap > gapFactor*c.Interval.D() {
					ms.status = "unknown"
					ms.since = lc
				}
			}
		}
		s.monitors[c.Name] = ms
		s.order = append(s.order, c.Name)

		// Build the page index in first-appearance order. "index" (the
		// default page) is always first — it's seeded above — so only named
		// pages are appended here.
		p := c.PageName()
		if p != "index" && !s.HasPage(p) {
			s.pages = append(s.pages, p)
		}
		if members := s.pageMonitors[p]; members == nil {
			s.pageMonitors[p] = []string{c.Name}
		} else {
			s.pageMonitors[p] = append(members, c.Name)
		}
	}

	// Re-seed the in-memory bar window from persisted history so the page and
	// status survive restarts. Monitors flagged "unknown" (a real coverage gap
	// when downtime itself was down) are deliberately left seeded-empty so the
	// gap stays visible until a fresh check arrives.
	if db != nil {
		for _, name := range s.order {
			ms := s.monitors[name]
			if ms.cfg.CountUnmonitoredAsDown && !ms.cfg.Disabled {
				gaps, err := db.gaps(name, ms.cfg.Interval.D())
				if err != nil {
					log.Printf("db: cannot load gaps for %s, using recorded checks only: %v", name, err)
					ms.cfg.CountUnmonitoredAsDown = false
				} else {
					ms.gaps = gaps
				}
			}
			if ms.cfg.Disabled || ms.status == "unknown" {
				continue
			}
			rows, err := db.Recent(name, s.historySize)
			if err != nil {
				log.Printf("db: seed %s failed: %v", name, err)
				continue
			}
			for _, r := range rows {
				_ = s.applyLocked(name, r)
			}
		}
	}
	return s
}

// HasPage reports whether the named page exists ("index" always exists for
// any non-empty monitor set, since unset pages default to it).
func (s *Store) HasPage(p string) bool {
	for _, q := range s.pages {
		if q == p {
			return true
		}
	}
	return false
}

// Pages returns the ordered page list ("index" first) for the UI nav.
func (s *Store) Pages() []string {
	return s.pages
}

// probeGap advances one shared heartbeat on live checks only. Concurrent
// results can arrive out of order; only the first after a gap claims it.
func (s *Store) probeGap(at time.Time) time.Duration {
	at = at.Round(0) // use wall time across suspend as well as process restarts
	s.mu.Lock()
	defer s.mu.Unlock()
	prev := s.lastProbe
	if !at.After(prev) {
		return 0
	}
	s.lastProbe = at
	if prev.IsZero() || at.Sub(prev) <= s.gapLimit {
		return 0
	}
	return at.Sub(prev)
}

// Record stores a result, persists it to the optional SQLite history, and
// returns a Transition if the check caused a confirmed status flip (nil
// otherwise).
func (s *Store) Record(name string, r Result) *Transition {
	s.mu.Lock()
	defer s.mu.Unlock()
	ms := s.monitors[name]
	if ms == nil {
		return nil
	}
	s.db.recordHTTPFailure(name, r)
	// Do not retain sensitive headers in the ring buffer or startup history.
	r.HTTP = nil
	t := s.applyLocked(name, r)
	if s.db != nil {
		persisted := s.db.Append(name, r)
		if persisted && ms.cfg.CountUnmonitoredAsDown {
			ms.gaps.observe(r.Time, ms.cfg.Interval.D())
		}
	}
	return t
}

// applyLocked applies a result to the in-memory state and derives any
// transition. The caller must hold the lock. It is shared by live recording
// and startup seeding (seeding never persists, so history can't duplicate).
func (s *Store) applyLocked(name string, r Result) *Transition {
	ms := s.monitors[name]

	ms.lastCheck = r.Time
	ms.history = append(ms.history, r)
	if len(ms.history) > s.historySize {
		ms.history = ms.history[len(ms.history)-s.historySize:]
	}

	if r.Up {
		ms.consecutiveFail = 0
		// A single success clears a down state (fast recovery signal).
		if ms.status != "up" {
			// First check after startup (or after an unknown gap) only
			// establishes a baseline — don't fire a "recovered" alert for
			// every healthy service on restart.
			baseline := ms.status == "pending" || ms.status == "unknown"
			var downtime time.Duration
			if !ms.downSince.IsZero() {
				downtime = r.Time.Sub(ms.downSince)
			}
			ms.status = "up"
			ms.since = r.Time
			ms.downSince = time.Time{}
			if baseline || !ms.cfg.ShouldNotify() {
				return nil
			}
			return &Transition{Monitor: name, Up: true, Downtime: downtime, Time: r.Time}
		}
		// A success while already "up" must still clear any open-ended
		// downSince left by a sub-threshold blip. Otherwise that stale blip
		// contaminates the start time of a later genuine outage and inflates
		// the reported downtime (e.g. "recovered after 14h50m" for a 1m blip).
		ms.downSince = time.Time{}
		return nil
	}

	// Failure.
	ms.consecutiveFail++
	if ms.downSince.IsZero() {
		ms.downSince = r.Time
	}
	// Only flip to "down" (and notify) once the monitor's threshold is crossed
	// (its own override, else the global one), and only on the transition
	// itself — not on every subsequent failure.
	if ms.status != "down" && ms.consecutiveFail >= ms.cfg.Threshold(s.threshold) {
		// If it was already down when we first looked (startup baseline),
		// record it silently instead of alerting on restart. Likewise for
		// monitors opted out of alerts (notify: false) — the page still
		// flips, but no event is emitted.
		baseline := ms.status == "pending"
		ms.status = "down"
		ms.since = r.Time
		if baseline || !ms.cfg.ShouldNotify() {
			return nil
		}
		return &Transition{Monitor: name, Up: false, Err: r.Err, Time: r.Time}
	}
	return nil
}

// gapCount estimates missed scheduled checks without inserting fake results.
// Round to the nearest interval so small scheduling jitter costs nothing.
// The next observation closes the gap and is itself a real check.
type gapCount struct {
	last   time.Time
	missed int64
}

func (g *gapCount) observe(at time.Time, interval time.Duration) {
	at = at.Round(0)
	if !at.After(g.last) || interval <= 0 {
		return
	}
	if !g.last.IsZero() {
		steps := at.Sub(g.last).Round(interval) / interval
		g.missed += max(0, int64(steps)-1)
	}
	g.last = at
}

// --- Snapshot types for the JSON API ---

type ResultSnapshot struct {
	Time      time.Time `json:"time"`
	Up        bool      `json:"up"`
	LatencyMs float64   `json:"latency_ms"`
	Err       string    `json:"err,omitempty"`
}

// DayBucket is one day's worth of a monitor's check history, used to render
// each status bar as a much bigger window (a day) instead of a single probe.
type DayBucket struct {
	Day   string   `json:"day"` // "2006-01-02" in local time
	Up    int64    `json:"up"`
	Total int64    `json:"total"`
	Pct   *float64 `json:"pct"` // null for an unmonitored day, not 0% up
}

type MonitorSnapshot struct {
	Name          string           `json:"name"`
	Type          string           `json:"type"`
	Target        string           `json:"target"`
	Status        string           `json:"status"`
	UptimePct     float64          `json:"uptime_pct"`
	LastLatencyMs float64          `json:"last_latency_ms"`
	LastCheck     *time.Time       `json:"last_check,omitempty"`
	Since         *time.Time       `json:"since,omitempty"`
	History       []ResultSnapshot `json:"history"`
	Daily         []DayBucket      `json:"daily"`

	CountUnmonitoredAsDown bool  `json:"count_unmonitored_as_down,omitempty"`
	MissedChecks           int64 `json:"missed_checks,omitempty"`
}

type Snapshot struct {
	Generated time.Time         `json:"generated"`
	Monitors  []MonitorSnapshot `json:"monitors"`
}

// Snapshot returns a read-only view suitable for JSON encoding, restricted to
// the monitors assigned to the given page ("index" = the root page).
func (s *Store) Snapshot(now time.Time, page string) Snapshot {
	s.mu.RLock()
	defer s.mu.RUnlock()

	out := Snapshot{Generated: now, Monitors: make([]MonitorSnapshot, 0, len(s.order))}
	for _, name := range s.order {
		ms := s.monitors[name]
		if ms.cfg.PageName() != page {
			continue
		}
		snap := MonitorSnapshot{
			Name:    ms.cfg.Name,
			Type:    ms.cfg.Type,
			Target:  ms.cfg.Endpoint(),
			Status:  ms.status,
			History: make([]ResultSnapshot, 0, len(ms.history)),
		}
		if !ms.lastCheck.IsZero() {
			t := ms.lastCheck
			snap.LastCheck = &t
		}
		if !ms.since.IsZero() {
			t := ms.since
			snap.Since = &t
		}

		snap.CountUnmonitoredAsDown = ms.cfg.CountUnmonitoredAsDown
		gaps := ms.gaps // work on a copy so polling cannot advance the heartbeat
		var stats Stats
		for _, r := range ms.history {
			if s.db == nil && snap.CountUnmonitoredAsDown {
				gaps.observe(r.Time, ms.cfg.Interval.D())
			}
			stats.Total++
			if r.Up {
				stats.Up++
			}
			snap.History = append(snap.History, ResultSnapshot{
				Time:      r.Time,
				Up:        r.Up,
				LatencyMs: float64(r.Latency.Microseconds()) / 1000,
				Err:       r.Err,
			})
		}
		if n := len(ms.history); n > 0 {
			snap.LastLatencyMs = snap.History[n-1].LatencyMs
		}
		// Per-day bars: aggregate the trailing window from persisted history
		// when available (survives restarts), else bucket the in-memory window.
		// Disabled/unknown monitors show no bars, so skip them.
		if ms.status != "disabled" && ms.status != "unknown" {
			if s.db != nil {
				if d, err := s.db.Daily(name, now); err == nil {
					snap.Daily = d
				}
			} else {
				snap.Daily = dailyFromResults(ms.history)
			}
		}
		if s.db != nil {
			// All-time uptime, or the in-memory window without persistence.
			stats, _ = s.db.AllTime(name)
		}
		if snap.CountUnmonitoredAsDown {
			gaps.observe(now, ms.cfg.Interval.D())
			snap.MissedChecks = gaps.missed
		}
		if total := stats.Total + snap.MissedChecks; total > 0 {
			snap.UptimePct = float64(stats.Up) / float64(total) * 100
		}
		out.Monitors = append(out.Monitors, snap)
	}
	return out
}

// dayStart truncates t to the start of its calendar day in the local zone.
func dayStart(t time.Time) time.Time {
	y, m, d := t.Date()
	return time.Date(y, m, d, 0, 0, 0, 0, t.Location())
}

// dailyFromResults buckets an in-memory check window into per-local-day bars.
// It's the fallback when SQLite persistence is disabled (no full-day history).
func dailyFromResults(hist []Result) []DayBucket {
	if len(hist) == 0 {
		return nil
	}
	counts := make(map[string]Stats)
	for _, r := range hist {
		day := r.Time.Local().Format(time.DateOnly)
		c := counts[day]
		c.Total++
		if r.Up {
			c.Up++
		}
		counts[day] = c
	}
	return dailyBuckets(hist[0].Time, hist[len(hist)-1].Time, counts)
}

// Keep calendar gaps visible, but never pad days before monitoring began.
// Walk local dates rather than 24-hour durations across daylight saving changes.
func dailyBuckets(first, last time.Time, counts map[string]Stats) []DayBucket {
	end := dayStart(last.Local())
	start := dayStart(first.Local())
	if cutoff := end.AddDate(0, 0, 1-dailyWindowDays); start.Before(cutoff) {
		start = cutoff
	}
	out := make([]DayBucket, 0, dailyWindowDays)
	for date := start; !date.After(end); date = date.AddDate(0, 0, 1) {
		day := date.Format(time.DateOnly)
		c := counts[day]
		b := DayBucket{Day: day, Up: c.Up, Total: c.Total}
		if c.Total > 0 {
			b.Pct = new(float64(c.Up) / float64(c.Total) * 100)
		}
		out = append(out, b)
	}
	return out
}
