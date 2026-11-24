package account

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"os"
	"path"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	"go.yaml.in/yaml/v3"
)

// Account kinds.
const (
	KindSubscription = "subscription"
	KindAPIKey       = "api_key"
)

// Schedule modes.
const (
	ModeReserve = "reserve" // only interactive requests may use the account
	ModeExclude = "exclude" // nobody may use the account
)

// defaultPriority sorts accounts without a priority after every numbered one.
const defaultPriority = 1 << 20

var accountNameRe = regexp.MustCompile(`^[a-z0-9][a-z0-9_-]{0,31}$`)

// credentialKeyParts: a YAML key containing one of these is refused outright,
// so nobody pastes a secret into this file by mistake.
var credentialKeyParts = []string{"token", "secret", "password", "credential", "api_key_value"}

// Config is accounts.yaml (ADR-0005 §5). It holds no secrets. Build it with
// ParseConfig or LoadConfig: they validate and resolve the derived fields the
// engine relies on.
type Config struct {
	Pool     Pool      `yaml:"pool"`
	Policy   Policy    `yaml:"policy"`
	Accounts []Account `yaml:"accounts"`
	Projects []Project `yaml:"projects"`

	loc         *time.Location
	strategies  []Strategy
	byName      map[string]*Account
	defaultName string
}

// Pool switches multi-account pooling on. It is off by default (provider
// terms, ADR-0004): only the single default account is then ever used.
type Pool struct {
	Enabled bool `yaml:"enabled"`
}

// Policy is the global policy.
type Policy struct {
	// Default is the only account used while the pool is disabled. Empty: the
	// lowest priority, then name.
	Default  string   `yaml:"default"`
	Strategy []string `yaml:"strategy"`
	// Threshold and HardThreshold are percentages per window name.
	Threshold     map[string]float64 `yaml:"threshold"`
	HardThreshold map[string]float64 `yaml:"hard_threshold"`
	ExpiryWarning time.Duration      `yaml:"expiry_warning"`
	Concurrency   int                `yaml:"concurrency"`
	AllowPaid     bool               `yaml:"allow_paid"`
	Cooldown      time.Duration      `yaml:"cooldown"`
	// Hysteresis is in percentage points.
	Hysteresis      float64            `yaml:"hysteresis"`
	Tolerance       Tolerance          `yaml:"tolerance"`
	BestWeights     map[string]float64 `yaml:"best_weights"`
	UsageStaleAfter time.Duration      `yaml:"usage_stale_after"`
	Timezone        string             `yaml:"timezone"`
}

// Tolerance decides when two accounts are "equal" for a chained strategy:
// within Pct points (percent-based strategies) or Time (time-based ones).
type Tolerance struct {
	Pct  float64       `yaml:"pct"`
	Time time.Duration `yaml:"time"`
}

// Budget is a money cap for an account (API keys).
type Budget struct {
	DayUSD   float64 `yaml:"day_usd"`
	MonthUSD float64 `yaml:"month_usd"`
}

// Schedule is a time window in which an account is reserved or excluded.
type Schedule struct {
	Days []string `yaml:"days"` // mon..sun; empty = every day
	From string   `yaml:"from"` // "09:00"
	To   string   `yaml:"to"`   // "18:00"; a To <= From crosses midnight
	Mode string   `yaml:"mode"` // reserve | exclude

	days     [7]bool // indexed by time.Weekday
	from, to int     // minutes since midnight; to may be 1440
}

// Account is one entry of accounts. Credentials are not here: they live in the
// credential store (OpenBao).
type Account struct {
	Name     string   `yaml:"name"`
	Kind     string   `yaml:"kind"`
	Priority *int     `yaml:"priority"`
	Tags     []string `yaml:"tags"`
	// Threshold and HardThreshold override the policy per window.
	Threshold     map[string]float64 `yaml:"threshold"`
	HardThreshold map[string]float64 `yaml:"hard_threshold"`
	// Reserve is headroom kept for interactive use: "10%" or 10.
	Reserve     string     `yaml:"reserve"`
	ExpiresAt   string     `yaml:"expires_at"` // date (policy timezone, start of day) or RFC3339
	Concurrency int        `yaml:"concurrency"`
	Budget      Budget     `yaml:"budget"`
	Schedule    []Schedule `yaml:"schedule"`
	// Refresh lets swaposd refresh the OAuth token of this account while it is
	// idle (ADR-0013). Default true; set false when the same login is used
	// outside SwapOS. Not allowed to be true on api_key accounts.
	Refresh *bool `yaml:"refresh"`

	prio       int
	reservePct float64
	expires    time.Time
}

// RefreshEnabled reports whether swaposd may refresh the account's OAuth token
// (ADR-0013): subscription accounts unless `refresh: false`.
func (a *Account) RefreshEnabled() bool {
	if a.Kind == KindAPIKey {
		return false
	}
	return a.Refresh == nil || *a.Refresh
}

// Project pins or excludes accounts for projects whose absolute directory
// matches. The first matching entry wins.
type Project struct {
	Match   string   `yaml:"match"`
	Pin     []string `yaml:"pin"`
	Exclude []string `yaml:"exclude"`
}

// EffectivePriority returns the effective priority (lower first); accounts without one
// come after every numbered account.
func (a *Account) EffectivePriority() int { return a.prio }

// Expires is the resolved expires_at; zero if none.
func (a *Account) Expires() time.Time { return a.expires }

// ReservePct is the resolved reserve in percentage points.
func (a *Account) ReservePct() float64 { return a.reservePct }

// Account returns the configured account of that name.
func (c *Config) Account(name string) (*Account, bool) {
	a, ok := c.byName[name]
	return a, ok
}

// DefaultAccount is the account used while the pool is disabled.
func (c *Config) DefaultAccount() string { return c.defaultName }

// Strategies is the resolved strategy chain.
func (c *Config) Strategies() []Strategy { return append([]Strategy(nil), c.strategies...) }

func defaultConfig() Config {
	return Config{Policy: Policy{
		Strategy:        []string{"best"},
		Threshold:       map[string]float64{Window5h: 90, WindowWeekly: 95},
		HardThreshold:   map[string]float64{Window5h: 98, WindowWeekly: 99},
		ExpiryWarning:   24 * time.Hour,
		Concurrency:     3,
		Cooldown:        2 * time.Minute,
		Hysteresis:      5,
		Tolerance:       Tolerance{Pct: 2, Time: 5 * time.Minute},
		UsageStaleAfter: 15 * time.Minute,
		Timezone:        "UTC",
	}}
}

// LoadConfig reads and validates an accounts.yaml. A missing file is an error.
func LoadConfig(path string) (*Config, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("accounts config: %w", err)
	}
	cfg, err := ParseConfig(b)
	if err != nil {
		return nil, fmt.Errorf("accounts config %s: %w", path, err)
	}
	return cfg, nil
}

// ParseConfig parses and validates accounts.yaml content. Unknown keys are an
// error, and so is any key that looks like a credential. An empty document is
// the defaults (no accounts, pool disabled).
func ParseConfig(b []byte) (*Config, error) {
	var root yaml.Node
	if err := yaml.NewDecoder(bytes.NewReader(b)).Decode(&root); err != nil && !errors.Is(err, io.EOF) {
		return nil, fmt.Errorf("parse: %w", err)
	}
	if err := rejectCredentialKeys(&root); err != nil {
		return nil, err
	}
	cfg := defaultConfig()
	dec := yaml.NewDecoder(bytes.NewReader(b))
	dec.KnownFields(true)
	if err := dec.Decode(&cfg); err != nil && !errors.Is(err, io.EOF) {
		return nil, fmt.Errorf("parse: %w", err)
	}
	if len(cfg.Policy.BestWeights) == 0 {
		cfg.Policy.BestWeights = map[string]float64{Window5h: 0.5, WindowWeekly: 0.5}
	}
	if len(cfg.Policy.Strategy) == 0 {
		cfg.Policy.Strategy = []string{"best"}
	}
	if err := cfg.resolve(); err != nil {
		return nil, err
	}
	return &cfg, nil
}

func rejectCredentialKeys(n *yaml.Node) error {
	if n == nil {
		return nil
	}
	if n.Kind == yaml.MappingNode {
		for i := 0; i+1 < len(n.Content); i += 2 {
			k := n.Content[i]
			lk := strings.ToLower(k.Value)
			for _, p := range credentialKeyParts {
				if strings.Contains(lk, p) {
					return fmt.Errorf("line %d: key %q looks like a credential: credentials belong in the credential store, never in accounts.yaml", k.Line, k.Value)
				}
			}
			if err := rejectCredentialKeys(n.Content[i+1]); err != nil {
				return err
			}
		}
		return nil
	}
	for _, c := range n.Content {
		if err := rejectCredentialKeys(c); err != nil {
			return err
		}
	}
	return nil
}

// resolve validates the configuration and fills the derived fields.
func (c *Config) resolve() error {
	var errs []error
	bad := func(field, format string, a ...any) {
		errs = append(errs, fmt.Errorf("%s: %s", field, fmt.Sprintf(format, a...)))
	}
	p := &c.Policy

	// timezone
	if p.Timezone == "" {
		p.Timezone = "UTC"
	}
	loc, err := time.LoadLocation(p.Timezone)
	if err != nil {
		bad("policy.timezone", "unknown IANA time zone %q", p.Timezone)
		loc = time.UTC
	}
	c.loc = loc

	// strategies
	c.strategies = nil
	for i, s := range p.Strategy {
		st, err := ParseStrategy(s)
		if err != nil {
			bad(fmt.Sprintf("policy.strategy[%d]", i), "%v", err)
			continue
		}
		c.strategies = append(c.strategies, st)
	}

	checkPct := func(field string, m map[string]float64) {
		for _, w := range sortedKeys(m) {
			if !validWindow(w) {
				bad(field+"."+w, "unknown window (want 5h, weekly or weekly:opus|sonnet|haiku|fable)")
			} else if v := m[w]; !(v > 0 && v <= 100) {
				bad(field+"."+w, "%v is not a percentage in (0,100]", v)
			}
		}
	}
	checkPct("policy.threshold", p.Threshold)
	checkPct("policy.hard_threshold", p.HardThreshold)
	if p.ExpiryWarning < 0 {
		bad("policy.expiry_warning", "must not be negative")
	}
	if p.Concurrency < 1 {
		bad("policy.concurrency", "must be at least 1")
	}
	if p.Cooldown < 0 {
		bad("policy.cooldown", "must not be negative")
	}
	if !(p.Hysteresis >= 0 && p.Hysteresis <= 100) {
		bad("policy.hysteresis", "%v is not a number of points in [0,100]", p.Hysteresis)
	}
	if !(p.Tolerance.Pct >= 0) {
		bad("policy.tolerance.pct", "must not be negative")
	}
	if p.Tolerance.Time < 0 {
		bad("policy.tolerance.time", "must not be negative")
	}
	if p.UsageStaleAfter < 0 {
		bad("policy.usage_stale_after", "must not be negative")
	}
	var wsum float64
	for _, w := range sortedKeys(p.BestWeights) {
		v := p.BestWeights[w]
		switch {
		case !validWindow(w):
			bad("policy.best_weights."+w, "unknown window")
		case !(v >= 0):
			bad("policy.best_weights."+w, "%v is not a non-negative weight", v)
		default:
			wsum += v
		}
	}
	if wsum <= 0 {
		bad("policy.best_weights", "needs at least one positive weight")
	}

	// accounts
	c.byName = make(map[string]*Account, len(c.Accounts))
	for i := range c.Accounts {
		a := &c.Accounts[i]
		f := fmt.Sprintf("accounts[%d]", i)
		switch {
		case !accountNameRe.MatchString(a.Name):
			bad(f+".name", "%q must match %s", a.Name, accountNameRe)
		case c.byName[a.Name] != nil:
			bad(f+".name", "duplicate account name %q", a.Name)
		default:
			c.byName[a.Name] = a
		}
		switch a.Kind {
		case "":
			a.Kind = KindSubscription
		case KindSubscription, KindAPIKey:
		default:
			bad(f+".kind", "%q is not subscription or api_key", a.Kind)
		}
		a.prio = defaultPriority
		if a.Priority != nil {
			if *a.Priority < 0 {
				bad(f+".priority", "must not be negative")
			}
			a.prio = *a.Priority
		}
		for j, t := range a.Tags {
			if strings.TrimSpace(t) == "" {
				bad(fmt.Sprintf("%s.tags[%d]", f, j), "empty tag")
			}
		}
		checkPct(f+".threshold", a.Threshold)
		checkPct(f+".hard_threshold", a.HardThreshold)
		a.reservePct = 0
		if a.Reserve != "" {
			v, err := parsePercent(a.Reserve)
			if err != nil {
				bad(f+".reserve", "%v", err)
			}
			a.reservePct = v
		}
		a.expires = time.Time{}
		if a.ExpiresAt != "" {
			t, err := parseExpiry(a.ExpiresAt, loc)
			if err != nil {
				bad(f+".expires_at", "%v", err)
			}
			a.expires = t
		}
		if a.Concurrency < 0 {
			bad(f+".concurrency", "must not be negative")
		}
		if !(a.Budget.DayUSD >= 0) || !(a.Budget.MonthUSD >= 0) {
			bad(f+".budget", "amounts must not be negative")
		}
		if a.Kind == KindAPIKey && a.Refresh != nil && *a.Refresh {
			bad(f+".refresh", "api_key accounts have no OAuth login to refresh")
		}
		if a.Kind == KindAPIKey && a.Budget.DayUSD <= 0 && a.Budget.MonthUSD <= 0 {
			bad(f+".budget", "api_key accounts need a budget (day_usd or month_usd)")
		}
		for j := range a.Schedule {
			if err := a.Schedule[j].resolve(); err != nil {
				bad(fmt.Sprintf("%s.schedule[%d]", f, j), "%v", err)
			}
		}
	}

	// the global hard threshold must not be below the global soft one
	// (per-account overrides raise the hard level instead, see hard)
	c.checkLevels("policy", bad)

	// default account, projects
	c.defaultName = ""
	if p.Default != "" {
		if c.byName[p.Default] == nil {
			bad("policy.default", "unknown account %q", p.Default)
		}
		c.defaultName = p.Default
	} else {
		best := (*Account)(nil)
		for i := range c.Accounts {
			a := &c.Accounts[i]
			if c.byName[a.Name] != a {
				continue
			}
			if best == nil || a.prio < best.prio || (a.prio == best.prio && a.Name < best.Name) {
				best = a
			}
		}
		if best != nil {
			c.defaultName = best.Name
		}
	}
	for i, pr := range c.Projects {
		f := fmt.Sprintf("projects[%d]", i)
		if pr.Match == "" {
			bad(f+".match", "must not be empty")
		} else if _, err := path.Match(strings.TrimSuffix(pr.Match, "/*"), ""); err != nil {
			bad(f+".match", "bad glob %q: %v", pr.Match, err)
		}
		if len(pr.Pin) == 0 && len(pr.Exclude) == 0 {
			bad(f, "needs pin or exclude")
		}
		for _, n := range pr.Pin {
			if c.byName[n] == nil {
				bad(f+".pin", "unknown account %q", n)
			}
			if containsString(pr.Exclude, n) {
				bad(f, "account %q is both pinned and excluded", n)
			}
		}
		for _, n := range pr.Exclude {
			if c.byName[n] == nil {
				bad(f+".exclude", "unknown account %q", n)
			}
		}
	}
	return errors.Join(errs...)
}

// checkLevels reports a global soft threshold above its hard threshold.
func (c *Config) checkLevels(field string, bad func(field, format string, a ...any)) {
	for _, w := range sortedKeys(c.Policy.Threshold) {
		if !validWindow(w) {
			continue
		}
		if s, h := c.soft(nil, w), c.level(nil, w, true); s > h {
			bad(field+".threshold."+w, "%v is above hard_threshold %v", s, h)
		}
	}
}

// soft and hard return the effective threshold of a window for an account
// (nil = policy only). Lookup order: the window itself (account, then policy),
// then, for a per-model window, plain "weekly" (account, then policy).
func (c *Config) soft(a *Account, w string) float64 { return c.level(a, w, false) }

// hard is never below the soft level: a per-account threshold override above
// the global hard threshold (the ADR example does this: main 5h 99 over hard
// 98) raises the hard level to it.
func (c *Config) hard(a *Account, w string) float64 {
	return max(c.level(a, w, true), c.level(a, w, false))
}

func (c *Config) level(a *Account, w string, hard bool) float64 {
	var am, pm map[string]float64
	if hard {
		pm = c.Policy.HardThreshold
		if a != nil {
			am = a.HardThreshold
		}
	} else {
		pm = c.Policy.Threshold
		if a != nil {
			am = a.Threshold
		}
	}
	keys := []string{w}
	if isModelWindow(w) {
		keys = append(keys, WindowWeekly)
	}
	for _, k := range keys {
		if v, ok := am[k]; ok {
			return v
		}
		if v, ok := pm[k]; ok {
			return v
		}
	}
	return 100
}

func parsePercent(s string) (float64, error) {
	t := strings.TrimSpace(strings.TrimSuffix(strings.TrimSpace(s), "%"))
	v, err := strconv.ParseFloat(t, 64)
	if err != nil || !(v >= 0 && v <= 100) {
		return 0, fmt.Errorf("%q is not a percentage between 0 and 100 (write 10%% or 10)", s)
	}
	return v, nil
}

func parseExpiry(s string, loc *time.Location) (time.Time, error) {
	s = strings.TrimSpace(s)
	if t, err := time.Parse(time.RFC3339, s); err == nil {
		return t, nil
	}
	if t, err := time.ParseInLocation("2006-01-02", s, loc); err == nil {
		return t, nil
	}
	return time.Time{}, fmt.Errorf("%q is neither a date (2026-12-18) nor an RFC3339 time", s)
}

var dayNames = map[string]time.Weekday{
	"sun": time.Sunday, "mon": time.Monday, "tue": time.Tuesday, "wed": time.Wednesday,
	"thu": time.Thursday, "fri": time.Friday, "sat": time.Saturday,
}

func parseClock(s string) (int, error) {
	if s == "24:00" {
		return 24 * 60, nil
	}
	t, err := time.Parse("15:04", s)
	if err != nil {
		return 0, fmt.Errorf("%q is not a time of day like 09:00", s)
	}
	return t.Hour()*60 + t.Minute(), nil
}

func (s *Schedule) resolve() error {
	switch s.Mode {
	case ModeReserve, ModeExclude:
	default:
		return fmt.Errorf("mode %q is not reserve or exclude", s.Mode)
	}
	var err error
	if s.from, err = parseClock(s.From); err != nil {
		return fmt.Errorf("from: %v", err)
	}
	if s.to, err = parseClock(s.To); err != nil {
		return fmt.Errorf("to: %v", err)
	}
	if s.from == s.to {
		return errors.New("from and to are equal (empty window)")
	}
	if s.from == 24*60 {
		return errors.New("from must be before 24:00")
	}
	s.days = [7]bool{}
	if len(s.Days) == 0 {
		for i := range s.days {
			s.days[i] = true
		}
	}
	for _, d := range s.Days {
		ld := strings.ToLower(d)
		wd, ok := dayNames[ld[:min(3, len(ld))]]
		if !ok || len(ld) < 3 {
			return fmt.Errorf("day %q is not mon..sun", d)
		}
		s.days[wd] = true
	}
	return nil
}

// activeAt reports whether now is inside the window, and when the window that
// contains now ends. The window of a listed day starts on that day; one that
// crosses midnight runs into the next day.
func (s *Schedule) activeAt(now time.Time, loc *time.Location) (bool, time.Time) {
	n := now.In(loc)
	for back := 0; back <= 1; back++ {
		day := n.AddDate(0, 0, -back)
		if !s.days[day.Weekday()] {
			continue
		}
		y, m, d := day.Date()
		start := time.Date(y, m, d, 0, s.from, 0, 0, loc)
		endDay := d
		if s.to <= s.from {
			endDay = d + 1
		}
		end := time.Date(y, m, endDay, 0, s.to, 0, 0, loc)
		if !n.Before(start) && n.Before(end) {
			return true, end
		}
	}
	return false, time.Time{}
}

// projectFor is the first project entry matching dir, or nil.
func (c *Config) projectFor(dir string) *Project {
	if dir == "" {
		return nil
	}
	dir = path.Clean(dir)
	for i := range c.Projects {
		if matchProject(c.Projects[i].Match, dir) {
			return &c.Projects[i]
		}
	}
	return nil
}

// matchProject: path.Match semantics against the absolute directory. A
// trailing "/*" matches the directory itself and everything below. A pattern
// that is not absolute (like the ADR example "firmware/*") matches the trailing
// path segments of the directory.
func matchProject(pattern, dir string) bool {
	if base, ok := strings.CutSuffix(pattern, "/*"); ok {
		for d := dir; ; d = path.Dir(d) {
			if matchPath(base, d) {
				return true
			}
			if d == "/" || d == "." {
				return false
			}
		}
	}
	return matchPath(pattern, dir)
}

func matchPath(pattern, dir string) bool {
	if path.IsAbs(pattern) {
		ok, _ := path.Match(pattern, dir)
		return ok
	}
	segs := strings.Split(strings.Trim(dir, "/"), "/")
	for i := range segs {
		if ok, _ := path.Match(pattern, strings.Join(segs[i:], "/")); ok {
			return true
		}
	}
	return false
}

func containsString(l []string, s string) bool {
	for _, x := range l {
		if x == s {
			return true
		}
	}
	return false
}

// sortedKeys returns the keys of a map in a fixed order: "5h", "weekly", then
// the rest alphabetically. Never range over a map directly in the engine.
func sortedKeys[V any](m map[string]V) []string {
	ks := make([]string, 0, len(m))
	for k := range m {
		ks = append(ks, k)
	}
	sort.Slice(ks, func(i, j int) bool {
		ri, rj := windowRank(ks[i]), windowRank(ks[j])
		if ri != rj {
			return ri < rj
		}
		return ks[i] < ks[j]
	})
	return ks
}

func windowRank(w string) int {
	switch w {
	case Window5h:
		return 0
	case WindowWeekly:
		return 1
	}
	return 2
}
