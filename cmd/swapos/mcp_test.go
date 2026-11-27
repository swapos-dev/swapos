package main

import (
	"bytes"
	"strings"
	"testing"
)

func TestMCPCommand(t *testing.T) {
	t.Setenv("SWAPOS_SOCKET", "/nonexistent/s.sock")
	var out, errOut bytes.Buffer
	in := strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-11-25","capabilities":{}}}` + "\n")
	if code := runMCP(nil, in, &out, &errOut); code != 0 || !strings.Contains(out.String(), `"protocolVersion":"2025-11-25"`) {
		t.Fatalf("code %d, stdout %q, stderr %q", code, out.String(), errOut.String())
	}
	if code := runMCP([]string{"extra"}, strings.NewReader(""), &out, &errOut); code != 2 {
		t.Errorf("argument: code %d", code)
	}
}

// Inside a job the admin socket is never assumed.
func TestMCPCommandInAJobNeedsTheSocket(t *testing.T) {
	t.Setenv("SWAPOS_SOCKET", "")
	t.Setenv("SWAPOS_JOB_ID", "j1")
	var out, errOut bytes.Buffer
	code := runMCP(nil, strings.NewReader(""), &out, &errOut)
	if code != 1 || out.Len() != 0 || !strings.Contains(errOut.String(), "SWAPOS_SOCKET") {
		t.Errorf("code %d, stderr %q", code, errOut.String())
	}
	if code := runMCP([]string{"--socket", "/nonexistent/s.sock"}, strings.NewReader(""), &out, &errOut); code != 0 {
		t.Errorf("with --socket: code %d", code)
	}
}
