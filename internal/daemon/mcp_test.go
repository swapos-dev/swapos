package daemon

import (
	"context"
	"encoding/json"
	"log/slog"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/swapos-dev/swapos/internal/api"
	"github.com/swapos-dev/swapos/internal/job"
)

// stubManagedMCP points the daemon at a managed MCP file in a temp dir, which
// exists only when present is set.
func stubManagedMCP(t *testing.T, present bool) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "managed-mcp.json")
	if present {
		if err := os.WriteFile(path, []byte(`{"mcpServers":{}}`), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	old := managedMCPFile
	managedMCPFile = path
	t.Cleanup(func() { managedMCPFile = old })
	return path
}

func boolp(v bool) *bool { return &v }

func TestMCPConfig(t *testing.T) {
	stubManagedMCP(t, false)
	c := Defaults()
	if !c.jobToolsOn() {
		t.Fatal("mcp.job_tools must default to on")
	}
	c.SwaposBinary, c.Socket, c.JobSocket = "/usr/bin/swapos", "/s/swaposd.sock", "/s/job/job.sock"
	const want = `{"mcpServers":{"swapos":{"type":"stdio","command":"/usr/bin/swapos","args":["mcp"],"env":{"SWAPOS_SOCKET":"/s/job/job.sock"}}}}`
	// The same with either hook delivery: MCP servers are not hooks.
	for _, d := range []string{DeliveryFlag, DeliveryManaged} {
		c.Hooks.Delivery = d
		if got, err := c.MCPConfig(); err != nil || got != want {
			t.Errorf("%s: %q %v\nwant %q", d, got, err, want)
		}
	}
	// An unset job_socket resolves to the default, never to the admin socket.
	c.JobSocket = ""
	got, err := c.MCPConfig()
	var doc mcpDoc
	if err != nil || json.Unmarshal([]byte(got), &doc) != nil {
		t.Fatal(got, err)
	}
	env := doc.Servers["swapos"].Env
	if !reflect.DeepEqual(env, map[string]string{"SWAPOS_SOCKET": c.EffectiveJobSocket()}) || env["SWAPOS_SOCKET"] == c.Socket {
		t.Errorf("env %v", env)
	}
	c.MCP.JobTools = boolp(false)
	if got, err := c.MCPConfig(); err != nil || got != "" {
		t.Errorf("off: %q %v", got, err)
	}
}

func TestMCPConfigKey(t *testing.T) {
	for body, want := range map[string]*bool{
		"": nil, "mcp: {}\n": nil, "mcp:\n  job_tools:\n": nil,
		"mcp:\n  job_tools: true\n": boolp(true), "mcp:\n  job_tools: false\n": boolp(false),
	} {
		path := filepath.Join(t.TempDir(), "swaposd.yaml")
		if err := os.WriteFile(path, []byte("state_dir: /s\nsocket: /s/d.sock\n"+body), 0o600); err != nil {
			t.Fatal(err)
		}
		c, err := Load(path, true)
		if err != nil {
			t.Fatalf("%q: %v", body, err)
		}
		if !reflect.DeepEqual(c.MCP.JobTools, want) {
			t.Errorf("%q: job_tools %v, want %v", body, c.MCP.JobTools, want)
		}
		// --check-config shows the value in effect.
		out, err := c.Effective()
		line := "job_tools: true"
		if want != nil && !*want {
			line = "job_tools: false"
		}
		if err != nil || !strings.Contains(string(out), line) {
			t.Errorf("%q: effective lacks %q: %v\n%s", body, line, err, out)
		}
		if !reflect.DeepEqual(c.MCP.JobTools, want) {
			t.Errorf("%q: Effective changed the config", body)
		}
	}
	path := filepath.Join(t.TempDir(), "swaposd.yaml")
	if err := os.WriteFile(path, []byte("mcp:\n  job_tool: true\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := Load(path, true); err == nil {
		t.Error("an unknown key under mcp must be refused")
	}
}

func TestMCPConfigBesideAManagedFile(t *testing.T) {
	path := stubManagedMCP(t, true)
	c := Defaults()
	c.SwaposBinary, c.Socket = "/usr/bin/swapos", "/s/swaposd.sock"
	if got, err := c.MCPConfig(); err != nil || got != "" {
		t.Errorf("unset: %q %v, want off", got, err)
	}
	c.MCP.JobTools = boolp(false)
	if got, err := c.MCPConfig(); err != nil || got != "" {
		t.Errorf("false: %q %v", got, err)
	}
	c.MCP.JobTools = boolp(true)
	if got, err := c.MCPConfig(); err == nil || got != "" || !strings.Contains(err.Error(), path) || !strings.Contains(err.Error(), "mcp.job_tools") {
		t.Errorf("true: %q %v, want a refusal naming the file and the key", got, err)
	}
	// A dangling link counts as a deployed file.
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(path+".gone", path); err != nil {
		t.Fatal(err)
	}
	if _, err := c.MCPConfig(); err == nil {
		t.Error("dangling link: accepted")
	}
}

func TestDaemonRefusesExplicitJobToolsBesideAManagedFile(t *testing.T) {
	path := stubManagedMCP(t, true)
	c := Defaults()
	short := t.TempDir()
	c.StateDir, c.Socket, c.SessionStore, c.LogsDir = filepath.Join(short, "state"), filepath.Join(short, "s.sock"), filepath.Join(short, "a"), filepath.Join(short, "l")
	c.SwaposBinary, c.CgroupRoot, c.AccountsFile = "/usr/bin/swapos", CgroupOff, filepath.Join(short, "none.yaml")
	c.MCP.JobTools = boolp(true)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	err := Run(ctx, &c, slog.New(slog.DiscardHandler))
	if err == nil || !strings.Contains(err.Error(), path) {
		t.Fatalf("Run = %v, want a refusal", err)
	}
	if _, err := os.Lstat(c.StateDir); err == nil {
		t.Error("state was touched before the refusal")
	}
}

// The daemon passes the MCP server and the pre-approved read tools to the agent
// when the job tools are on, and neither when they are off.
func TestJobGetsTheMCPServer(t *testing.T) {
	const read = "mcp__swapos__job_status,mcp__swapos__job_wait,mcp__swapos__job_events"
	for _, tc := range []struct {
		name    string
		setting *bool
		managed bool
		on      bool
	}{
		{"default", nil, false, true},
		{"true", boolp(true), false, true},
		{"false", boolp(false), false, false},
		{"default beside a managed file", nil, true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			stubManagedMCP(t, tc.managed)
			r := startWith(t, 0, func(cfg *Config, work string) {
				cfg.Account = Account{Name: "acct", ConfigDir: filepath.Join(work, "claude-config")}
				cfg.MCP.JobTools = tc.setting
			})
			run := func(id string, tools []string) string {
				_, err := r.client.Submit(context.Background(), api.SubmitRequest{ID: id,
					Spec: job.RunSpec{Dir: t.TempDir(), Prompt: "go", AllowedTools: tools}})
				if err != nil {
					t.Fatal(err)
				}
				r.waitState(t, id, "done")
				b, err := os.ReadFile(r.argsF)
				if err != nil {
					t.Fatal(err)
				}
				return string(b)
			}
			plain := run("j1", nil)
			listed := run("j2", []string{"Read", "mcp__swapos__job_submit"})
			r.shutdown(t)
			if tc.on {
				want, err := r.cfg.MCPConfig()
				if err != nil {
					t.Fatal(err)
				}
				if !strings.Contains(plain, "--mcp-config\n"+want+"\n") {
					t.Errorf("claude invocation lacks the MCP server:\n%s", plain)
				}
				if !strings.Contains(plain, "--allowedTools\n"+read+"\n") || strings.Contains(plain, "job_submit") {
					t.Errorf("pre-approved tools of a job without a list:\n%s", plain)
				}
				if !strings.Contains(listed, "--allowedTools\nRead,mcp__swapos__job_submit,"+read+"\n") {
					t.Errorf("tools of a job with a list:\n%s", listed)
				}
			} else {
				for _, s := range []string{"--mcp-config", "mcpServers", "job_status", "--allowedTools\nmcp__"} {
					if strings.Contains(plain, s) {
						t.Errorf("off: claude invocation has %q:\n%s", s, plain)
					}
				}
				if !strings.Contains(listed, "--allowedTools\nRead,mcp__swapos__job_submit\n") {
					t.Errorf("off: tools of a job with a list:\n%s", listed)
				}
			}
			if warned := strings.Contains(r.logs.String(), "job tools are off"); warned != tc.managed {
				t.Errorf("managed-file warning logged: %v\n%s", warned, r.logs)
			}
		})
	}
}

// writeExe makes dir/swapos executable and returns its path.
func writeExe(t *testing.T, dir string) string {
	t.Helper()
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	p := filepath.Join(dir, "swapos")
	if err := os.WriteFile(p, []byte("#!/bin/sh\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	return p
}

// A relative swapos_binary is resolved by the daemon: the job's directory and
// PATH never decide what the MCP server and the hooks run.
func TestRelativeSwaposBinaryIsResolved(t *testing.T) {
	stubManagedMCP(t, false)
	dir := t.TempDir()
	exe := writeExe(t, filepath.Join(dir, "bin"))
	t.Setenv("PATH", filepath.Dir(exe))
	c := Defaults()
	c.SwaposBinary, c.Socket = "swapos", "/s/swaposd.sock"

	check := func(what string) {
		t.Helper()
		m, err := c.MCPConfig()
		if err != nil || !strings.Contains(m, `"command":"`+exe+`"`) {
			t.Errorf("%s: MCP config %q %v, want command %s", what, m, err, exe)
		}
		s, err := c.Settings()
		if err != nil {
			t.Fatalf("%s: %v", what, err)
		}
		managed, err := c.ManagedSettingsJSON()
		if err != nil {
			t.Fatalf("%s: %v", what, err)
		}
		for _, doc := range []string{s, managed} {
			if !strings.Contains(doc, exe+" hook pretooluse") || strings.Contains(doc, `"swapos hook`) || strings.Contains(doc, `"command": "swapos hook`) {
				t.Errorf("%s: hook commands are not absolute:\n%s", what, doc)
			}
		}
	}
	check("shared uid")
	// With job_user: the very path prepareJobIsolation checks (iso.Swapos).
	c.JobUser = "swapos-job"
	check("job_user")
	if abs, err := absBinary("swapos_binary", c.SwaposBinary); err != nil || abs != exe {
		t.Errorf("absBinary = %q %v", abs, err)
	}
	c.JobUser = ""

	// Refused: not found, and anything that resolves to a relative path.
	t.Chdir(dir)
	for _, bad := range []string{"no-such-swapos", "bin/swapos", "./bin/swapos"} {
		c.SwaposBinary = bad
		if m, err := c.MCPConfig(); err == nil {
			t.Errorf("%s: MCP config %q", bad, m)
		}
		if s, err := c.Settings(); err == nil {
			t.Errorf("%s: settings %q", bad, s)
		}
	}
	// A resolved path that is unsafe in a shell command is refused for the hooks.
	spaced := writeExe(t, filepath.Join(dir, "a b"))
	t.Setenv("PATH", filepath.Dir(spaced))
	c.SwaposBinary = "swapos"
	if s, err := c.Settings(); err == nil {
		t.Errorf("unsafe resolved path accepted: %q", s)
	}
}

func TestDaemonPassesTheResolvedSwaposBinary(t *testing.T) {
	stubManagedMCP(t, false)
	exe := writeExe(t, t.TempDir())
	t.Setenv("PATH", filepath.Dir(exe)+string(os.PathListSeparator)+os.Getenv("PATH"))
	r := startWith(t, 0, func(cfg *Config, work string) {
		cfg.Account = Account{Name: "acct", ConfigDir: filepath.Join(work, "claude-config")}
		cfg.SwaposBinary = "swapos"
	})
	r.submit(t, "j1")
	r.waitState(t, "j1", "done")
	b, err := os.ReadFile(r.argsF)
	if err != nil {
		t.Fatal(err)
	}
	r.shutdown(t)
	for _, want := range []string{`"command":"` + exe + `"`, exe + " hook pretooluse"} {
		if !strings.Contains(string(b), want) {
			t.Errorf("claude invocation lacks %q:\n%s", want, b)
		}
	}
}
