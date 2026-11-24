package outstore

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"strconv"
	"strings"

	"github.com/swapos-dev/swapos/internal/compact"
	"github.com/swapos-dev/swapos/internal/hook"
)

// DefaultThreshold is the combined stdout+stderr size above which output is
// stored and compacted; override with SWAPOS_OUT_THRESHOLD.
const DefaultThreshold = 8192

const (
	maxLines     = 200
	replaceRatio = 0.8 // replace only if the result is smaller than this share
)

// Register adds the PostToolUse handler to the hook registry.
func Register() {
	hook.Register(hook.EventPostToolUse, "outstore", Handle)
}

func threshold() int {
	if v, err := strconv.Atoi(os.Getenv("SWAPOS_OUT_THRESHOLD")); err == nil && v > 0 {
		return v
	}
	return DefaultThreshold
}

// bashResponse is Claude Code's Bash tool output shape.
type bashResponse struct {
	Stdout      string `json:"stdout"`
	Stderr      string `json:"stderr"`
	Interrupted bool   `json:"interrupted"`
	IsImage     bool   `json:"isImage"`
}

// Handle implements the PostToolUse sandbox: store big Bash output, give the model
// a compacted version plus a handle (ADR-0009, ARCHITECTURE §7). Output is only
// replaced after the full text was stored successfully.
func Handle(ctx context.Context, in *hook.Input) (*hook.Output, error) {
	if in.ToolName != "Bash" {
		return nil, nil
	}
	trimmed := bytes.TrimSpace(in.ToolResponse)
	if len(trimmed) == 0 || trimmed[0] != '{' { // a JSON string means a failed call
		return nil, nil
	}
	var resp bashResponse
	if err := json.Unmarshal(trimmed, &resp); err != nil {
		return nil, nil // not the shape we know; leave it alone
	}
	if resp.IsImage || len(resp.Stdout)+len(resp.Stderr) <= threshold() {
		return nil, nil
	}

	path, err := DefaultPath()
	if err != nil {
		return nil, err
	}
	st, err := Open(path)
	if err != nil {
		return nil, err
	}
	defer st.Close()

	var cmd struct {
		Command string `json:"command"`
	}
	_ = json.Unmarshal(in.ToolInput, &cmd)

	newResp := resp
	var handles []string
	origTotal, newTotal := 0, 0
	for _, name := range []string{"stdout", "stderr"} {
		text, dst := resp.Stdout, &newResp.Stdout
		if name == "stderr" {
			text, dst = resp.Stderr, &newResp.Stderr
		}
		if text == "" {
			continue
		}
		h, err := st.Put(ctx, Record{
			SessionID: in.SessionID, ToolUseID: in.ToolUseID, ToolName: in.ToolName,
			Command: cmd.Command, Stream: name, Body: text,
		})
		if err != nil {
			return nil, err
		}
		handles = append(handles, h)
		res := compact.Compact(text, compact.Default(), compact.Options{MaxLines: maxLines})
		body := strings.TrimRight(res.Text, "\n")
		out := fmt.Sprintf("%s\n[swapos: full %s stored as %s (%d lines, %d bytes); read with: swapos out show %s --lines A:B | swapos out search %s \"<words>\"]",
			body, name, h, len(SplitLines(text)), len(text), h, h)
		*dst = out
		origTotal += len(text)
		newTotal += len(out)
	}

	if float64(newTotal) >= replaceRatio*float64(origTotal) {
		return &hook.Output{AdditionalContext: fmt.Sprintf(
			"swapos: full Bash output stored as %s; read with: swapos out show <handle> --lines A:B | swapos out search <handle> \"<words>\"",
			strings.Join(handles, ", "))}, nil
	}
	// Keep every field Claude Code sent (it may add more than the four we know);
	// only stdout and stderr are replaced.
	fields := map[string]json.RawMessage{}
	if err := json.Unmarshal(trimmed, &fields); err != nil {
		return nil, err
	}
	for k, v := range map[string]string{"stdout": newResp.Stdout, "stderr": newResp.Stderr} {
		enc, err := json.Marshal(v)
		if err != nil {
			return nil, err
		}
		fields[k] = enc
	}
	b, err := json.Marshal(fields)
	if err != nil {
		return nil, err
	}
	return &hook.Output{UpdatedToolOutput: b}, nil
}
