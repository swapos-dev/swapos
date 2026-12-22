package claude

import (
	"bytes"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// toolUseLine is an assistant entry with one tool_use block.
func toolUseLine(at time.Time, id, name string) []byte {
	return []byte(fmt.Sprintf(`{"type":"assistant","timestamp":%q,"message":{"role":"assistant","model":"test-model","content":[{"type":"tool_use","id":%q,"name":%q,"input":{}}]}}`+"\n",
		at.Format(time.RFC3339), id, name))
}

func toolResultLine(at time.Time, id string) []byte {
	return []byte(fmt.Sprintf(`{"type":"user","timestamp":%q,"message":{"role":"user","content":[{"type":"tool_result","tool_use_id":%q,"content":"ok"}]}}`+"\n",
		at.Format(time.RFC3339), id))
}

// SWAPOS-83 P2: a job can open tool calls without end and with ids of any length.
func TestPendingToolCallsAreBoundedAndDegrade(t *testing.T) {
	e := newEnv(t)
	var degraded []string
	e.p.cfg.OnDegraded = func(job, reason string) { degraded = append(degraded, job+": "+reason) }
	at := ts(10, 0, 0)
	var buf bytes.Buffer
	buf.Write(toolUseLine(at, "toolu_real", "Bash")) // the healthy call comes first
	for i := 0; i < maxPending+100; i++ {
		buf.Write(toolUseLine(at.Add(time.Second), fmt.Sprintf("toolu_flood_%d", i), "Bash"))
	}
	buf.Write(toolUseLine(at.Add(time.Second), strings.Repeat("x", maxToolUseIDLen+1), "Bash"))
	appendTo(t, e.main, buf.Bytes())

	o := e.observe()
	js := e.p.jobs["job-1"]
	if n := len(js.files[e.main].pending); n > maxPending {
		t.Fatalf("pending = %d, cap %d", n, maxPending)
	}
	for id := range js.files[e.main].pending {
		if len(id) > maxToolUseIDLen {
			t.Fatalf("an id of %d bytes was kept", len(id))
		}
	}
	if !o.ToolRunning || !o.ToolStartedAt.Equal(at) {
		t.Fatalf("the healthy call must still be seen: %+v", o)
	}
	if got := e.p.Degraded("job-1"); len(got) != 1 {
		t.Fatalf("Degraded = %v, want one reason", got)
	}
	if len(degraded) != 1 || !strings.HasPrefix(degraded[0], "job-1: ") {
		t.Fatalf("OnDegraded = %v, want one call", degraded)
	}
	e.observe() // told once, not every tick
	if len(degraded) != 1 {
		t.Fatalf("OnDegraded called again: %v", degraded)
	}
	// the job is not failed for it: its calls still end normally
	appendTo(t, e.main, toolResultLine(at.Add(time.Minute), "toolu_real"))
	e.observe()
	if _, ok := js.files[e.main].pending["toolu_real"]; ok {
		t.Fatal("a result did not close its call")
	}
}

func TestHealthyJobIsNotDegraded(t *testing.T) {
	e := newEnv(t)
	e.add("tool_use.jsonl", "tool_result.jsonl")
	e.observe()
	if got := e.p.Degraded("job-1"); len(got) != 0 {
		t.Fatalf("Degraded = %v", got)
	}
	if got := e.p.Degraded("nobody"); got != nil {
		t.Fatalf("Degraded of an unknown job = %v", got)
	}
}

// Sub-agent files keep no pending calls: only the main transcript's count.
func TestSubagentToolCallsAreNotKept(t *testing.T) {
	e := newEnv(t)
	e.add("user1.jsonl")
	appendTo(t, e.subPath("a1"), toolUseLine(ts(10, 0, 0), "toolu_sub", "Bash"))
	e.observe()
	if n := len(e.p.jobs["job-1"].files[e.subPath("a1")].pending); n != 0 {
		t.Fatalf("sub-agent pending = %d", n)
	}
}

// SWAPOS-83 P3: a job with a big backlog is read in slices of the tick budget.
func TestTickBudgetSlicesALargeTranscript(t *testing.T) {
	e := newEnv(t)
	e.p.cfg.MaxTail = 4096
	e.p.cfg.TickBudget = 64 << 10 // main gets three quarters: 48 KiB
	line := toolUseLine(ts(10, 0, 0), "toolu_x", "Bash")
	var buf bytes.Buffer
	for buf.Len() < 400<<10 {
		buf.Write(line)
	}
	e.add("user1.jsonl")
	e.observe() // the file is known; what is appended now is a backlog, not a first sight
	appendTo(t, e.main, buf.Bytes())
	size := e.p.jobs["job-1"].files[e.main].off + int64(buf.Len())

	var prev int64
	ticks := 0
	for ; ticks < 100; ticks++ {
		e.observe()
		off := e.p.jobs["job-1"].files[e.main].off
		if off-prev > 48<<10+int64(e.p.cfg.MaxTail) {
			t.Fatalf("tick %d read %d bytes, budget 48 KiB (+ one chunk)", ticks, off-prev)
		}
		if off == prev && off != size {
			t.Fatalf("no progress at tick %d (offset %d of %d)", ticks, off, size)
		}
		prev = off
		if off == size {
			break
		}
	}
	if ticks < 2 || prev != size {
		t.Fatalf("read in %d ticks, offset %d of %d: the budget did not slice the read", ticks+1, prev, size)
	}
}

// A job whose main transcript uses the whole budget does not starve its sub-agents.
func TestTickBudgetLeavesRoomForSubagents(t *testing.T) {
	e := newEnv(t)
	e.p.cfg.MaxTail = 4096
	e.p.cfg.TickBudget = 64 << 10
	line := toolUseLine(ts(10, 0, 0), "toolu_x", "Bash")
	var buf bytes.Buffer
	for buf.Len() < 400<<10 {
		buf.Write(line)
	}
	e.add("user1.jsonl")
	e.observe()
	appendTo(t, e.main, buf.Bytes())
	e.addSub("a1", "sub_limit.jsonl")
	e.observe()
	if off := e.p.jobs["job-1"].files[e.subPath("a1")].off; off == 0 {
		t.Fatal("the sub-agent file got no share of the budget")
	}
}

// SWAPOS-75 d: Task tool calls are mapped to agent files by the meta file's
// toolUseId, so a parent's sub-agent is followed however many other agent files
// the job made, and wherever its name sorts.
func TestSubagentsAreFoundByTheirTaskCall(t *testing.T) {
	e := newEnv(t)
	sub := filepath.Dir(e.subPath("x"))
	if err := os.MkdirAll(sub, 0o755); err != nil {
		t.Fatal(err)
	}
	// 300 agent files with no relation to a Task call, sorting first
	for i := 0; i < maxSubagentFiles+44; i++ {
		if err := os.WriteFile(e.subPath(fmt.Sprintf("a%04d", i)), fixture(t, "user1.jsonl"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	// the parent's two sub-agents sort last; one of them hit a limit
	for _, a := range []struct{ id, toolu string }{{"zz1", "toolu_task_1"}, {"zz2", "toolu_task_2"}} {
		if err := os.WriteFile(e.subPath(a.id), fixture(t, "sub_limit.jsonl"), 0o644); err != nil {
			t.Fatal(err)
		}
		meta := fmt.Sprintf(`{"agentType":"general","toolUseId":%q}`, a.toolu)
		if err := os.WriteFile(filepath.Join(sub, "agent-"+a.id+".meta.json"), []byte(meta), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	var main bytes.Buffer
	main.Write(toolUseLine(ts(10, 0, 0), "toolu_task_1", "Task"))
	main.Write(toolUseLine(ts(10, 1, 0), "toolu_task_2", "Task"))
	appendTo(t, e.main, main.Bytes())

	e.observe()
	js := e.p.jobs["job-1"]
	for _, id := range []string{"zz1", "zz2"} {
		if js.files[e.subPath(id)] == nil {
			t.Fatalf("sub-agent %s of a Task call was not followed", id)
		}
	}
	if n := len(js.files); n > maxSubagentFiles+1 {
		t.Fatalf("tracked files = %d, cap %d", n, maxSubagentFiles+1)
	}
	got := e.p.EndedSubagents("job-1")
	if len(got) == 0 || got[len(got)-1].ToolUseID == "" {
		t.Fatalf("EndedSubagents = %+v, want the tool_use ids of the mapped agents", got)
	}
}

// Meta files are read a few per tick and remembered, not opened every tick.
func TestSubagentMetaIsReadOnceAndBounded(t *testing.T) {
	e := newEnv(t)
	e.add("user1.jsonl")
	sub := filepath.Dir(e.subPath("x"))
	if err := os.MkdirAll(sub, 0o755); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 100; i++ {
		id := fmt.Sprintf("m%03d", i)
		if err := os.WriteFile(e.subPath(id), fixture(t, "user1.jsonl"), 0o644); err != nil {
			t.Fatal(err)
		}
		meta := fmt.Sprintf(`{"toolUseId":"toolu_%d"}`, i)
		if err := os.WriteFile(filepath.Join(sub, "agent-"+id+".meta.json"), []byte(meta), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	e.observe()
	js := e.p.jobs["job-1"]
	mapped := func() (n int) {
		for _, a := range js.agents {
			if a.toolUseID != "" {
				n++
			}
		}
		return
	}
	if n := mapped(); n != maxMetaReads {
		t.Fatalf("after one tick %d metas were read, want %d", n, maxMetaReads)
	}
	for i := 0; i < 4; i++ {
		e.observe()
	}
	if n := mapped(); n != 100 {
		t.Fatalf("after five ticks %d of 100 metas were read", n)
	}
}
