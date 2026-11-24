package skill

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"go.yaml.in/yaml/v3"
)

// Layer is one directory on the skill search path.
type Layer struct {
	Name string
	Dir  string
}

// LayersFile may sit in a layer directory next to the skills.
const LayersFile = "skills.yaml"

type layerConfig struct {
	Disabled []string `yaml:"disabled"`
}

// DefaultLayers returns the search path ordered system -> org -> user -> project.
// SWAPOS_SKILL_PATH (colon list, same order) replaces it entirely.
func DefaultLayers(projectDir string, getenv func(string) string) []Layer {
	if p := getenv("SWAPOS_SKILL_PATH"); p != "" {
		var ls []Layer
		for i, d := range strings.Split(p, ":") {
			if d != "" {
				ls = append(ls, Layer{Name: fmt.Sprintf("path%d", i+1), Dir: d})
			}
		}
		return ls
	}
	cfg := getenv("XDG_CONFIG_HOME")
	if cfg == "" {
		if home := getenv("HOME"); home != "" {
			cfg = filepath.Join(home, ".config")
		}
	}
	ls := []Layer{
		{Name: "system", Dir: "/usr/share/swapos/skills"},
		{Name: "org", Dir: "/etc/swapos/skills"},
	}
	if cfg != "" {
		ls = append(ls, Layer{Name: "user", Dir: filepath.Join(cfg, "swapos", "skills")})
	}
	return append(ls, Layer{Name: "project", Dir: filepath.Join(projectDir, ".swapos", "skills")})
}

// Resolve loads every layer in order and returns the active skills sorted by id.
// A later layer replaces an earlier skill with the same id (recorded in Overrides) and
// may disable ids via `disabled:` in its skills.yaml. Missing layer dirs are skipped.
func Resolve(layers []Layer) ([]Skill, error) {
	active := map[string]Skill{}
	for _, l := range layers {
		entries, err := os.ReadDir(l.Dir)
		if errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if err != nil {
			return nil, err
		}
		seen := map[string]bool{}
		for _, e := range entries {
			if !e.IsDir() || strings.HasPrefix(e.Name(), ".") {
				continue
			}
			s, err := Load(filepath.Join(l.Dir, e.Name()))
			if err != nil {
				return nil, err
			}
			if seen[s.ID] {
				return nil, fmt.Errorf("%s: duplicate skill id %q in layer %s", l.Dir, s.ID, l.Name)
			}
			seen[s.ID] = true
			s.Layer = l.Name
			if prev, ok := active[s.ID]; ok {
				s.Overrides = prev.Layer
			}
			active[s.ID] = s
		}
		cfg, err := loadLayerConfig(filepath.Join(l.Dir, LayersFile))
		if err != nil {
			return nil, err
		}
		for _, id := range cfg.Disabled {
			delete(active, id)
		}
	}
	out := make([]Skill, 0, len(active))
	for _, s := range active {
		out = append(out, s)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	return out, nil
}

func loadLayerConfig(path string) (layerConfig, error) {
	var c layerConfig
	raw, err := os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		return c, nil
	}
	if err != nil {
		return c, err
	}
	dec := yaml.NewDecoder(bytes.NewReader(raw))
	dec.KnownFields(true)
	if err := dec.Decode(&c); err != nil && !errors.Is(err, io.EOF) {
		return c, fmt.Errorf("%s: %w", path, err)
	}
	for i, id := range c.Disabled {
		if !idRe.MatchString(id) {
			return c, fieldErr(path, fmt.Sprintf("disabled[%d]", i), "%q is not a valid skill id", id)
		}
	}
	return c, nil
}
