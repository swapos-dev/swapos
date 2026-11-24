// Package skill defines the SwapOS skill format (an Agent Skills directory plus a
// swapos.yaml manifest) and the layered search path that resolves skills by id.
package skill

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"

	"go.yaml.in/yaml/v3"
)

const (
	ManifestFile = "swapos.yaml"
	SkillFile    = "SKILL.md"
)

var (
	idRe     = regexp.MustCompile(`^[a-z0-9]+(-[a-z0-9]+)*$`)
	semverRe = regexp.MustCompile(`^(0|[1-9]\d*)\.(0|[1-9]\d*)\.(0|[1-9]\d*)(-[0-9A-Za-z.-]+)?(\+[0-9A-Za-z.-]+)?$`)
	// Hook events a skill may request (ADR-0009 names).
	events = map[string]bool{"pretooluse": true, "posttooluse": true}
)

// Source says where a packaged skill came from. Optional for local skills.
type Source struct {
	Repo string `yaml:"repo,omitempty"`
	Ref  string `yaml:"ref,omitempty"`
	OCI  string `yaml:"oci,omitempty"`
}

type Requires struct {
	Tools []string `yaml:"tools,omitempty"`
	MCP   []string `yaml:"mcp,omitempty"` // driver ids (ADR-0007), not provider names
}

type Permissions struct {
	Network bool     `yaml:"network"`
	Write   []string `yaml:"write,omitempty"`
}

type Hook struct {
	Event   string `yaml:"event"`
	Matcher string `yaml:"matcher,omitempty"`
}

// Manifest is the content of swapos.yaml.
type Manifest struct {
	ID          string      `yaml:"id"`
	Version     string      `yaml:"version"`
	Source      *Source     `yaml:"source,omitempty"`
	License     string      `yaml:"license,omitempty"`
	Providers   []string    `yaml:"providers,omitempty"`
	Requires    Requires    `yaml:"requires,omitempty"`
	Permissions Permissions `yaml:"permissions,omitempty"`
	Triggers    []string    `yaml:"triggers,omitempty"`
	Hooks       []Hook      `yaml:"hooks,omitempty"`
}

// Skill is a loaded, validated skill. Files holds every file to publish to an agent
// (SKILL.md included, swapos.yaml excluded), keyed by slash path relative to the skill dir.
type Skill struct {
	Manifest
	Description string
	Dir         string
	Layer       string
	Overrides   string // layer whose skill with the same id this one replaced
	Files       map[string][]byte
}

// FileNames returns the sorted keys of Files.
func (s Skill) FileNames() []string {
	names := make([]string, 0, len(s.Files))
	for n := range s.Files {
		names = append(names, n)
	}
	sort.Strings(names)
	return names
}

// Supports reports whether the skill is compatible with a provider (empty list = all).
func (m Manifest) Supports(provider string) bool {
	if len(m.Providers) == 0 {
		return true
	}
	for _, p := range m.Providers {
		if p == provider {
			return true
		}
	}
	return false
}

func fieldErr(file, field, format string, a ...any) error {
	return fmt.Errorf("%s: %s: %s", file, field, fmt.Sprintf(format, a...))
}

// Load reads and validates the skill in dir. The directory name must equal the id.
func Load(dir string) (Skill, error) {
	var s Skill
	s.Dir = dir
	mpath := filepath.Join(dir, ManifestFile)
	raw, err := os.ReadFile(mpath)
	if err != nil {
		return s, fmt.Errorf("%s: %w", mpath, err)
	}
	dec := yaml.NewDecoder(bytes.NewReader(raw))
	dec.KnownFields(true)
	if err := dec.Decode(&s.Manifest); err != nil {
		if errors.Is(err, io.EOF) {
			return s, fieldErr(mpath, "id", "required (file is empty)")
		}
		return s, fmt.Errorf("%s: %w", mpath, err)
	}
	if err := validateManifest(mpath, &s.Manifest); err != nil {
		return s, err
	}
	if base := filepath.Base(dir); base != s.ID {
		return s, fieldErr(mpath, "id", "%q must equal the directory name %q", s.ID, base)
	}

	spath := filepath.Join(dir, SkillFile)
	sraw, err := os.ReadFile(spath)
	if err != nil {
		return s, fmt.Errorf("%s: %w", spath, err)
	}
	name, desc, err := parseFrontmatter(spath, sraw)
	if err != nil {
		return s, err
	}
	if name != s.ID {
		return s, fieldErr(spath, "name", "%q must equal the manifest id %q", name, s.ID)
	}
	s.Description = desc

	s.Files = map[string][]byte{}
	err = filepath.WalkDir(dir, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if p == dir {
			return nil
		}
		if d.Type()&fs.ModeSymlink != 0 {
			return fmt.Errorf("%s: symlinks are not allowed in a skill", p)
		}
		if d.IsDir() {
			return nil
		}
		if !d.Type().IsRegular() {
			return fmt.Errorf("%s: not a regular file", p)
		}
		rel, _ := filepath.Rel(dir, p)
		rel = filepath.ToSlash(rel)
		if rel == ManifestFile {
			return nil
		}
		b, err := os.ReadFile(p)
		if err != nil {
			return err
		}
		s.Files[rel] = b
		return nil
	})
	return s, err
}

func validateManifest(file string, m *Manifest) error {
	if m.ID == "" {
		return fieldErr(file, "id", "required")
	}
	if !idRe.MatchString(m.ID) {
		return fieldErr(file, "id", "%q must match [a-z0-9] words joined by '-'", m.ID)
	}
	if m.Version == "" {
		return fieldErr(file, "version", "required")
	}
	if !semverRe.MatchString(m.Version) {
		return fieldErr(file, "version", "%q is not a semantic version", m.Version)
	}
	if m.Source != nil {
		hasRepo, hasOCI := m.Source.Repo != "", m.Source.OCI != ""
		switch {
		case hasRepo == hasOCI:
			return fieldErr(file, "source", "set exactly one of repo (with ref) or oci")
		case hasRepo && m.Source.Ref == "":
			return fieldErr(file, "source.ref", "required with source.repo")
		case hasOCI && m.Source.Ref != "":
			return fieldErr(file, "source.ref", "not allowed with source.oci")
		}
	}
	for i, h := range m.Hooks {
		if !events[h.Event] {
			return fieldErr(file, fmt.Sprintf("hooks[%d].event", i), "%q is not a known event (pretooluse, posttooluse)", h.Event)
		}
	}
	for i, d := range m.Requires.MCP {
		if !idRe.MatchString(d) {
			return fieldErr(file, fmt.Sprintf("requires.mcp[%d]", i), "%q is not a driver id", d)
		}
	}
	return nil
}

// parseFrontmatter extracts name and description from SKILL.md YAML frontmatter.
// Other Agent Skills keys (license, metadata, ...) are allowed and ignored here.
func parseFrontmatter(file string, b []byte) (name, desc string, err error) {
	text := strings.ReplaceAll(string(b), "\r\n", "\n")
	if !strings.HasPrefix(text, "---\n") {
		return "", "", fieldErr(file, "frontmatter", "must start with a --- line")
	}
	rest := text[4:]
	end := strings.Index(rest, "\n---")
	if end < 0 {
		return "", "", fieldErr(file, "frontmatter", "missing closing --- line")
	}
	var fm struct {
		Name        string `yaml:"name"`
		Description string `yaml:"description"`
	}
	if err := yaml.Unmarshal([]byte(rest[:end]), &fm); err != nil {
		return "", "", fmt.Errorf("%s: frontmatter: %w", file, err)
	}
	if fm.Name == "" {
		return "", "", fieldErr(file, "name", "required")
	}
	if strings.TrimSpace(fm.Description) == "" {
		return "", "", fieldErr(file, "description", "required")
	}
	return fm.Name, strings.TrimSpace(fm.Description), nil
}
