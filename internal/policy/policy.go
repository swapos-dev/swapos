// Package policy implements SwapOS policies (ARCHITECTURE §10): YAML rules that a
// PreToolUse hook evaluates to allow / ask / deny. Policies are guard rails that
// hold even if the model ignores a skill; the sandbox, not this package, is the
// security boundary (docs/policies.md).
//
// The package fails safe: any problem loading or evaluating policies is returned
// as an error, which the hook protocol (ADR-0009 §5) turns into `ask`.
package policy

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/user"
	"path"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"

	"go.yaml.in/yaml/v3"

	"github.com/swapos-dev/swapos/internal/hook"
)

// Decisions a rule can carry.
const (
	Allow = hook.DecisionAllow
	Ask   = hook.DecisionAsk
	Deny  = hook.DecisionDeny
)

// Matchers are ANDed together; each list is an OR.
type Matchers struct {
	Command      []string            `yaml:"command"`
	CommandRegex []string            `yaml:"command_regex"`
	Path         []string            `yaml:"path"`
	Field        map[string][]string `yaml:"field"`
}

// Rule is one policy rule as written in a policy file.
type Rule struct {
	ID          string   `yaml:"id"`
	Description string   `yaml:"description"`
	Tools       []string `yaml:"tools"`
	Match       Matchers `yaml:"match"`
	Decision    string   `yaml:"decision"`
	Reason      string   `yaml:"reason"`
	Overridable bool     `yaml:"overridable"`

	// Source is the file the rule came from; Layer names its layer.
	Source string `yaml:"-"`
	Layer  string `yaml:"-"`
	layer  int

	tools   []*regexp.Regexp
	cmd     []*regexp.Regexp
	cmdRe   []*regexp.Regexp
	paths   []*regexp.Regexp
	fields  map[string][]*regexp.Regexp
	hasCmd  bool
	hasPath bool
}

type file struct {
	Version int     `yaml:"version"`
	Rules   []*Rule `yaml:"rules"`
}

// Set is the effective rule list after merging all layers.
type Set struct {
	Rules []*Rule
}

// systemDir is the system policy directory; a variable so tests can point elsewhere.
var systemDir = "/etc/swapos/policies.d"

type layerDir struct {
	dir   string
	layer string
	// untrusted layers are writable by whoever runs the agent (a repository, a
	// job's HOME): they may only add restrictions (no allow, no overrides).
	untrusted bool
	// mustBeRootOwned: the directory and its files must be owned by trustedUID
	// and not writable by anyone else (job mode system layer, ADR-0014 §4).
	mustBeRootOwned bool
}

// EnvJobID is set by swaposd in the environment of every agent process tree it
// starts as a job (ADR-0014 §3). Its presence is what puts a hook in job mode.
const EnvJobID = "SWAPOS_JOB_ID"

// JobUIDsFile lists the uids jobs run as, one decimal uid per line, `#` comments.
// The image or installer writes it for `job_user`. A variable so tests can point
// elsewhere; production code never changes it.
var JobUIDsFile = "/etc/swapos/job-uids"

// JobMode reports whether the process runs as a job: $SWAPOS_JOB_ID is set, OR
// the effective uid is listed in the root-owned marker file JobUIDsFile.
//
// The env var alone is not enough: a job can set environment for its hooks
// through a project .claude/settings.json "env" key and blank it. The marker
// cannot be edited by the job; it counts only if it is root-owned, not a
// symlink, not writable by group or others, with trusted ancestors (same check
// as the system policy dir). An untrusted or missing marker is ignored and the
// env rule applies. A "euid differs from the state dir owner" test does not work:
// the job's state dir is owned by the job uid.
//
// Fail closed: if the marker cannot be trusted (missing, wrong owner or mode, a
// symlink, unreadable) but its directory (/etc/swapos) exists, a non-root euid is
// treated as a job, so breaking the marker cannot switch the gate off. A trusted
// marker that does not list the uid, or euid 0, is not job mode. A machine
// without /etc/swapos (the non-root dev harness) keeps today's behaviour.
func JobMode() bool {
	if os.Getenv(EnvJobID) != "" {
		return true
	}
	uid := geteuid()
	listed, trusted := markerState(JobUIDsFile, uid)
	if trusted {
		return listed
	}
	if uid == 0 {
		return false
	}
	fi, err := os.Stat(filepath.Dir(JobUIDsFile))
	return err == nil && fi.IsDir()
}

// geteuid is replaceable in tests.
var geteuid = os.Geteuid

// trustedUID is the uid that must own the job-mode policy directory. A variable
// so tests can use their own uid.
var trustedUID uint32 = 0

// searchDirs returns the policy directories in merge order. SWAPOS_POLICY_PATH
// (colon-separated) replaces the whole search path, except in job mode, where it
// is ignored: the system layer is read only from a root-owned directory and the
// user (HOME/XDG) and project layers are untrusted, restrictions only.
//
// The project layer is <cwd>/.swapos/policies.d. Because an agent can `cd` into a
// sub-directory and the hook's cwd follows it, every ancestor of cwd is searched
// too (outermost first), plus $CLAUDE_PROJECT_DIR; otherwise project gates would
// silently vanish after a `cd`.
func searchDirs(cwd string) []layerDir {
	job := JobMode()
	if v := os.Getenv("SWAPOS_POLICY_PATH"); v != "" && !job {
		var out []layerDir
		for _, d := range strings.Split(v, ":") {
			if d != "" {
				out = append(out, layerDir{dir: d, layer: "path"})
			}
		}
		return out
	}
	out := []layerDir{{dir: systemDir, layer: "system", mustBeRootOwned: job}}
	if x := os.Getenv("XDG_CONFIG_HOME"); x != "" {
		out = append(out, layerDir{dir: filepath.Join(x, "swapos", "policies.d"), layer: "user", untrusted: job})
	} else if h, err := os.UserHomeDir(); err == nil {
		out = append(out, layerDir{dir: filepath.Join(h, ".config", "swapos", "policies.d"), layer: "user", untrusted: job})
	}
	seen := map[string]bool{}
	var proj []string
	add := func(root string) {
		d := filepath.Join(root, ".swapos", "policies.d")
		if !seen[d] {
			seen[d] = true
			proj = append(proj, d)
		}
	}
	if cwd != "" {
		if abs, err := filepath.Abs(cwd); err == nil {
			var chain []string
			for d := abs; ; d = filepath.Dir(d) {
				chain = append(chain, d)
				if filepath.Dir(d) == d {
					break
				}
			}
			for i := len(chain) - 1; i >= 0; i-- { // outermost first
				add(chain[i])
			}
		}
	}
	if p := os.Getenv("CLAUDE_PROJECT_DIR"); p != "" {
		add(p)
	}
	for _, d := range proj {
		out = append(out, layerDir{dir: d, layer: "project", untrusted: true})
	}
	return out
}

// Load reads and merges every policy layer for a hook running in cwd. It returns
// all problems at once (joined); callers must treat a non-nil error as "policies
// could not be evaluated" and never as "no rules".
func Load(cwd string) (*Set, error) {
	var errs []error
	set := &Set{}
	byID := map[string]int{}
	for li, l := range searchDirs(cwd) {
		if l.mustBeRootOwned {
			if err := checkTrustedDir(l.dir); err != nil {
				errs = append(errs, err)
				continue
			}
		}
		files, err := listFiles(l.dir)
		if err != nil {
			errs = append(errs, err)
			continue
		}
		for _, f := range files {
			if l.mustBeRootOwned {
				if err := checkTrustedFile(f); err != nil {
					errs = append(errs, err)
					continue
				}
			}
			rules, err := parseFile(f)
			if err != nil {
				errs = append(errs, err)
				continue
			}
			for _, r := range rules {
				r.Source, r.Layer, r.layer = f, l.layer, li
				if l.untrusted && r.Decision == Allow {
					if l.layer == "project" {
						errs = append(errs, fmt.Errorf("%s: rule %q: project policies may not use decision allow (an untrusted repository could pre-approve tool calls); put allow rules in the user or system layer", f, r.ID))
					} else {
						errs = append(errs, fmt.Errorf("%s: rule %q: %s policies may not use decision allow while running as a job (the job can write them); put allow rules in the system layer %s", f, r.ID, l.layer, systemDir))
					}
					continue
				}
				if idx, dup := byID[r.ID]; dup {
					old := set.Rules[idx]
					switch {
					case l.untrusted:
						// "overridable" means a later system/user/path layer may override;
						// an untrusted layer (project, or a job's own HOME) never may.
						errs = append(errs, fmt.Errorf("%s: rule %q redefines a rule from %s; %s policies cannot override rules", f, r.ID, old.Source, l.layer))
					case old.layer == li:
						errs = append(errs, fmt.Errorf("%s: rule %q is already defined in %s", f, r.ID, old.Source))
					case !old.Overridable:
						errs = append(errs, fmt.Errorf("%s: rule %q redefines a rule from %s, which is not overridable", f, r.ID, old.Source))
					default:
						set.Rules[idx] = r
					}
					continue
				}
				byID[r.ID] = len(set.Rules)
				set.Rules = append(set.Rules, r)
			}
		}
	}
	return set, joinErrors(errs)
}

// joinErrors joins errors on one line so they fit a hook reason.
func joinErrors(errs []error) error {
	switch len(errs) {
	case 0:
		return nil
	case 1:
		return errs[0]
	}
	parts := make([]string, len(errs))
	for i, e := range errs {
		parts[i] = e.Error()
	}
	return errors.New(strings.Join(parts, "; "))
}

// maxFile bounds a policy file; larger files are an error.
const maxFile = 1 << 20

func listFiles(dir string) ([]string, error) {
	ents, err := os.ReadDir(dir)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return nil, nil
		}
		return nil, fmt.Errorf("policy dir %s: %w", dir, err)
	}
	var out []string
	for _, e := range ents {
		n := e.Name()
		ext := strings.ToLower(filepath.Ext(n))
		if (ext == ".yaml" || ext == ".yml") && !e.IsDir() {
			out = append(out, filepath.Join(dir, n))
		}
	}
	sort.Strings(out)
	return out, nil
}

func parseFile(path string) ([]*Rule, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, fmt.Errorf("policy file %s: %w", path, err)
	}
	defer f.Close()
	data, err := io.ReadAll(io.LimitReader(f, maxFile+1))
	if err != nil {
		return nil, fmt.Errorf("policy file %s: %w", path, err)
	}
	if len(data) > maxFile {
		return nil, fmt.Errorf("policy file %s: larger than 1 MiB", path)
	}
	return Parse(path, data)
}

// Parse decodes and validates one policy document. name is used in errors.
func Parse(name string, data []byte) ([]*Rule, error) {
	dec := yaml.NewDecoder(bytes.NewReader(data))
	dec.KnownFields(true)
	var doc file
	if err := dec.Decode(&doc); err != nil {
		if errors.Is(err, io.EOF) {
			return nil, nil // empty file: no rules
		}
		return nil, fmt.Errorf("policy file %s: %s", name, strings.Join(strings.Fields(err.Error()), " "))
	}
	var extra yaml.Node
	if err := dec.Decode(&extra); !errors.Is(err, io.EOF) {
		return nil, fmt.Errorf("policy file %s: more than one YAML document", name)
	}
	if doc.Version != 1 {
		return nil, fmt.Errorf("policy file %s: unsupported or missing version %d (want 1)", name, doc.Version)
	}
	seen := map[string]bool{}
	for i, r := range doc.Rules {
		if r == nil {
			return nil, fmt.Errorf("policy file %s: rule %d is empty", name, i+1)
		}
		if err := r.compile(); err != nil {
			return nil, fmt.Errorf("policy file %s: rule %q: %w", name, r.ID, err)
		}
		if seen[r.ID] {
			return nil, fmt.Errorf("policy file %s: rule %q is defined twice", name, r.ID)
		}
		seen[r.ID] = true
	}
	return doc.Rules, nil
}

var idRe = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]*$`)

func (r *Rule) compile() error {
	if !idRe.MatchString(r.ID) {
		return errors.New("id is required and may contain only letters, digits, '.', '_' and '-'")
	}
	switch r.Decision {
	case Allow, Ask, Deny:
	default:
		return fmt.Errorf("decision must be allow, ask or deny (got %q)", r.Decision)
	}
	if len(r.Tools) == 0 {
		return errors.New("tools is required")
	}
	var err error
	if r.tools, err = globs(r.Tools, false, "tools"); err != nil {
		return err
	}
	m := r.Match
	if m.Command != nil {
		if r.cmd, err = globs(collapseAll(m.Command), false, "match.command"); err != nil {
			return err
		}
		r.hasCmd = true
	}
	if m.CommandRegex != nil {
		if len(m.CommandRegex) == 0 {
			return errors.New("match.command_regex is empty")
		}
		for _, s := range m.CommandRegex {
			re, err := regexp.Compile(s)
			if err != nil {
				return fmt.Errorf("match.command_regex %q: %w", s, err)
			}
			r.cmdRe = append(r.cmdRe, re)
		}
		r.hasCmd = true
	}
	if m.Path != nil {
		if r.paths, err = globs(expandHomeAll(m.Path), true, "match.path"); err != nil {
			return err
		}
		r.hasPath = true
	}
	if m.Field != nil {
		if len(m.Field) == 0 {
			return errors.New("match.field is empty")
		}
		r.fields = map[string][]*regexp.Regexp{}
		for k, v := range m.Field {
			if k == "" {
				return errors.New("match.field has an empty key")
			}
			if r.fields[k], err = globs(v, false, "match.field."+k); err != nil {
				return err
			}
		}
	}
	return nil
}

func globs(list []string, pathMode bool, what string) ([]*regexp.Regexp, error) {
	if len(list) == 0 {
		return nil, fmt.Errorf("%s is empty", what)
	}
	out := make([]*regexp.Regexp, 0, len(list))
	for _, g := range list {
		if g == "" {
			return nil, fmt.Errorf("%s has an empty pattern", what)
		}
		re, err := compileGlob(g, pathMode)
		if err != nil {
			return nil, fmt.Errorf("%s %q: %w", what, g, err)
		}
		out = append(out, re)
	}
	return out, nil
}

func collapseAll(in []string) []string {
	out := make([]string, len(in))
	for i, s := range in {
		out[i] = strings.Join(strings.Fields(s), " ")
	}
	return out
}

func expandHomeAll(in []string) []string {
	out := make([]string, len(in))
	for i, s := range in {
		out[i] = expandHome(s)
	}
	return out
}

func expandHome(s string) string {
	if s == "~" || strings.HasPrefix(s, "~/") {
		if h := homeDir(); h != "" {
			return h + s[1:]
		}
	}
	return s
}

// lookupHome returns the passwd home of a uid; replaceable in tests.
var lookupHome = func(uid int) (string, error) {
	u, err := user.LookupId(strconv.Itoa(uid))
	if err != nil {
		return "", err
	}
	return u.HomeDir, nil
}

// JobHomeDir is where swaposd records the HOME of every job it starts, one file
// <JobHomeDir>/<job-id> holding the path (ADR-0014 §4). The directory and the files
// are root-owned and closed to the job user. A variable so tests can point
// elsewhere; production code never changes it.
var JobHomeDir = "/run/swapos/job-home"

// procCgroupFile is the process's own cgroup membership; a variable for tests.
var procCgroupFile = "/proc/self/cgroup"

var jobIDRe = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]*$`)

// jobIDFromCgroup returns the job id of the process's cgroup: the last element of
// the cgroup v2 path (<cgroup_root>/<job-id>). A job cannot leave or rename its
// cgroup (ADR-0014 §6), so unlike $SWAPOS_JOB_ID it cannot be changed from inside.
func jobIDFromCgroup() string {
	f, err := os.Open(procCgroupFile)
	if err != nil {
		return ""
	}
	defer f.Close()
	b, err := io.ReadAll(io.LimitReader(f, 64<<10))
	if err != nil {
		return ""
	}
	for _, line := range strings.Split(string(b), "\n") {
		if p, ok := strings.CutPrefix(line, "0::"); ok {
			id := path.Base(path.Clean(strings.TrimSpace(p)))
			if id != "/" && id != "." && !strings.Contains(id, "..") && jobIDRe.MatchString(id) {
				return id
			}
			return ""
		}
	}
	return ""
}

// noRecordOnce and warnNoJobHome report, once per process, that a job's HOME has no
// trusted record; warnNoJobHome is a variable for tests.
var (
	noRecordOnce  sync.Once
	warnNoJobHome = func(id string) {
		fmt.Fprintf(os.Stderr, "swapos: no trusted job-home record for job %s: \"~\" in policy rules is the passwd home\n", id)
	}
)

// homeDir is the home directory `~` in path patterns stands for. In job mode it
// is the job's HOME as the daemon recorded it (registeredJobHome), else the passwd
// home of the euid: $HOME is job-controlled (a project settings `env` key can set
// it), so honouring it would let a job move "~/.ssh/**" gates to a directory of
// its choice. If both fail in job mode, "~" stays unexpanded and matches nothing.
// Outside job mode it is $HOME as before.
func homeDir() string {
	if JobMode() {
		// The job's own HOME, as the daemon set it (SWAPOS-75): never read from the
		// environment, which the job controls.
		if h, ok := registeredJobHome(); ok {
			return h
		}
		if id := jobIDFromCgroup(); id != "" {
			// A job's cgroup but no trusted record of its HOME: a misconfigured
			// registry (SWAPOS-83 L3). Fall back as documented, but say so once.
			noRecordOnce.Do(func() { warnNoJobHome(id) })
		}
		h, err := lookupHome(geteuid())
		if err != nil {
			return ""
		}
		return h
	}
	if h, err := os.UserHomeDir(); err == nil {
		return h
	}
	return ""
}
