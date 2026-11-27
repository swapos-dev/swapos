package claude

import (
	"bytes"
	"encoding/json"
	"errors"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
)

// entry is the subset of a transcript line the probe looks at. Fields whose
// type varies between Claude Code versions are kept raw and decoded leniently.
type entry struct {
	Type           string          `json:"type"`
	IsSidechain    bool            `json:"isSidechain"`
	Timestamp      string          `json:"timestamp"`
	IsAPIError     bool            `json:"isApiErrorMessage"`
	Error          json.RawMessage `json:"error"`
	APIError       json.RawMessage `json:"apiError"`
	APIErrorStatus json.RawMessage `json:"apiErrorStatus"`
	QuotaLimits    *struct {
		ResetsAt json.RawMessage `json:"resetsAt"`
	} `json:"quotaLimits"`
	APIErrorParams *struct {
		RateLimitInfo *struct {
			ResetsAt json.RawMessage `json:"resetsAt"`
		} `json:"rate_limit_info"`
	} `json:"apiErrorParams"`
	Message *struct {
		Model   string          `json:"model"`
		Content json.RawMessage `json:"content"`
		Usage   *usageFields    `json:"usage"`
	} `json:"message"`
}

// usageFields is message.usage of an assistant entry.
type usageFields struct {
	InputTokens              int64 `json:"input_tokens"`
	CacheCreationInputTokens int64 `json:"cache_creation_input_tokens"`
	CacheReadInputTokens     int64 `json:"cache_read_input_tokens"`
	OutputTokens             int64 `json:"output_tokens"`
}

func (u *usageFields) total() int64 {
	if u == nil {
		return 0
	}
	return u.InputTokens + u.CacheCreationInputTokens + u.CacheReadInputTokens + u.OutputTokens
}

// contextTokens returns the context size reported by a main-chain assistant
// entry, or 0 when the entry carries no usable usage (user entries, sidechain
// entries, synthetic API-error messages).
func (e *entry) contextTokens() int64 {
	if e.Type != "assistant" || e.IsSidechain || e.Message == nil || e.Message.Model == "<synthetic>" {
		return 0
	}
	return e.Message.Usage.total()
}

type block struct {
	Type      string          `json:"type"`
	ID        string          `json:"id"`
	ToolUseID string          `json:"tool_use_id"`
	Text      string          `json:"text"`
	Name      string          `json:"name"`
	Input     json.RawMessage `json:"input"`
	Content   json.RawMessage `json:"content"` // of a tool_result
}

// interruptedPrefixes start the text recorded in place of the result of a tool
// call whose run was stopped; a resume writes it.
var interruptedPrefixes = []string{"[Tool call interrupted", "[Request interrupted"}

// interrupted reports whether a tool_result is such a placeholder.
func (b *block) interrupted() bool {
	text := rawString(b.Content)
	if text == "" {
		var parts []struct {
			Text string `json:"text"`
		}
		_ = json.Unmarshal(b.Content, &parts) // partial results are fine
		if len(parts) > 0 {
			text = parts[0].Text
		}
	}
	return slices.ContainsFunc(interruptedPrefixes, func(p string) bool { return strings.HasPrefix(text, p) })
}

// isAgentOutput reports whether a user or assistant entry shows the agent
// working: an answer of a real model, or the result of a tool that ran. Prompts
// (those sent on resume and nudge included), meta and synthetic messages, API
// errors and interrupted-call placeholders do not: a mere launch writes them.
func (e *entry) isAgentOutput() bool {
	switch e.Type {
	case "assistant":
		return !e.IsAPIError && !e.isLimit() && (e.Message == nil || e.Message.Model != "<synthetic>")
	case "user":
		blocks, _ := e.content()
		return slices.ContainsFunc(blocks, func(b block) bool { return b.Type == "tool_result" && !b.interrupted() })
	}
	return false
}

// parseEntry decodes one line. Type mismatches in single fields are tolerated;
// only syntactically broken JSON is rejected.
func parseEntry(line []byte) (entry, bool) {
	var e entry
	err := json.Unmarshal(line, &e)
	var ute *json.UnmarshalTypeError
	if err != nil && !errors.As(err, &ute) {
		return entry{}, false
	}
	return e, true
}

func rawString(r json.RawMessage) string {
	var s string
	if len(r) == 0 || json.Unmarshal(r, &s) != nil {
		return ""
	}
	return s
}

func rawNum(r json.RawMessage) (float64, bool) {
	var f float64
	if len(r) == 0 || json.Unmarshal(r, &f) != nil {
		return 0, false
	}
	return f, true
}

func (e *entry) time() (time.Time, bool) {
	t, err := time.Parse(time.RFC3339, e.Timestamp)
	return t, err == nil
}

// content returns the content blocks and the concatenated text of a message.
func (e *entry) content() ([]block, string) {
	if e.Message == nil {
		return nil, ""
	}
	raw := bytes.TrimSpace(e.Message.Content)
	if len(raw) == 0 {
		return nil, ""
	}
	if raw[0] == '"' {
		return nil, rawString(raw)
	}
	var bs []block
	_ = json.Unmarshal(raw, &bs) // partial results are fine
	var sb strings.Builder
	for _, b := range bs {
		if b.Type == "text" {
			sb.WriteString(b.Text)
			sb.WriteByte('\n')
		}
	}
	return bs, sb.String()
}

// isLimit reports whether the entry is a usage-limit refusal.
func (e *entry) isLimit() bool {
	if e.IsAPIError && rawString(e.Error) == "rate_limit" {
		return true
	}
	if rawString(e.APIError) == "usage_limit_reached" {
		return true
	}
	if n, ok := rawNum(e.APIErrorStatus); ok && n == 429 {
		return true
	}
	return false
}

// resetsAt returns the structured reset time (Unix seconds), if present.
func (e *entry) resetsAt() (time.Time, bool) {
	var raws []json.RawMessage
	if e.QuotaLimits != nil {
		raws = append(raws, e.QuotaLimits.ResetsAt)
	}
	if e.APIErrorParams != nil && e.APIErrorParams.RateLimitInfo != nil {
		raws = append(raws, e.APIErrorParams.RateLimitInfo.ResetsAt)
	}
	for _, r := range raws {
		if n, ok := rawNum(r); ok && n > 0 {
			return time.Unix(int64(n), 0).UTC(), true
		}
	}
	return time.Time{}, false
}

var resetRe = regexp.MustCompile(`(?i)resets\s+(?:([a-z]{3,9})\.?\s+(\d{1,2}),?\s+)?(\d{1,2})(?::(\d{2}))?\s*([ap])\.?m\.?\s*\(([^)]+)\)`)

var months = map[string]time.Month{
	"jan": time.January, "feb": time.February, "mar": time.March, "apr": time.April,
	"may": time.May, "jun": time.June, "jul": time.July, "aug": time.August,
	"sep": time.September, "oct": time.October, "nov": time.November, "dec": time.December,
}

// parseResetText extracts the reset time from the human limit message, e.g.
// "You've hit your limit · resets 6:40am (UTC)" or "... resets Nov 27, 6am (UTC)".
// It returns the next occurrence strictly after `after`.
func parseResetText(text string, after time.Time) (time.Time, bool) {
	m := resetRe.FindStringSubmatch(text)
	if m == nil {
		return time.Time{}, false
	}
	loc, err := time.LoadLocation(strings.TrimSpace(m[6]))
	if err != nil {
		return time.Time{}, false
	}
	hour, _ := strconv.Atoi(m[3])
	min := 0
	if m[4] != "" {
		min, _ = strconv.Atoi(m[4])
	}
	if hour < 1 || hour > 12 || min > 59 {
		return time.Time{}, false
	}
	hour %= 12
	if strings.EqualFold(m[5], "p") {
		hour += 12
	}
	a := after.In(loc)
	if m[1] != "" {
		mon, ok := months[strings.ToLower(m[1][:3])]
		if !ok {
			return time.Time{}, false
		}
		day, _ := strconv.Atoi(m[2])
		t := time.Date(a.Year(), mon, day, hour, min, 0, 0, loc)
		if !t.After(after) {
			t = time.Date(a.Year()+1, mon, day, hour, min, 0, 0, loc)
		}
		return t.UTC(), true
	}
	t := time.Date(a.Year(), a.Month(), a.Day(), hour, min, 0, 0, loc)
	if !t.After(after) {
		t = time.Date(a.Year(), a.Month(), a.Day()+1, hour, min, 0, 0, loc)
	}
	return t.UTC(), true
}
