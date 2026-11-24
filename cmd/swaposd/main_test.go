package main

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func firstLine(t *testing.T, stderr string) map[string]any {
	t.Helper()
	line, _, _ := strings.Cut(stderr, "\n")
	var m map[string]any
	if err := json.Unmarshal([]byte(line), &m); err != nil {
		t.Fatalf("first stderr line is not JSON: %q", stderr)
	}
	return m
}

func TestVersion(t *testing.T) {
	var out, errb bytes.Buffer
	if code := run(context.Background(), []string{"--version"}, &out, &errb); code != 0 || !strings.HasPrefix(out.String(), "swaposd ") {
		t.Fatalf("code %d out %q", code, out.String())
	}
}

func TestCheckConfig(t *testing.T) {
	dir := t.TempDir()
	good := filepath.Join(dir, "good.yaml")
	os.WriteFile(good, []byte("tick: 9s\nswapos_binary: /usr/bin/swapos\n"), 0o600)
	var out, errb bytes.Buffer
	if code := run(context.Background(), []string{"--check-config", "--config", good}, &out, &errb); code != 0 || !strings.Contains(out.String(), "tick: 9s") {
		t.Fatalf("code %d out %q err %q", code, out.String(), errb.String())
	}
	bad := filepath.Join(dir, "bad.yaml")
	os.WriteFile(bad, []byte("nope: 1\n"), 0o600)
	out.Reset()
	errb.Reset()
	if code := run(context.Background(), []string{"--check-config", "--config", bad}, &out, &errb); code != 1 || errb.Len() == 0 {
		t.Fatalf("invalid config: code %d err %q", code, errb.String())
	}
	if code := run(context.Background(), []string{"--check-config", "--config", filepath.Join(dir, "absent.yaml")}, &out, &errb); code != 1 {
		t.Fatalf("missing explicit config: code %d", code)
	}
}

func TestStartingIsFirstLogLine(t *testing.T) {
	var out, errb bytes.Buffer
	code := run(context.Background(), []string{"--config", filepath.Join(t.TempDir(), "absent.yaml")}, &out, &errb)
	if code != 1 {
		t.Fatalf("code %d", code)
	}
	if m := firstLine(t, errb.String()); m["msg"] != "starting" || m["version"] == nil || m["commit"] == nil {
		t.Errorf("first line = %v", m)
	}
	if !strings.Contains(errb.String(), `"msg":"error"`) {
		t.Errorf("no error line: %s", errb.String())
	}
}

func TestRunStartsAndStops(t *testing.T) {
	short, err := os.MkdirTemp("", "sw")
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(short)
	cfg := filepath.Join(short, "c.yaml")
	body := "state_dir: " + filepath.Join(short, "st") + "\nsocket: " + filepath.Join(short, "s.sock") +
		"\ncgroup_root: none\nswapos_binary: /usr/bin/swapos\naccounts_file: " + filepath.Join(short, "no-accounts.yaml") + "\n"
	os.WriteFile(cfg, []byte(body), 0o600)

	ctx, cancel := context.WithCancel(context.Background())
	var out, errb bytes.Buffer
	done := make(chan int, 1)
	go func() { done <- run(ctx, []string{"--config", cfg}, &out, &errb) }()
	deadline := time.Now().Add(5 * time.Second)
	for {
		if _, err := os.Stat(filepath.Join(short, "s.sock")); err == nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("daemon never listened")
		}
		time.Sleep(10 * time.Millisecond)
	}
	cancel()
	if code := <-done; code != 0 {
		t.Fatalf("exit code %d", code)
	}
	if m := firstLine(t, errb.String()); m["msg"] != "starting" {
		t.Errorf("first line = %v", m)
	}
}

func TestPrintManagedSettings(t *testing.T) {
	dir := t.TempDir()
	cfg := filepath.Join(dir, "c.yaml")
	if err := os.WriteFile(cfg, []byte("swapos_binary: /usr/bin/swapos\nhooks:\n  delivery: managed\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	var out, errb bytes.Buffer
	if code := run(context.Background(), []string{"--print-managed-settings", "--config", cfg}, &out, &errb); code != 0 {
		t.Fatalf("code %d: %s", code, errb.String())
	}
	for _, w := range []string{`"allowManagedHooksOnly": true`, "/usr/bin/swapos hook pretooluse"} {
		if !strings.Contains(out.String(), w) {
			t.Errorf("missing %q in %s", w, out.String())
		}
	}
}
