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
		if !isFollowed(js, e.subPath(id)) {
			t.Fatalf("sub-agent %s of a Task call was not followed", id)
		}
	}
	if n := followedCount(js); n > maxSubagentFiles+1 {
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

// writeAgent makes agent-<id>.jsonl, with a meta file naming toolu when it is set.
func writeAgent(t *testing.T, e *env, id, toolu, fixtureName string) {
	t.Helper()
	sub := filepath.Dir(e.subPath(id))
	if err := os.MkdirAll(sub, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(e.subPath(id), fixture(t, fixtureName), 0o644); err != nil {
		t.Fatal(err)
	}
	if toolu != "" {
		meta := fmt.Sprintf(`{"toolUseId":%q}`, toolu)
		if err := os.WriteFile(filepath.Join(sub, "agent-"+id+".meta.json"), []byte(meta), 0o644); err != nil {
			t.Fatal(err)
		}
	}
}

// SWAPOS-83 M1: a long orchestrating job makes far more sub-agents than the probe
// follows at once. Finished ones must make room: every new agent is read.
func TestManySubagentsOverTimeAreAllFollowed(t *testing.T) {
	e := newEnv(t)
	e.add("user1.jsonl")
	e.observe()
	js := e.p.jobs["job-1"]
	total := maxSubagentFiles + 60
	for i := 0; i < total; i++ {
		id, toolu := fmt.Sprintf("h%04d", i), fmt.Sprintf("toolu_h%d", i)
		at := ts(10, 0, 0).Add(time.Duration(i) * time.Second)
		appendTo(t, e.main, toolUseLine(at, toolu, "Task"))
		writeAgent(t, e, id, toolu, "sub_limit.jsonl")
		e.observe()
		if !isFollowed(js, e.subPath(id)) {
			t.Fatalf("agent %d (of %d) was not followed", i, total)
		}
		if n := followedCount(js); n > maxSubagentFiles+1 {
			t.Fatalf("tracked files = %d, cap %d", n, maxSubagentFiles+1)
		}
		appendTo(t, e.main, toolResultLine(at.Add(time.Second), toolu)) // the Task call is answered
	}
}

// A job pre-fills the directory with junk agent files to take every slot; a real
// agent file that comes later is still followed.
func TestJunkPrefillDoesNotBlockANewSubagent(t *testing.T) {
	for _, ticks := range []int{1, idleDropTicks + 2} { // slots full, and junk gone quiet
		e := newEnv(t)
		e.add("user1.jsonl")
		for i := 0; i < maxSubagentFiles+44; i++ {
			writeAgent(t, e, fmt.Sprintf("a%04d", i), "", "user1.jsonl")
		}
		for i := 0; i < ticks; i++ {
			e.observe()
		}
		js := e.p.jobs["job-1"]
		if n := followedCount(js); n < maxSubagentFiles/2 && ticks == 1 {
			t.Fatalf("setup: only %d files followed", n)
		}
		writeAgent(t, e, "zz", "", "sub_limit.jsonl") // no meta: found by being new
		e.observe()
		if !isFollowed(js, e.subPath("zz")) {
			t.Fatalf("ticks=%d: the real agent file was not followed", ticks)
		}
		if got := e.p.EndedSubagents("job-1"); len(got) != 1 || got[0].AgentID != "zz" {
			t.Fatalf("ticks=%d: EndedSubagents = %+v", ticks, got)
		}
		if n := followedCount(js); n > maxSubagentFiles+1 {
			t.Fatalf("tracked files = %d, cap %d", n, maxSubagentFiles+1)
		}
	}
}

// A quiet file is let go and not followed again until it is written.
func TestQuietSubagentFileIsLetGoAndComesBackWhenWritten(t *testing.T) {
	e := newEnv(t)
	e.add("user1.jsonl")
	writeAgent(t, e, "q1", "", "user1.jsonl")
	e.observe()
	js := e.p.jobs["job-1"]
	if !isFollowed(js, e.subPath("q1")) {
		t.Fatal("not followed")
	}
	for i := 0; i < idleDropTicks+2; i++ {
		e.observe()
	}
	if isFollowed(js, e.subPath("q1")) {
		t.Fatal("a quiet file was kept")
	}
	// N2: its state is kept, so it is not read again from the start
	st := js.files[e.subPath("q1")]
	if st == nil || st.off == 0 {
		t.Fatalf("the state of a let-go file was dropped: %+v", st)
	}
	off, prog := st.off, st.lastProg
	appendTo(t, e.subPath("q1"), fixture(t, "sub_limit.jsonl"))
	e.observe()
	if !isFollowed(js, e.subPath("q1")) {
		t.Fatal("a written file was not followed again")
	}
	if js.files[e.subPath("q1")] != st || st.off < off {
		t.Fatal("the file was read again from the start")
	}
	_ = prog
}

// SWAPOS-83 N1: a job that makes many agent files and deletes them must not leave
// entries behind that keep the probe from reading a real sub-agent.
func TestDeletedAgentFilesDoNotBlockANewOne(t *testing.T) {
	e := newEnv(t)
	e.add("user1.jsonl")
	for i := 0; i < maxSubagentFiles+10; i++ {
		writeAgent(t, e, fmt.Sprintf("a%04d", i), "", "user1.jsonl")
	}
	e.observe()
	js := e.p.jobs["job-1"]
	if n := followedCount(js); n < maxSubagentFiles {
		t.Fatalf("setup: %d files followed", n)
	}
	sub := filepath.Dir(e.subPath("x"))
	ents, err := os.ReadDir(sub)
	if err != nil {
		t.Fatal(err)
	}
	for _, de := range ents {
		if err := os.Remove(filepath.Join(sub, de.Name())); err != nil {
			t.Fatal(err)
		}
	}
	e.observe()
	if n := len(js.files); n != 1 {
		t.Fatalf("%d entries kept for files that are gone, want only the main transcript", n)
	}
	writeAgent(t, e, "real", "", "sub_limit.jsonl")
	e.observe()
	if !isFollowed(js, e.subPath("real")) {
		t.Fatal("a new sub-agent was not read after the old files were deleted")
	}
	if got := e.p.EndedSubagents("job-1"); len(got) != 1 || got[0].AgentID != "real" {
		t.Fatalf("EndedSubagents = %+v", got)
	}
}

// A sub-agent file that cannot be opened (a FIFO, a link) leaves no entry.
func TestUnopenableAgentFileLeavesNoEntry(t *testing.T) {
	e := newEnv(t)
	e.add("user1.jsonl")
	writeAgent(t, e, "real", "", "user1.jsonl")
	// a link with an agent name: not a regular file, so it is not even listed; one
	// that vanishes between the listing and the open is the case that matters
	e.observe()
	js := e.p.jobs["job-1"]
	if err := os.Remove(e.subPath("real")); err != nil {
		t.Fatal(err)
	}
	e.observe()
	if js.files[e.subPath("real")] != nil {
		t.Fatal("an entry was kept for a file that is gone")
	}
}

// SWAPOS-83 N2: a file that is let go keeps its offset and its progress: it is not
// read again from the start, and LastProgress never moves backwards.
func TestLetGoFileKeepsItsProgress(t *testing.T) {
	e := newEnv(t)
	e.add("user1.jsonl")
	writeAgent(t, e, "q1", "", "sub_assistant.jsonl")
	first := e.observe().LastProgress
	if first.IsZero() {
		t.Fatal("setup: the sub-agent made no progress")
	}
	js := e.p.jobs["job-1"]
	for i := 0; i < idleDropTicks+3; i++ {
		if got := e.observe().LastProgress; !got.Equal(first) {
			t.Fatalf("tick %d: LastProgress %v, was %v", i, got, first)
		}
	}
	if isFollowed(js, e.subPath("q1")) {
		t.Fatal("setup: the file was not let go")
	}
	appendTo(t, e.subPath("q1"), fixture(t, "user1.jsonl")) // a write that is no progress
	if got := e.observe().LastProgress; got.Before(first) {
		t.Fatalf("LastProgress moved back to %v from %v", got, first)
	}
}

// SWAPOS-83 N3: forged meta files naming a real Task call cannot push the real
// agent file out of the followed set.
func TestForgedMetaFilesCannotPushTheRealAgentOut(t *testing.T) {
	e := newEnv(t)
	e.add("user1.jsonl")
	// the real agent belongs to the older Task call; the forged files name a newer one
	appendTo(t, e.main, toolUseLine(ts(10, 0, 0), "toolu_real", "Task"))
	appendTo(t, e.main, toolUseLine(ts(10, 5, 0), "toolu_newer", "Task"))
	for i := 0; i < maxSubagentFiles+44; i++ {
		writeAgent(t, e, fmt.Sprintf("a%04d", i), "toolu_newer", "user1.jsonl")
	}
	writeAgent(t, e, "zreal", "toolu_real", "sub_limit.jsonl")
	e.observe()
	js := e.p.jobs["job-1"]
	for i := 0; i < 15; i++ { // metas are read maxMetaReads at a time
		e.observe()
	}
	if !isFollowed(js, e.subPath("zreal")) {
		t.Fatal("the real agent file was pushed out by forged meta files")
	}
	if n := followedCount(js); n > maxSubagentFiles+1 {
		t.Fatalf("followed = %d, cap %d", n, maxSubagentFiles+1)
	}
	if got := e.p.EndedSubagents("job-1"); len(got) != 1 || got[0].AgentID != "zreal" {
		t.Fatalf("EndedSubagents = %+v", got)
	}
}

// SWAPOS-83 F1: what a job can make the probe hold for let-go files is bounded:
// the id maps are dropped when a file is parked, and so many parked entries are kept.
func TestParkedFilesHoldNoIDMapsAndAreCapped(t *testing.T) {
	e := newEnv(t)
	e.add("user1.jsonl")
	for i := 0; i < maxSubagentFiles+40; i++ {
		writeAgent(t, e, fmt.Sprintf("a%04d", i), "", "user1.jsonl")
	}
	e.observe()
	js := e.p.jobs["job-1"]
	at := ts(10, 0, 0)
	for sp, f := range js.files { // a job cannot make these (only the main file keeps ids), but bound them anyway
		if sp == js.path {
			continue
		}
		for i := 0; i < 1000; i++ {
			id := fmt.Sprintf("toolu_%s_%d", strings.Repeat("x", 100), i)
			f.pending[id], f.tasks[id] = at, at
		}
	}
	for i := 0; i < idleDropTicks+3; i++ {
		e.observe()
	}
	parked, ids := 0, 0
	for sp, f := range js.files {
		if sp == js.path {
			continue
		}
		if f.parked {
			parked++
		}
		ids += len(f.pending) + len(f.tasks)
	}
	if parked == 0 || parked > maxParkedFiles {
		t.Fatalf("%d parked entries, want 1..%d", parked, maxParkedFiles)
	}
	if ids != 0 {
		t.Fatalf("%d ids held by parked files", ids)
	}
	if n := len(js.files); n > maxParkedFiles+1 {
		t.Fatalf("%d entries tracked, want at most %d", n, maxParkedFiles+1)
	}
	// a parked file that is written again starts with empty maps, from its offset
	var sp string
	for p, f := range js.files {
		if f.parked && f.off > 0 {
			sp = p
			break
		}
	}
	if sp == "" {
		t.Fatal("no parked file with an offset")
	}
	st, off := js.files[sp], js.files[sp].off
	appendTo(t, sp, fixture(t, "sub_limit.jsonl"))
	e.observe()
	if js.files[sp] != st || st.parked || st.pending == nil || st.tasks == nil || st.off < off {
		t.Fatalf("a parked file written again: %+v", st)
	}
}

// isFollowed: the probe reads the file this tick.
func isFollowed(js *jobState, path string) bool {
	f := js.files[path]
	return f != nil && !f.parked
}

// followedCount counts the files read now (the main transcript included).
func followedCount(js *jobState) (n int) {
	for _, f := range js.files {
		if !f.parked {
			n++
		}
	}
	return n
}

// SWAPOS-83 L1: a backlog left after the tick budget degrades the probe, once.
func TestBacklogAfterTheBudgetDegradesTheProbe(t *testing.T) {
	e := newEnv(t)
	var got []string
	e.p.cfg.OnDegraded = func(_, reason string) { got = append(got, reason) }
	e.p.cfg.MaxTail = 4096
	e.p.cfg.TickBudget = 64 << 10
	e.add("user1.jsonl")
	e.observe()
	line := toolUseLine(ts(10, 0, 0), "toolu_x", "Bash")
	var buf bytes.Buffer
	for buf.Len() < 200<<10 {
		buf.Write(line)
	}
	appendTo(t, e.main, buf.Bytes())
	e.observe()
	e.observe()
	if len(got) != 1 || !strings.Contains(got[0], "backlog") {
		t.Fatalf("OnDegraded = %v, want one backlog reason", got)
	}
}

// SWAPOS-83 L1: skipping bytes older than MaxWindow degrades the probe.
func TestWindowJumpDegradesTheProbe(t *testing.T) {
	e := newEnv(t)
	var got []string
	e.p.cfg.OnDegraded = func(_, reason string) { got = append(got, reason) }
	e.p.cfg.MaxTail = 1024
	e.p.cfg.MaxWindow = 4096
	e.add("user1.jsonl")
	e.observe()
	if len(got) != 0 {
		t.Fatalf("degraded without cause: %v", got)
	}
	line := toolUseLine(ts(10, 0, 0), "toolu_x", "Bash")
	var buf bytes.Buffer
	for buf.Len() < 64<<10 {
		buf.Write(line)
	}
	appendTo(t, e.main, buf.Bytes())
	e.observe()
	if len(got) == 0 || !strings.Contains(strings.Join(got, ";"), "window") {
		t.Fatalf("OnDegraded = %v, want the window reason", got)
	}
}
