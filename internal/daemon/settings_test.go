package daemon

import (
	"encoding/json"
	"testing"
)

func TestSettingsGolden(t *testing.T) {
	const pre = `"PreToolUse":[{"matcher":"*","hooks":[{"type":"command","command":"/usr/bin/swapos hook pretooluse"}]}]`
	const post = `"PostToolUse":[{"matcher":"*","hooks":[{"type":"command","command":"/usr/bin/swapos hook posttooluse"}]}]`
	cases := []struct {
		name  string
		hooks Hooks
		want  string
	}{
		{"all", Hooks{Policy: true, Outstore: true, Ctxguard: true}, `{"disableAllHooks":false,"hooks":{` + post + `,` + pre + `}}`},
		{"policy only", Hooks{Policy: true}, `{"disableAllHooks":false,"hooks":{` + pre + `}}`},
		{"post only", Hooks{Outstore: true, Ctxguard: true}, `{"disableAllHooks":false,"hooks":{` + post + `}}`},
		{"none", Hooks{}, ``},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			c := Defaults()
			c.SwaposBinary, c.Hooks = "/usr/bin/swapos", tc.hooks
			got, err := c.Settings()
			if err != nil || got != tc.want {
				t.Fatalf("Settings() = %q, %v\nwant %q", got, err, tc.want)
			}
		})
	}
}

func TestSettingsPinDisableAllHooks(t *testing.T) {
	for _, h := range []Hooks{{Policy: true, Outstore: true, Ctxguard: true}, {Policy: true}, {Outstore: true, Ctxguard: true}} {
		c := Defaults()
		c.SwaposBinary, c.Hooks = "/usr/bin/swapos", h
		s, err := c.Settings()
		if err != nil || s == "" {
			t.Fatalf("%+v: %q %v", h, s, err)
		}
		var m map[string]any
		if err := json.Unmarshal([]byte(s), &m); err != nil {
			t.Fatal(err)
		}
		if v, ok := m["disableAllHooks"]; !ok || v != false {
			t.Errorf("%+v: disableAllHooks = %v (present %v)", h, v, ok)
		}
	}
}

func TestSettingsRefusesUnsafeBinaryAndSplitHooks(t *testing.T) {
	for _, bin := range []string{"/bin/swapos; rm -rf /", "FOO=x", "/bin/a=b", "-swapos", "--version"} {
		c := Defaults()
		c.SwaposBinary = bin
		if _, err := c.Settings(); err == nil {
			t.Errorf("swapos_binary %q must be refused", bin)
		}
	}
	c := Defaults()
	c = Defaults()
	c.SwaposBinary, c.Hooks.Outstore = "/bin/swapos", false
	if _, err := c.Settings(); err == nil {
		t.Error("outstore without ctxguard must be refused")
	}
}
