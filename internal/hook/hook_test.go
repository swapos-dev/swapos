package hook

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"
)

func h(o *Output, err error) Handler {
	return func(context.Context, *Input) (*Output, error) { return o, err }
}

func TestPreToolUsePrecedence(t *testing.T) {
	cases := []struct {
		name string
		hs   []entry
		want string
	}{
		{"none", nil, DecisionNone},
		{"allow", []entry{{"a", h(&Output{Decision: DecisionAllow}, nil)}}, DecisionAllow},
		{"ask beats allow", []entry{{"a", h(&Output{Decision: DecisionAllow}, nil)}, {"b", h(&Output{Decision: DecisionAsk}, nil)}}, DecisionAsk},
		{"deny beats all", []entry{{"a", h(&Output{Decision: DecisionDeny}, nil)}, {"b", h(&Output{Decision: DecisionAllow}, nil)}, {"c", h(&Output{Decision: DecisionDefer}, nil)}}, DecisionDeny},
		{"error is ask", []entry{{"a", h(&Output{Decision: DecisionAllow}, nil)}, {"b", h(nil, errors.New("boom"))}}, DecisionAsk},
		{"error does not weaken deny", []entry{{"a", h(&Output{Decision: DecisionDeny}, nil)}, {"b", h(nil, errors.New("boom"))}}, DecisionDeny},
		{"panic is ask", []entry{{"a", func(context.Context, *Input) (*Output, error) { panic("x") }}}, DecisionAsk},
		{"nil output", []entry{{"a", h(nil, nil)}}, DecisionNone},
		{"unknown decision is ask", []entry{{"a", h(&Output{Decision: "Deny"}, nil)}}, DecisionAsk},
		{"bad updatedInput is ask", []entry{{"a", h(&Output{Decision: DecisionAllow, UpdatedInput: json.RawMessage(`{`)}, nil)}}, DecisionAsk},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got := dispatch(context.Background(), EventPreToolUse, &Input{}, c.hs)
			if got.Decision != c.want {
				t.Fatalf("decision = %q, want %q (reason %q)", got.Decision, c.want, got.Reason)
			}
		})
	}
}

func TestUpdatedInputFirstWinsAndIsVisible(t *testing.T) {
	var seen string
	hs := []entry{
		{"a", h(&Output{UpdatedInput: json.RawMessage(`{"command":"a"}`)}, nil)},
		{"b", func(_ context.Context, in *Input) (*Output, error) {
			seen = string(in.ToolInput)
			return &Output{UpdatedInput: json.RawMessage(`{"command":"b"}`)}, nil
		}},
	}
	got := dispatch(context.Background(), EventPreToolUse, &Input{ToolInput: json.RawMessage(`{"command":"x"}`)}, hs)
	if string(got.UpdatedInput) != `{"command":"a"}` || seen != `{"command":"a"}` {
		t.Fatalf("updated=%s seen=%s", got.UpdatedInput, seen)
	}
}

func TestPostToolUseErrorKeepsOutput(t *testing.T) {
	hs := []entry{
		{"a", h(&Output{AdditionalContext: "one"}, nil)},
		{"b", h(nil, errors.New("disk full"))},
	}
	got := dispatch(context.Background(), EventPostToolUse, &Input{}, hs)
	if len(got.UpdatedToolOutput) != 0 {
		t.Fatal("output replaced on error")
	}
	if !strings.Contains(got.AdditionalContext, "one") || !strings.Contains(got.AdditionalContext, "disk full") {
		t.Fatalf("context = %q", got.AdditionalContext)
	}
}

func TestEncode(t *testing.T) {
	b, _ := Encode(EventPreToolUse, &Output{})
	if string(b) != "{}" {
		t.Fatalf("empty pre = %s", b)
	}
	b, _ = Encode(EventPreToolUse, &Output{Decision: DecisionDeny, Reason: "no"})
	var m struct {
		H struct {
			Event    string `json:"hookEventName"`
			Decision string `json:"permissionDecision"`
			Reason   string `json:"permissionDecisionReason"`
		} `json:"hookSpecificOutput"`
	}
	if err := json.Unmarshal(b, &m); err != nil || m.H.Event != "PreToolUse" || m.H.Decision != "deny" || m.H.Reason != "no" {
		t.Fatalf("pre = %s (%v)", b, err)
	}
	b, _ = Encode(EventPreToolUse, &Output{Decision: DecisionDeny, UpdatedInput: json.RawMessage(`{"command":"x"}`)})
	if bytes.Contains(b, []byte("updatedInput")) {
		t.Fatalf("deny carries updatedInput: %s", b)
	}
	b, _ = Encode(EventPostToolUse, &Output{UpdatedToolOutput: json.RawMessage(`{"stdout":"s"}`)})
	if !bytes.Contains(b, []byte(`"updatedToolOutput":{"stdout":"s"}`)) || !bytes.Contains(b, []byte(`"PostToolUse"`)) {
		t.Fatalf("post = %s", b)
	}
}

func TestRunBadInputAsks(t *testing.T) {
	var w bytes.Buffer
	if err := Run(context.Background(), "PreToolUse", strings.NewReader("not json"), &w); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(w.String(), `"permissionDecision":"ask"`) {
		t.Fatalf("got %s", w.String())
	}
}

func TestRunTimeoutAsks(t *testing.T) {
	t.Setenv("SWAPOS_HOOK_TIMEOUT", "20ms")
	slow := []entry{{"slow", func(ctx context.Context, _ *Input) (*Output, error) {
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(time.Second):
			return &Output{Decision: DecisionAllow}, nil
		}
	}}}
	ctx, cancel := context.WithTimeout(context.Background(), Timeout())
	defer cancel()
	got := dispatch(ctx, EventPreToolUse, &Input{}, slow)
	if got.Decision != DecisionAsk {
		t.Fatalf("decision = %q", got.Decision)
	}
}

func TestRunRegistered(t *testing.T) {
	Register("PreToolUse", "test-deny", func(_ context.Context, in *Input) (*Output, error) {
		if in.ToolName == "Bash" {
			return &Output{Decision: DecisionDeny, Reason: "bash off"}, nil
		}
		return nil, nil
	})
	var w bytes.Buffer
	in := `{"session_id":"s","hook_event_name":"PreToolUse","tool_name":"Bash","tool_input":{"command":"ls"}}`
	if err := Run(context.Background(), EventPreToolUse, strings.NewReader(in), &w); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(w.String(), `"permissionDecision":"deny"`) {
		t.Fatalf("got %s", w.String())
	}
}
