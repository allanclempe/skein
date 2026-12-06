package cli

import (
	"bytes"
	"database/sql"
	"encoding/json"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	_ "modernc.org/sqlite"

	"github.com/allanclempe/skein/internal/event"
	"github.com/allanclempe/skein/internal/live"
	"github.com/allanclempe/skein/internal/scanner/agy"
	"github.com/allanclempe/skein/internal/task"
)

func writeAgyTestApp(t *testing.T, id, cwd, branch string, lines []string) (appDir, brainDir, transcriptPath string) {
	t.Helper()
	appDir = t.TempDir()
	brainDir = filepath.Join(appDir, "brain")
	logsDir := filepath.Join(brainDir, id, ".system_generated", "logs")
	if err := os.MkdirAll(logsDir, 0o755); err != nil {
		t.Fatal(err)
	}
	transcriptPath = filepath.Join(logsDir, agy.FullTranscript)
	var data []byte
	for _, l := range lines {
		data = append(data, l...)
		data = append(data, '\n')
	}
	if err := os.WriteFile(transcriptPath, data, 0o644); err != nil {
		t.Fatal(err)
	}
	// Create conversation_summaries.db with workspace URI and branch.
	u := url.URL{Scheme: "file", Path: filepath.ToSlash(filepath.Join(appDir, agy.SummariesFile))}
	db, err := sql.Open("sqlite", u.String())
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec(`CREATE TABLE conversation_summaries (conversation_id text PRIMARY KEY, title text NOT NULL DEFAULT '', workspace_uris text NOT NULL, parent_conversation_id text NOT NULL DEFAULT '', raw_summary blob)`); err != nil {
		t.Fatal(err)
	}
	uris, _ := json.Marshal([]string{"file://" + filepath.ToSlash(cwd)})
	raw := encodeAgyWorkspaceSummary("file://"+filepath.ToSlash(cwd), branch)
	if _, err := db.Exec(`INSERT INTO conversation_summaries VALUES (?, ?, ?, '', ?)`, id, "Agy CLI work", string(uris), raw); err != nil {
		t.Fatal(err)
	}
	return appDir, brainDir, transcriptPath
}

func encodeAgyWorkspaceSummary(uri, branch string) []byte {
	var b []byte
	varint := func(dst *[]byte, v uint64) {
		for v >= 0x80 {
			*dst = append(*dst, byte(v)|0x80)
			v >>= 7
		}
		*dst = append(*dst, byte(v))
	}
	strField := func(dst *[]byte, num uint64, s string) {
		if s == "" {
			return
		}
		varint(dst, num<<3|2)
		varint(dst, uint64(len(s)))
		*dst = append(*dst, s...)
	}
	var ws []byte
	strField(&ws, 1, uri)
	strField(&ws, 4, branch)
	varint(&b, 9<<3|2)
	varint(&b, uint64(len(ws)))
	b = append(b, ws...)
	return b
}

func TestAgyEndToEndCommands(t *testing.T) {
	home := t.TempDir()
	runtimeDir := t.TempDir()
	t.Setenv(live.EnvRuntimeDir, runtimeDir)
	t.Setenv("AGY_CONVERSATION_ID", "")
	t.Setenv("CLAUDE_CODE_SESSION_ID", "")
	t.Setenv("CODEX_THREAD_ID", "")
	t.Setenv("SKEIN_SESSION", "")
	t.Setenv("SKEIN_HARNESS", "")
	t.Setenv("TMUX_PANE", "")

	run := func(args ...string) (int, string, string) {
		t.Helper()
		var out, errBuf bytes.Buffer
		full := append([]string{"--home", home}, args...)
		code := Execute(full, &out, &errBuf, "test")
		return code, out.String(), errBuf.String()
	}

	if code, _, errOut := run("init", "--device", "laptop"); code != 0 {
		t.Fatalf("init failed (%d): %s", code, errOut)
	}

	cwd := t.TempDir()
	lines := []string{
		`{"step_index":0,"source":"USER_EXPLICIT","type":"USER_INPUT","status":"DONE","created_at":"2026-12-05T10:00:00Z","content":"<USER_REQUEST>\nRefactor payment webhook retry logic\n</USER_REQUEST>"}`,
		`{"step_index":1,"source":"MODEL","type":"PLANNER_RESPONSE","status":"DONE","created_at":"2026-12-05T10:00:10Z","model":"gemini-2.5-pro-high","input_tokens":10000,"cache_read_tokens":0,"output_tokens":2000,"content":"Updated webhook retries."}`,
		`{"step_index":2,"source":"USER_EXPLICIT","type":"USER_INPUT","status":"DONE","created_at":"2026-12-05T10:30:00Z","content":"<USER_REQUEST>\nSwitch to billing invoice export\n</USER_REQUEST>"}`,
		`{"step_index":3,"source":"MODEL","type":"PLANNER_RESPONSE","status":"DONE","created_at":"2026-12-05T10:30:15Z","model":"gemini-2.5-pro-medium","input_tokens":5000,"cache_read_tokens":1000,"output_tokens":1000,"content":"Added CSV export."}`,
	}
	_, brainDir, transcriptPath := writeAgyTestApp(t, "agy-e2e-1", cwd, "feat/webhooks", lines)

	// 1. skein scan --source agy
	code, out, errOut := run("scan", "--source", "agy", "--path", brainDir)
	if code != 0 || !strings.Contains(out, "agy:") || !strings.Contains(out, "1 thread.seen") {
		t.Fatalf("scan = (%d) %q / %q", code, out, errOut)
	}

	// 2. skein find locates the agy session by local prompt text and gives safe resume command.
	code, out, errOut = run("find", "webhook", "--harness", "agy", "--json")
	if code != 0 {
		t.Fatalf("find failed (%d): %s", code, errOut)
	}
	if !strings.Contains(out, "agy-e2e-1") || !strings.Contains(out, "agy --conversation agy-e2e-1") {
		t.Fatalf("find output = %s", out)
	}

	// 3. skein thread turns lists both user turns with timestamps.
	code, out, errOut = run("thread", "turns", "agy-e2e-1", "--harness", "agy", "--json")
	if code != 0 {
		t.Fatalf("thread turns failed (%d): %s", code, errOut)
	}
	if !strings.Contains(out, "Refactor payment webhook retry logic") || !strings.Contains(out, "Switch to billing invoice export") {
		t.Fatalf("thread turns output = %s", out)
	}

	// 4. Create two tasks and split the agy session at turn 2.
	code, out, errOut = run("new", "Webhook retries", "--json")
	if code != 0 {
		t.Fatalf("new task 1 failed (%d): %s", code, errOut)
	}
	var task1 task.Task
	if err := json.Unmarshal([]byte(out), &task1); err != nil {
		t.Fatal(err)
	}
	code, out, errOut = run("new", "Invoice export", "--json")
	if code != 0 {
		t.Fatalf("new task 2 failed (%d): %s", code, errOut)
	}
	var task2 task.Task
	if err := json.Unmarshal([]byte(out), &task2); err != nil {
		t.Fatal(err)
	}

	// Move agy session onto task 1, then split turn 2 onto task 2.
	if code, _, errOut := run("thread", "move", "agy-e2e-1", task1.ShortID, "--harness", "agy"); code != 0 {
		t.Fatalf("thread move failed (%d): %s", code, errOut)
	}
	if code, _, errOut := run("thread", "split", "agy-e2e-1", task2.ShortID, "--at", "2", "--harness", "agy"); code != 0 {
		t.Fatalf("thread split failed (%d): %s", code, errOut)
	}
	// Re-scan to materialize split usage across both tasks.
	if code, _, errOut := run("scan", "--source", "agy", "--path", brainDir); code != 0 {
		t.Fatalf("re-scan failed (%d): %s", code, errOut)
	}

	// 5. skein cost reconciles all three buckets with Gemini thinking-level pricing.
	code, out, errOut = run("cost", "--json")
	if code != 0 {
		t.Fatalf("cost failed (%d): %s", code, errOut)
	}
	for _, want := range []string{`"buckets"`, `"tasks"`, `"untasked"`, `"ad_hoc"`, `"gemini-2.5-pro-high"`, `"gemini-2.5-pro-medium"`, `"unknown": false`} {
		if !strings.Contains(out, want) {
			t.Fatalf("cost json missing %s:\n%s", want, out)
		}
	}

	// 6. skein thread detach works on agy session.
	if code, _, errOut := run("thread", "detach", "agy-e2e-1", "--harness", "agy"); code != 0 {
		t.Fatalf("thread detach failed (%d): %s", code, errOut)
	}

	// 7. skein ps: live working agy session has NO resume command; ended has resume command.
	liveDir := live.Dir(home)
	now := time.Now().UTC()
	if err := live.Write(liveDir, live.State{
		Harness:        event.HarnessAgy,
		Session:        "agy-e2e-1",
		State:          live.StateWorking,
		PID:            os.Getpid(),
		TmuxPane:       "%5",
		Cwd:            cwd,
		Branch:         "feat/webhooks",
		TranscriptPath: transcriptPath,
		TaskID:         task2.ID,
		TaskShortID:    task2.ShortID,
		TaskTitle:      task2.Title,
		UpdatedAt:      now,
	}); err != nil {
		t.Fatal(err)
	}
	code, out, errOut = run("ps", "--harness", "agy", "--json")
	if code != 0 {
		t.Fatalf("ps live failed (%d): %s", code, errOut)
	}
	var psLive struct {
		Sessions []task.PSSession `json:"sessions"`
	}
	if err := json.Unmarshal([]byte(out), &psLive); err != nil || len(psLive.Sessions) != 1 {
		t.Fatalf("ps live json = %s, err=%v", out, err)
	}
	if psLive.Sessions[0].State != live.StateWorking || psLive.Sessions[0].ResumeCommand != "" || psLive.Sessions[0].FocusHint != "tmux %5" {
		t.Errorf("ps live session = %+v", psLive.Sessions[0])
	}

	// 8. skein statusline via AGY_CONVERSATION_ID and --summary.
	t.Setenv("AGY_CONVERSATION_ID", "agy-e2e-1")
	code, out, errOut = run("statusline", "--harness", "agy", "--json")
	if code != 0 {
		t.Fatalf("statusline failed (%d): %s", code, errOut)
	}
	if !strings.Contains(out, "agy-e2e-1") || !strings.Contains(out, `"working"`) {
		t.Errorf("statusline output = %s", out)
	}
	code, out, errOut = run("statusline", "--summary")
	if code != 0 || !strings.Contains(out, "1 working") {
		t.Errorf("statusline --summary = (%d) %q / %q", code, out, errOut)
	}

	// Mark ended and verify skein ps --all includes the safe agy resume command.
	if err := live.Write(liveDir, live.State{
		Harness:   event.HarnessAgy,
		Session:   "agy-e2e-1",
		State:     live.StateEnded,
		Cwd:       cwd,
		UpdatedAt: now,
	}); err != nil {
		t.Fatal(err)
	}
	code, out, errOut = run("ps", "--all", "--harness", "agy", "--json")
	if code != 0 {
		t.Fatalf("ps ended failed (%d): %s", code, errOut)
	}
	var psEnded struct {
		Sessions []task.PSSession `json:"sessions"`
	}
	if err := json.Unmarshal([]byte(out), &psEnded); err != nil || len(psEnded.Sessions) != 1 {
		t.Fatalf("ps ended json = %s, err=%v", out, err)
	}
	if psEnded.Sessions[0].State != live.StateEnded || !strings.Contains(psEnded.Sessions[0].ResumeCommand, "agy --conversation agy-e2e-1") {
		t.Errorf("ps ended session = %+v", psEnded.Sessions[0])
	}

	// 9. skein log includes the agy session.
	code, out, errOut = run("log", "--since", "7d", "--json")
	if code != 0 || !strings.Contains(out, "agy-e2e-1") {
		t.Errorf("log = (%d) %q / %q", code, out, errOut)
	}
}
