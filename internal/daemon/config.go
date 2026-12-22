// Package daemon wires swaposd: configuration, the job store, the supervisor,
// the Claude Code runtime and the control API.
package daemon

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"go.yaml.in/yaml/v3"

	"github.com/swapos-dev/swapos/internal/api"
	"github.com/swapos-dev/swapos/internal/notify"
	"github.com/swapos-dev/swapos/internal/policy"
)

// DefaultConfigPath is read when --config is not given. It may be missing.
const DefaultConfigPath = "/etc/swapos/swaposd.yaml"

// DefaultCgroupRoot is used for per-job cgroups when cgroup_root is empty and
// this directory exists and is writable.
const DefaultCgroupRoot = "/sys/fs/cgroup/swapos"

// CgroupOff as cgroup_root disables per-job cgroups explicitly (no auto-detection).
const CgroupOff = "none"

// Account is the single static account jobs run under until the account pool
// (SWAPOS-18) exists.
type Account struct {
	Name      string `yaml:"name"`
	ConfigDir string `yaml:"config_dir"` // CLAUDE_CONFIG_DIR of the account
}

// Defaults of the account pool paths (docs/swaposd.md).
const (
	DefaultAccountsFile   = "/etc/swapos/accounts.yaml"
	DefaultCredentialsDir = "/var/lib/swapos/accounts"
	DefaultAccountsRunDir = "/run/swapos/accounts"
	// DefaultHeaderProbeModel is the cheap model of the opt-in header probe.
	DefaultHeaderProbeModel = "claude-haiku-5-5"
)

// Usage selects where account usage comes from (ADR-0012). Limit events from
// job transcripts are always on. It belongs here, not in accounts.yaml: it is
// about this daemon's requests, not about the policy.
type Usage struct {
	// Endpoint polls the OAuth usage endpoint with each account's token.
	Endpoint bool `yaml:"endpoint"`
	// HeaderProbe sends one 1-token request per poll to read the rate-limit
	// headers; it spends quota, so it is off by default.
	HeaderProbe      bool   `yaml:"header_probe"`
	HeaderProbeModel string `yaml:"header_probe_model"`
}

// Ledger configures the task ledger.
type Ledger struct {
	// Retention is how long the ledger of a finished job is kept after its last
	// update (a Go duration, e.g. "720h"); 0 = DefaultLedgerRetention.
	Retention time.Duration `yaml:"retention"`
}

func (c *Config) ledgerRetention() time.Duration {
	if c.Ledger.Retention > 0 {
		return c.Ledger.Retention
	}
	return DefaultLedgerRetention
}

// Notify configures how idle parent jobs are woken (docs/swaposd.md,
// "Notifier").
type Notify struct {
	// WakeDebounce is how long after a child's final event (or the parent's own
	// finish, if later) the parent is woken, so several children give one wake.
	WakeDebounce time.Duration `yaml:"wake_debounce"`
	// MaxWakes caps how often one job is ever woken; 0 = never.
	MaxWakes int `yaml:"max_wakes"`
}

// MCP selects the MCP servers SwapOS registers in every job (ADR-0015).
type MCP struct {
	// JobTools registers `swapos mcp`, the job tools, in every agent job. Unset
	// means on, but gives way to a managed MCP configuration; an explicit true
	// does not (the daemon then refuses to start).
	JobTools *bool `yaml:"job_tools"`
}

// jobToolsOn is mcp.job_tools with its default.
func (c *Config) jobToolsOn() bool { return c.MCP.JobTools == nil || *c.MCP.JobTools }

// Hooks selects the SwapOS hooks installed into every job's Claude Code run.
type Hooks struct {
	Policy   bool `yaml:"policy"`   // PreToolUse policy gate
	Outstore bool `yaml:"outstore"` // PostToolUse output sandbox
	Ctxguard bool `yaml:"ctxguard"` // PostToolUse context guard
	// Notify delivers child job events to a running parent: on UserPromptSubmit,
	// and on PostToolUse when that hook is installed (outstore and ctxguard).
	Notify bool `yaml:"notify"`
	// Delivery is how the hooks reach Claude Code: DeliveryFlag (`claude
	// --settings`, the default) or DeliveryManaged (a root-owned managed
	// settings file, ADR-0010).
	Delivery string `yaml:"delivery"`
}

// Hook delivery modes (ADR-0010).
const (
	DeliveryFlag    = "flag"
	DeliveryManaged = "managed"
)

// DefaultManagedSettings is where Claude Code reads managed settings on Linux.
const DefaultManagedSettings = "/etc/claude-code/managed-settings.json"

// Config is the swaposd configuration file. It holds no secrets.
type Config struct {
	StateDir     string        `yaml:"state_dir"`
	Socket       string        `yaml:"socket"`
	Tick         time.Duration `yaml:"tick"`
	ClaudeBinary string        `yaml:"claude_binary"`
	SwaposBinary string        `yaml:"swapos_binary"`
	SessionStore string        `yaml:"session_store"`
	LogsDir      string        `yaml:"logs_dir"`
	CgroupRoot   string        `yaml:"cgroup_root"` // "" = auto, "none" = disabled
	Account      Account       `yaml:"account"`

	// AccountsFile is accounts.yaml (docs/accounts.md). When it exists the
	// daemon runs the account pool and `account:` must be empty; when it does
	// not, the static `account:` is used.
	AccountsFile string `yaml:"accounts_file"`
	// CredentialsDir is the credential store (creds.FileSource).
	CredentialsDir string `yaml:"credentials_dir"`
	// AccountsRunDir holds the materialised CLAUDE_CONFIG_DIR of every account.
	AccountsRunDir string `yaml:"accounts_run_dir"`
	// RequireTmpfs refuses a run dir that is not on tmpfs.
	RequireTmpfs bool  `yaml:"require_tmpfs"`
	Usage        Usage `yaml:"usage"`

	// JobUser is the unprivileged user (name or numeric uid) agent processes run
	// as (ADR-0014 §1). Empty = jobs share the daemon's uid. Requires a root daemon.
	JobUser string `yaml:"job_user"`
	// JobHomeRoot and JobStateDir hold the per-job HOME and SWAPOS_STATE_DIR
	// (<dir>/<job-id>, 0700, owned by the job user), created at job start and
	// removed once the job is finished. Only used when JobUser is set.
	JobHomeRoot string `yaml:"job_home_root"`
	JobStateDir string `yaml:"job_state_dir"`
	// JobHomeRegistry is the directory where the daemon records every job's HOME for
	// the policy hook (policy.JobHomeDir). Not configurable: the hook looks in that
	// one place. A field so tests can use a temporary directory.
	JobHomeRegistry string `yaml:"-"`
	// JobSocket is the socket jobs talk to (ADR-0014 §6): a small route set, the
	// caller identified by its cgroup. It is SWAPOS_SOCKET in every job. Empty
	// means the default (EffectiveJobSocket).
	JobSocket string `yaml:"job_socket"`

	// ManagedSettings is the managed settings file checked when
	// hooks.delivery is "managed".
	ManagedSettings string `yaml:"managed_settings"`

	// Supervisor timers; zero means the supervisor default (ADR-0006).
	StallAfter   time.Duration `yaml:"stall_after"`
	ToolTimeout  time.Duration `yaml:"tool_timeout"`
	MaxRuntime   time.Duration `yaml:"max_runtime"`
	ResetMargin  time.Duration `yaml:"reset_margin"`
	ContextSoft  float64       `yaml:"context_soft"`
	ContextHard  float64       `yaml:"context_hard"`
	HandoffGrace time.Duration `yaml:"handoff_grace"`

	// MaxReconcileRestarts caps daemon-restart restarts without progress; 0 = 5.
	MaxReconcileRestarts int `yaml:"max_reconcile_restarts"`

	ContextWindows map[string]int64 `yaml:"context_windows"`
	Hooks          Hooks            `yaml:"hooks"`
	Ledger         Ledger           `yaml:"ledger"`
	Notify         Notify           `yaml:"notify"`
	MCP            MCP              `yaml:"mcp"`
}

var (
	nameRe = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,63}$`)
	// safeCmdRe is what a swapos_binary may consist of: it is placed unquoted in
	// a hook command string that Claude Code runs through a shell.
	// No "=" (NAME=value would be a shell env assignment) and no leading "-".
	safeCmdRe = regexp.MustCompile(`^[A-Za-z0-9_./+@:,][A-Za-z0-9_./+@:,-]*$`)
)

// Defaults returns the configuration with every default that does not depend on
// the host filled in. Host-dependent defaults are applied by Load.
func Defaults() Config {
	return Config{
		Tick:            30 * time.Second,
		ClaudeBinary:    "claude",
		Hooks:           Hooks{Policy: true, Outstore: true, Ctxguard: true, Notify: true, Delivery: DeliveryFlag},
		Notify:          Notify{WakeDebounce: notify.DefaultWakeDebounce, MaxWakes: notify.DefaultMaxWakes},
		ManagedSettings: DefaultManagedSettings,
		AccountsFile:    DefaultAccountsFile,
		CredentialsDir:  DefaultCredentialsDir,
		AccountsRunDir:  DefaultAccountsRunDir,
		JobHomeRoot:     DefaultJobHomeRoot,
		JobStateDir:     DefaultJobStateDir,
		Usage:           Usage{Endpoint: true, HeaderProbeModel: DefaultHeaderProbeModel},
	}
}

// Load reads the configuration. A missing file is fine when explicit is false
// (every value is then a default); a missing explicit file, unknown keys or an
// invalid value are errors.
func Load(path string, explicit bool) (*Config, error) {
	cfg := Defaults()
	b, err := os.ReadFile(path)
	switch {
	case errors.Is(err, fs.ErrNotExist) && !explicit:
		// all defaults
	case err != nil:
		return nil, fmt.Errorf("config: %w", err)
	default:
		dec := yaml.NewDecoder(bytes.NewReader(b))
		dec.KnownFields(true)
		if err := dec.Decode(&cfg); err != nil && !errors.Is(err, io.EOF) {
			return nil, fmt.Errorf("config %s: %w", path, err)
		}
	}
	if err := cfg.resolve(); err != nil {
		return nil, err
	}
	if err := cfg.Validate(); err != nil {
		return nil, err
	}
	return &cfg, nil
}

// resolve fills the host-dependent defaults.
func (c *Config) resolve() error {
	if c.StateDir == "" {
		d, err := defaultStateDir()
		if err != nil {
			return err
		}
		c.StateDir = d
	}
	if c.Socket == "" {
		c.Socket = api.DefaultSocket()
	}
	if c.JobSocket == "" {
		c.JobSocket = c.EffectiveJobSocket()
	}
	if c.SwaposBinary == "" {
		c.SwaposBinary = defaultSwaposBinary()
	}
	if c.SessionStore == "" {
		c.SessionStore = filepath.Join(c.StateDir, "sessions")
	}
	if c.LogsDir == "" {
		c.LogsDir = filepath.Join(c.StateDir, "logs")
	}
	if c.JobHomeRegistry == "" {
		c.JobHomeRegistry = policy.JobHomeDir
	}
	// A trailing slash or a "." must not change the HOME recorded for the policy
	// hook (it accepts only a clean path, SWAPOS-83 L3).
	for _, p := range []*string{&c.JobHomeRoot, &c.JobStateDir, &c.JobHomeRegistry} {
		if *p != "" {
			*p = filepath.Clean(*p)
		}
	}
	return nil
}

// DefaultJobSocket is the job socket of a root daemon with the default admin socket.
const DefaultJobSocket = "/run/swapos/job/job.sock"

// EffectiveJobSocket is job_socket, or its default: for root with the default
// admin socket /run/swapos/job/job.sock; otherwise `job/job.sock` in the
// directory of `socket`. A test, a second daemon or a non-root daemon so never
// touches /run/swapos, and the job socket always gets a directory of its own:
// the admin socket's directory often holds other files, which the job socket
// refuses (checkJobSocketDir).
func (c *Config) EffectiveJobSocket() string {
	switch {
	case c.JobSocket != "":
		return c.JobSocket
	case geteuid() == 0 && (c.Socket == "" || c.Socket == api.DefaultSocket()):
		return DefaultJobSocket
	}
	return filepath.Join(filepath.Dir(c.Socket), "job", "job.sock")
}

func defaultStateDir() (string, error) {
	if os.Getuid() == 0 {
		return "/var/lib/swapos", nil
	}
	if d := os.Getenv("XDG_STATE_HOME"); d != "" {
		return filepath.Join(d, "swapos"), nil
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return "", fmt.Errorf("config: no state_dir given and no home directory: %w", err)
	}
	return filepath.Join(home, ".local", "state", "swapos"), nil
}

// defaultSwaposBinary is the `swapos` next to this executable, else "swapos"
// resolved through PATH by the hook's shell.
func defaultSwaposBinary() string {
	if exe, err := os.Executable(); err == nil {
		p := filepath.Join(filepath.Dir(exe), "swapos")
		if fi, err := os.Stat(p); err == nil && fi.Mode().IsRegular() {
			return p
		}
	}
	return "swapos"
}

// Validate checks the (resolved) configuration.
func (c *Config) Validate() error {
	var errs []error
	bad := func(format string, a ...any) { errs = append(errs, fmt.Errorf("config: "+format, a...)) }

	for _, p := range []struct{ name, val string }{
		{"state_dir", c.StateDir}, {"socket", c.Socket}, {"session_store", c.SessionStore},
		{"logs_dir", c.LogsDir}, {"managed_settings", c.ManagedSettings}, {"cgroup_root", c.CgroupRoot}, {"account.config_dir", c.Account.ConfigDir},
		{"accounts_file", c.AccountsFile}, {"credentials_dir", c.CredentialsDir}, {"accounts_run_dir", c.AccountsRunDir},
		{"job_home_root", c.JobHomeRoot}, {"job_state_dir", c.JobStateDir}, {"job_socket", c.JobSocket},
	} {
		if p.val != "" && !filepath.IsAbs(p.val) && !(p.name == "cgroup_root" && p.val == CgroupOff) {
			bad("%s must be an absolute path, got %q", p.name, p.val)
		}
	}
	if c.Tick <= 0 {
		bad("tick must be a positive duration")
	}
	for _, d := range []struct {
		name string
		val  time.Duration
	}{
		{"stall_after", c.StallAfter}, {"tool_timeout", c.ToolTimeout}, {"max_runtime", c.MaxRuntime},
		{"reset_margin", c.ResetMargin}, {"handoff_grace", c.HandoffGrace},
		{"ledger.retention", c.Ledger.Retention},
		{"notify.wake_debounce", c.Notify.WakeDebounce},
	} {
		if d.val < 0 {
			bad("%s must not be negative", d.name)
		}
	}
	for _, f := range []struct {
		name string
		val  float64
	}{{"context_soft", c.ContextSoft}, {"context_hard", c.ContextHard}} {
		if f.val < 0 || f.val > 1 {
			bad("%s must be a fraction between 0 and 1", f.name)
		}
	}
	if c.ContextSoft > 0 && c.ContextHard > 0 && c.ContextHard < c.ContextSoft {
		bad("context_hard (%g) must not be below context_soft (%g)", c.ContextHard, c.ContextSoft)
	}
	if c.Notify.MaxWakes < 0 || c.Notify.MaxWakes > notify.MaxWakesLimit {
		bad("notify.max_wakes must be between 0 and %d", notify.MaxWakesLimit)
	}
	for m, w := range c.ContextWindows {
		if m == "" || w <= 0 {
			bad("context_windows[%q] must be a positive token count", m)
		}
	}
	if strings.TrimSpace(c.ClaudeBinary) == "" {
		bad("claude_binary must not be empty")
	}
	if !safeCmdRe.MatchString(c.SwaposBinary) {
		bad("swapos_binary %q must consist only of letters, digits and _ . / + @ : , - (no leading -, no =) (it is used in a shell command)", c.SwaposBinary)
	}
	if err := c.checkHooks(); err != nil {
		errs = append(errs, err)
	}
	if c.Hooks.Delivery != DeliveryFlag && c.Hooks.Delivery != DeliveryManaged {
		bad("hooks.delivery must be %q or %q, got %q", DeliveryFlag, DeliveryManaged, c.Hooks.Delivery)
	}
	if (c.Account.Name == "") != (c.Account.ConfigDir == "") {
		bad("account needs both name and config_dir, or neither")
	}
	if c.Account.Name != "" && !nameRe.MatchString(c.Account.Name) {
		bad("account.name %q must match [A-Za-z0-9][A-Za-z0-9._-]{0,63}", c.Account.Name)
	}
	if err := c.checkJobUser(); err != nil {
		errs = append(errs, err)
	}
	if js := c.EffectiveJobSocket(); c.Socket != "" && js != "" {
		switch {
		case filepath.Clean(js) == filepath.Clean(c.Socket):
			bad("job_socket and socket must be different files")
		case c.JobUser != "" && filepath.Dir(js) == filepath.Dir(c.Socket):
			bad("job_socket must not share a directory with socket when job_user is set: the job socket's directory is group-readable by the job user")
		}
	}
	if c.Usage.HeaderProbe && strings.TrimSpace(c.Usage.HeaderProbeModel) == "" {
		bad("usage.header_probe_model must not be empty when usage.header_probe is on")
	}
	return errors.Join(errs...)
}

// PoolMode reports whether the account pool runs: accounts_file exists. A
// static `account:` beside it is a config error naming both, so a half-migrated
// config is never started. A file that cannot be inspected is an error too.
func (c *Config) PoolMode() (bool, error) {
	if c.AccountsFile == "" {
		return false, nil
	}
	_, err := os.Stat(c.AccountsFile)
	switch {
	case errors.Is(err, fs.ErrNotExist):
		return false, nil
	case err != nil:
		return false, fmt.Errorf("config: accounts_file %s: %w", c.AccountsFile, err)
	}
	if c.Account.Name != "" || c.Account.ConfigDir != "" {
		return false, fmt.Errorf("config: both accounts_file (%s exists) and the static account block are set; "+
			"remove `account:` to use the pool, or move accounts_file away to keep the static account", c.AccountsFile)
	}
	return true, nil
}

// ResolveCgroupRoot returns the directory under which per-job cgroups are made,
// or "" when cgroups are disabled. An empty cgroup_root means auto: the default
// directory when it exists and is writable.
func (c *Config) ResolveCgroupRoot() string {
	if c.CgroupRoot == CgroupOff {
		return ""
	}
	if c.CgroupRoot != "" {
		return c.CgroupRoot
	}
	if fi, err := os.Stat(DefaultCgroupRoot); err == nil && fi.IsDir() && writable(DefaultCgroupRoot) {
		return DefaultCgroupRoot
	}
	return ""
}

// Effective renders the configuration as YAML for --check-config.
func (c *Config) Effective() ([]byte, error) {
	shown := *c
	on := c.jobToolsOn()
	shown.MCP.JobTools = &on
	b, err := yaml.Marshal(&shown)
	if err != nil {
		return nil, err
	}
	root := c.ResolveCgroupRoot()
	if root == "" {
		root = "(none: cgroups disabled)"
	}
	return append(b, []byte("# cgroup root in use: "+root+"\n")...), nil
}
