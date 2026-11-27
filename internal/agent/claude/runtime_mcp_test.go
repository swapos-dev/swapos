package claude

import (
	"reflect"
	"slices"
	"testing"
)

func TestArgvMCPConfig(t *testing.T) {
	r := NewRuntime(RuntimeConfig{MCPConfig: "mcp", Settings: "s"})
	got := r.argv(RunSpec{AllowedTools: []string{"Read"}}, "go", "s1", true)
	want := []string{"claude", "-p", "--session-id", "s1", "--output-format", "stream-json", "--verbose",
		"--allowedTools", "Read", "--mcp-config", "mcp", "--settings", "s", "--", "go"}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("argv = %q\nwant   %q", got, want)
	}
	// Without settings "--" ends the option's values, so the prompt is not one.
	got = NewRuntime(RuntimeConfig{MCPConfig: "mcp"}).argv(RunSpec{}, "go", "s1", false)
	if tail := got[len(got)-4:]; !reflect.DeepEqual(tail, []string{"--mcp-config", "mcp", "--", "go"}) {
		t.Errorf("argv = %q", got)
	}
	if got := NewRuntime(RuntimeConfig{}).argv(RunSpec{}, "go", "s1", true); slices.Contains(got, "--mcp-config") {
		t.Errorf("not configured but argv = %q", got)
	}
}

func TestArgvPreApproved(t *testing.T) {
	r := NewRuntime(RuntimeConfig{PreApproved: []string{"a", "b"}})
	tools := func(spec []string) string {
		argv := r.argv(RunSpec{AllowedTools: spec}, "go", "s1", true)
		return argv[slices.Index(argv, "--allowedTools")+1]
	}
	if got := tools(nil); got != "a,b" {
		t.Errorf("no list: %q", got)
	}
	// Listed tools stay, none twice, and the spec's slice is not written to.
	spec := append(make([]string, 0, 8), "Read", "b")
	if got := tools(spec); got != "Read,b,a" {
		t.Errorf("with a list: %q", got)
	}
	if all := spec[:3]; all[2] != "" {
		t.Errorf("the spec's array was changed: %q", all)
	}
}
