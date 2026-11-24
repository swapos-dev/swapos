package claude

import (
	"reflect"
	"strings"
	"testing"
)

func TestArgvSettings(t *testing.T) {
	r := NewRuntime(RuntimeConfig{Settings: `{"hooks":{}}`})
	got := r.argv(RunSpec{Model: "sonnet"}, "go", "s1", true)
	want := []string{"claude", "-p", "--session-id", "s1", "--model", "sonnet",
		"--output-format", "stream-json", "--verbose", "--settings", `{"hooks":{}}`, "--", "go"}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("argv = %q\nwant   %q", got, want)
	}
	// A resumed run gets the same settings, and a prompt starting with "-" stays after "--".
	got = NewRuntime(RuntimeConfig{Settings: "x"}).argv(RunSpec{}, "-rf", "s1", false)
	if got[len(got)-3] != "x" || got[len(got)-2] != "--" || got[len(got)-1] != "-rf" {
		t.Errorf("argv = %q", got)
	}
	if a := NewRuntime(RuntimeConfig{}).argv(RunSpec{}, "p", "s", true); strings.Contains(strings.Join(a, " "), "--settings") {
		t.Errorf("no settings configured but argv = %q", a)
	}
}
