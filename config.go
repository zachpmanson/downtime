package main

import (
	"encoding/json"
	"fmt"
	"os"
	"strings"
	"time"
)

// Duration wraps time.Duration so it can be parsed from a JSON string like "30s".
type Duration time.Duration

func (d *Duration) UnmarshalJSON(b []byte) error {
	var s string
	if err := json.Unmarshal(b, &s); err != nil {
		return err
	}
	v, err := time.ParseDuration(s)
	if err != nil {
		return fmt.Errorf("invalid duration %q: %w", s, err)
	}
	*d = Duration(v)
	return nil
}

func (d Duration) D() time.Duration { return time.Duration(d) }

type Config struct {
	Listen      string          `json:"listen"`
	HistorySize int             `json:"history_size"`
	Monitors    []MonitorConfig `json:"monitors"`
	XMPP        XMPPConfig      `json:"xmpp"`
	// StateFile is where per-monitor last-check timestamps are persisted so
	// that after a restart a coverage gap can be reconstructed as "unknown".
	// Empty disables persistence.
	StateFile string `json:"state_file"`
	// DBPath is where per-check history is persisted to SQLite, making uptime
	// percentages all-time. Empty disables persistence (windowed uptime only).
	DBPath string `json:"db_path"`
}

type MonitorConfig struct {
	Name         string   `json:"name"`
	Type         string   `json:"type"` // "http" | "tcp"
	URL          string   `json:"url"`
	Target       string   `json:"target"`
	Interval     Duration `json:"interval"`
	Timeout      Duration `json:"timeout"`
	ExpectStatus []int    `json:"expect_status"`
	Keyword      string   `json:"keyword"`
	// BasicAuth sets credentials for http monitors that sit behind HTTP Basic
	// auth (e.g. a Caddy `basicauth` gate). Password may reference an
	// environment variable via "env:VAR".
	BasicAuth *BasicAuthConfig `json:"basic_auth,omitempty"`
	// Disabled marks a temporarily-decommissioned service: it's shown greyed
	// out on the status page but never probed and never alerts.
	Disabled bool `json:"disabled"`
	// Page groups this monitor onto its own page: "index" (the default when
	// unset) is served at /, other pages live on /<page> subpaths. Useful for
	// splitting third-party monitors from your own.
	Page string `json:"page"`
	// Notify toggles XMPP down/recovery alerts for just this monitor; the
	// status page and history behaviour are unaffected. Unset = notify (the
	// default). Useful for canaries expected to be down.
	Notify *bool `json:"notify,omitempty"`
	// CountUnmonitoredAsDown affects uptime only, never check history or alerts.
	CountUnmonitoredAsDown bool `json:"count_unmonitored_as_down,omitempty"`
	// LogResponseHeaders writes redacted HTTP response diagnostics to the
	// service log for every check, independently of notification settings.
	LogResponseHeaders bool `json:"log_response_headers,omitempty"`
	// FailureThreshold overrides the global xmpp.failure_threshold for just
	// this monitor; unset (or <= 0) = use the global value.
	FailureThreshold *int `json:"failure_threshold,omitempty"`
}

type BasicAuthConfig struct {
	User     string `json:"user"`
	Password string `json:"password"` // may be "env:VAR"
}

// Endpoint returns the human-facing target string for display / API.
func (m MonitorConfig) Endpoint() string {
	if m.Type == "http" {
		return m.URL
	}
	return m.Target
}

// PageName returns the effective page for this monitor: "index" unless the
// monitor sets its own.
func (m MonitorConfig) PageName() string {
	if m.Page == "" {
		return "index"
	}
	return m.Page
}

// ShouldNotify reports whether this monitor may fire XMPP down/recovery
// alerts. Unset keeps the default behaviour (alert on flips).
func (m MonitorConfig) ShouldNotify() bool {
	if m.Notify == nil {
		return true
	}
	return *m.Notify
}

// Threshold returns this monitor's effective down-flip threshold: its own
// override when set, else the global value.
func (m MonitorConfig) Threshold(global int) int {
	if m.FailureThreshold != nil && *m.FailureThreshold > 0 {
		return *m.FailureThreshold
	}
	return global
}

type XMPPConfig struct {
	Enabled          bool     `json:"enabled"`
	JID              string   `json:"jid"`
	Password         string   `json:"password"`
	Server           string   `json:"server"` // host:port override; defaults to JID domain :5222
	Recipients       []string `json:"recipients"`
	FailureThreshold int      `json:"failure_threshold"`
}

// resolveSecret expands an "env:VAR" reference into the environment variable's
// value; anything else is returned verbatim.
func resolveSecret(v string) string {
	if strings.HasPrefix(v, "env:") {
		return os.Getenv(strings.TrimPrefix(v, "env:"))
	}
	return v
}

func LoadConfig(path string) (*Config, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var c Config
	dec := json.NewDecoder(strings.NewReader(string(b)))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&c); err != nil {
		return nil, fmt.Errorf("parsing %s: %w", path, err)
	}

	// Defaults.
	if c.Listen == "" {
		c.Listen = ":8080"
	}
	if c.HistorySize <= 0 {
		c.HistorySize = 100
	}
	if c.XMPP.FailureThreshold <= 0 {
		c.XMPP.FailureThreshold = 3
	}

	// Validate page names early: each becomes a URL path segment ("index" is
	// the root default), so they must be single segments free of path/query
	// metacharacters and must not shadow static assets (no dots).
	for _, m := range c.Monitors {
		if m.Page == "" {
			continue
		}
		if len(m.Page) > 64 || strings.ContainsAny(m.Page, "/\\.%?# &+") {
			return nil, fmt.Errorf("invalid page %q for monitor %q: use a short name of letters, digits, '-' or '_'",
				m.Page, m.Name)
		}
	}
	if c.StateFile == "" {
		c.StateFile = "downtime-state.json"
	}
	if c.DBPath == "" {
		c.DBPath = "downtime.db"
	}
	c.XMPP.Password = resolveSecret(c.XMPP.Password)

	// Resolve any env:VAR references in basic-auth passwords. Secrets stay out
	// of the config file (and thus the Nix store) via the environmentFile.
	for i := range c.Monitors {
		if m := &c.Monitors[i]; m.BasicAuth != nil {
			m.BasicAuth.Password = resolveSecret(m.BasicAuth.Password)
		}
	}

	if err := c.validate(); err != nil {
		return nil, err
	}
	return &c, nil
}

func (c *Config) validate() error {
	if len(c.Monitors) == 0 {
		return fmt.Errorf("no monitors configured")
	}
	seen := map[string]bool{}
	for i := range c.Monitors {
		m := &c.Monitors[i]
		if m.Name == "" {
			return fmt.Errorf("monitor #%d: name is required", i)
		}
		if seen[m.Name] {
			return fmt.Errorf("duplicate monitor name %q", m.Name)
		}
		seen[m.Name] = true

		// A disabled monitor is never probed, so its probe fields needn't be
		// valid (a decommissioned service may have had its url/target removed).
		if m.Disabled {
			continue
		}

		if m.Interval.D() <= 0 {
			m.Interval = Duration(30 * time.Second)
		}
		if m.Timeout.D() <= 0 {
			m.Timeout = Duration(5 * time.Second)
		}
		switch m.Type {
		case "http":
			if m.URL == "" {
				return fmt.Errorf("monitor %q: http requires \"url\"", m.Name)
			}
		case "tcp":
			if m.Target == "" {
				return fmt.Errorf("monitor %q: tcp requires \"target\" (host:port)", m.Name)
			}
		default:
			return fmt.Errorf("monitor %q: unknown type %q (want \"http\" or \"tcp\")", m.Name, m.Type)
		}
	}

	if c.XMPP.Enabled {
		if c.XMPP.JID == "" || c.XMPP.Password == "" {
			return fmt.Errorf("xmpp enabled but jid/password missing")
		}
		if len(c.XMPP.Recipients) == 0 {
			return fmt.Errorf("xmpp enabled but no recipients")
		}
	}
	return nil
}
