// Package hook implements the SwapOS hook protocol (ADR-0009): the wire types for
// agent hooks (Claude Code shape), a handler registry, and Run, which reads one
// hook input from stdin, runs every handler registered for the event and writes
// exactly one JSON object to stdout.
package hook

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
	"sync"
	"time"
)

// Events, in the lower-case form used on the command line.
const (
	EventPreToolUse  = "pretooluse"
	EventPostToolUse = "posttooluse"
	// EventUserPromptSubmit runs when a prompt is submitted; a handler can only
	// add context.
	EventUserPromptSubmit = "userpromptsubmit"
)

// Permission decisions for PreToolUse, as Claude Code spells them.
const (
	DecisionNone  = ""
	DecisionAllow = "allow"
	DecisionAsk   = "ask"
	DecisionDefer = "defer"
	DecisionDeny  = "deny"
)

// Input is the JSON an agent sends on stdin.
type Input struct {
	SessionID      string          `json:"session_id"`
	TranscriptPath string          `json:"transcript_path,omitempty"`
	Cwd            string          `json:"cwd,omitempty"`
	PermissionMode string          `json:"permission_mode,omitempty"`
	HookEventName  string          `json:"hook_event_name"`
	ToolName       string          `json:"tool_name,omitempty"`
	ToolInput      json.RawMessage `json:"tool_input,omitempty"`
	ToolResponse   json.RawMessage `json:"tool_response,omitempty"`
	ToolUseID      string          `json:"tool_use_id,omitempty"`
	DurationMS     int64           `json:"duration_ms,omitempty"`
	AgentID        string          `json:"agent_id,omitempty"`
	AgentType      string          `json:"agent_type,omitempty"`
}

// Output is what a handler returns. Fields that do not apply to the event are ignored.
type Output struct {
	// PreToolUse
	Decision     string
	Reason       string
	UpdatedInput json.RawMessage
	// PostToolUse (AdditionalContext also for UserPromptSubmit)
	AdditionalContext string
	UpdatedToolOutput json.RawMessage
}

// Handler handles one event. A nil Output means "no opinion".
type Handler func(ctx context.Context, in *Input) (*Output, error)

type entry struct {
	name string
	fn   Handler
}

var (
	mu       sync.Mutex
	handlers = map[string][]entry{}
)

// Register adds a named handler for an event. Handlers run in registration order.
func Register(event, name string, fn Handler) {
	mu.Lock()
	defer mu.Unlock()
	event = strings.ToLower(event)
	handlers[event] = append(handlers[event], entry{name, fn})
}

func registered(event string) []entry {
	mu.Lock()
	defer mu.Unlock()
	return append([]entry(nil), handlers[event]...)
}

// rank orders decisions by Claude Code precedence: deny > defer > ask > allow > none.
func rank(d string) int {
	switch d {
	case DecisionDeny:
		return 4
	case DecisionDefer:
		return 3
	case DecisionAsk:
		return 2
	case DecisionAllow:
		return 1
	}
	return 0
}

// Dispatch runs every handler registered for event and merges their outputs per
// ADR-0009 §4 and §5. It never returns an error: failures become part of the output.
func Dispatch(ctx context.Context, event string, in *Input) *Output {
	return dispatch(ctx, event, in, registered(event))
}

func dispatch(ctx context.Context, event string, in *Input, hs []entry) *Output {
	out := &Output{}
	var reasons, notes []string
	for _, h := range hs {
		if ctx.Err() != nil {
			fail(event, out, &reasons, &notes, h.name, ctx.Err())
			break
		}
		o, err := call(ctx, h.fn, in)
		if err != nil {
			fail(event, out, &reasons, &notes, h.name, err)
			continue
		}
		if o == nil {
			continue
		}
		if err := validate(o); err != nil {
			fail(event, out, &reasons, &notes, h.name, err)
			continue
		}
		switch event {
		case EventPreToolUse:
			if rank(o.Decision) > rank(out.Decision) {
				out.Decision = o.Decision
			}
			if o.Reason != "" {
				reasons = append(reasons, o.Reason)
			}
			if len(o.UpdatedInput) > 0 && len(out.UpdatedInput) == 0 {
				out.UpdatedInput = o.UpdatedInput
				in.ToolInput = o.UpdatedInput // later handlers see the rewrite
			}
		case EventUserPromptSubmit:
			if o.AdditionalContext != "" {
				notes = append(notes, o.AdditionalContext)
			}
		case EventPostToolUse:
			if o.AdditionalContext != "" {
				notes = append(notes, o.AdditionalContext)
			}
			if len(o.UpdatedToolOutput) > 0 {
				out.UpdatedToolOutput = o.UpdatedToolOutput
			}
		}
	}
	out.Reason = strings.Join(reasons, "; ")
	out.AdditionalContext = strings.Join(notes, "\n")
	return out
}

// validate rejects handler output that could fail open: an unknown decision string
// would otherwise rank as "no opinion", and malformed JSON would break Encode.
func validate(o *Output) error {
	if o.Decision != DecisionNone && rank(o.Decision) == 0 {
		return fmt.Errorf("unknown decision %q", o.Decision)
	}
	if len(o.UpdatedInput) > 0 && !json.Valid(o.UpdatedInput) {
		return errors.New("updatedInput is not valid JSON")
	}
	if len(o.UpdatedToolOutput) > 0 && !json.Valid(o.UpdatedToolOutput) {
		return errors.New("updatedToolOutput is not valid JSON")
	}
	return nil
}

// call runs one handler and turns a panic into an error.
func call(ctx context.Context, fn Handler, in *Input) (o *Output, err error) {
	defer func() {
		if r := recover(); r != nil {
			err = fmt.Errorf("panic: %v", r)
		}
	}()
	return fn(ctx, in)
}

func fail(event string, out *Output, reasons, notes *[]string, name string, err error) {
	msg := fmt.Sprintf("swapos hook %s: %v", name, err)
	switch event {
	case EventPreToolUse:
		if rank(DecisionAsk) > rank(out.Decision) {
			out.Decision = DecisionAsk
		}
		*reasons = append(*reasons, msg)
	default:
		*notes = append(*notes, msg)
	}
}

// Encode renders an Output as the Claude Code hook JSON for event.
func Encode(event string, out *Output) ([]byte, error) {
	hso := map[string]any{}
	switch event {
	case EventPreToolUse:
		if out.Decision == DecisionNone && len(out.UpdatedInput) == 0 {
			return []byte("{}"), nil
		}
		hso["hookEventName"] = "PreToolUse"
		if out.Decision != DecisionNone {
			hso["permissionDecision"] = out.Decision
		}
		if out.Reason != "" {
			hso["permissionDecisionReason"] = out.Reason
		}
		if len(out.UpdatedInput) > 0 && out.Decision != DecisionDeny {
			hso["updatedInput"] = out.UpdatedInput
		}
	case EventPostToolUse:
		if out.AdditionalContext == "" && len(out.UpdatedToolOutput) == 0 {
			return []byte("{}"), nil
		}
		hso["hookEventName"] = "PostToolUse"
		if out.AdditionalContext != "" {
			hso["additionalContext"] = out.AdditionalContext
		}
		if len(out.UpdatedToolOutput) > 0 {
			hso["updatedToolOutput"] = out.UpdatedToolOutput
		}
	case EventUserPromptSubmit:
		if out.AdditionalContext == "" {
			return []byte("{}"), nil
		}
		hso["hookEventName"] = "UserPromptSubmit"
		hso["additionalContext"] = out.AdditionalContext
	default:
		return []byte("{}"), nil
	}
	return json.Marshal(map[string]any{"hookSpecificOutput": hso})
}

// DefaultTimeout is the handler budget unless SWAPOS_HOOK_TIMEOUT overrides it.
const DefaultTimeout = 5 * time.Second

// Timeout returns the handler budget from SWAPOS_HOOK_TIMEOUT (a Go duration).
func Timeout() time.Duration {
	if v := os.Getenv("SWAPOS_HOOK_TIMEOUT"); v != "" {
		if d, err := time.ParseDuration(v); err == nil && d > 0 {
			return d
		}
	}
	return DefaultTimeout
}

// maxInput bounds what Run reads from stdin (tool output can be large).
const maxInput = 64 << 20

// Run is the `swapos hook <event>` entrypoint. It always writes one JSON object
// to w and returns nil unless writing itself fails (ADR-0009 §5).
func Run(ctx context.Context, event string, r io.Reader, w io.Writer) error {
	event = strings.ToLower(event)
	ctx, cancel := context.WithTimeout(ctx, Timeout())
	defer cancel()

	var out *Output
	raw, err := io.ReadAll(io.LimitReader(r, maxInput+1))
	switch {
	case err != nil:
		out = failure(event, fmt.Errorf("read input: %w", err))
	case len(raw) > maxInput:
		out = failure(event, errors.New("input larger than 64 MiB"))
	default:
		var in Input
		if err := json.Unmarshal(raw, &in); err != nil {
			out = failure(event, fmt.Errorf("decode input: %w", err))
		} else {
			out = Dispatch(ctx, event, &in)
		}
	}
	b, err := Encode(event, out)
	if err != nil {
		b, _ = Encode(event, failure(event, err))
	}
	_, err = w.Write(append(b, '\n'))
	return err
}

func failure(event string, err error) *Output {
	out := &Output{}
	var reasons, notes []string
	fail(event, out, &reasons, &notes, "input", err)
	out.Reason = strings.Join(reasons, "; ")
	out.AdditionalContext = strings.Join(notes, "\n")
	return out
}
