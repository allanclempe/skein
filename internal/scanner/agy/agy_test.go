package agy

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/allanclempe/skein/internal/scanner"
)

// totals is a model's usage summed over a session's points.
type totals struct {
	Input, Output, CacheRead, RuntimeMs int64
}

func sum(t *testing.T, rep scanner.SessionReport) map[string]totals {
	t.Helper()
	out := map[string]totals{}
	for _, p := range rep.Usage {
		if p.CostUSD != nil || p.CacheWrite != 0 || p.CacheWrite1h != 0 {
			t.Fatalf("agy reports no cost and no cache writes: %+v", p)
		}
		s := out[p.Model]
		s.Input += p.Input
		s.Output += p.Output
		s.CacheRead += p.CacheRead
		s.RuntimeMs += p.RuntimeMs
		out[p.Model] = s
	}
	return out
}

func at(s string) time.Time {
	t, err := time.Parse(time.RFC3339, s)
	if err != nil {
		panic(err)
	}
	return t
}

// protobuf encodes fields for a raw_summary: each value is a string,
// an int (varint) or a nested message given as []any of further pairs.
func protobuf(fields ...any) []byte {
	var b []byte
	varint := func(v uint64) {
		for v >= 0x80 {
			b = append(b, byte(v)|0x80)
			v >>= 7
		}
		b = append(b, byte(v))
	}
	for i := 0; i < len(fields); i += 2 {
		num := uint64(fields[i].(int))
		switch v := fields[i+1].(type) {
		case int:
			varint(num << 3)
			varint(uint64(v))
		case string:
			varint(num<<3 | 2)
			varint(uint64(len(v)))
			b = append(b, v...)
		case []any:
			inner := protobuf(v...)
			varint(num<<3 | 2)
			varint(uint64(len(inner)))
			b = append(b, inner...)
		}
	}
	return b
}

// summaryRow is a row of the test summaries database.
type summaryRow struct {
	id, parent, title string
	uris              []string
	raw               []byte
}

// fakeApp lays out an agy app data directory: a brain with transcripts
// (conversation id → file name → lines), a summaries database and a
// prompt history. It returns the directory.
func fakeApp(t *testing.T, transcripts map[string]map[string][]string, rows []summaryRow, parentsTable map[string]string, history []string) string {
	t.Helper()
	app := t.TempDir()
	for id, files := range transcripts {
		logs := filepath.Join(app, "brain", id, ".system_generated", "logs")
		if err := os.MkdirAll(logs, 0o755); err != nil {
			t.Fatal(err)
		}
		for name, lines := range files {
			var data []byte
			for _, l := range lines {
				data = append(data, l...)
				data = append(data, '\n')
			}
			if err := os.WriteFile(filepath.Join(logs, name), data, 0o644); err != nil {
				t.Fatal(err)
			}
		}
	}
	if rows != nil || parentsTable != nil {
		u := url.URL{Scheme: "file", Path: filepath.ToSlash(filepath.Join(app, SummariesFile))}
		db, err := sql.Open("sqlite", u.String())
		if err != nil {
			t.Fatal(err)
		}
		defer db.Close()
		stmts := []string{
			"PRAGMA journal_mode=WAL",
			"CREATE TABLE conversation_summaries (conversation_id text PRIMARY KEY, title text NOT NULL DEFAULT '', workspace_uris text NOT NULL, parent_conversation_id text NOT NULL DEFAULT '', raw_summary blob)",
		}
		if parentsTable != nil {
			stmts = append(stmts, "CREATE TABLE conversation_parents (conversation_id TEXT PRIMARY KEY, parent_id TEXT NOT NULL) WITHOUT ROWID")
		}
		for _, s := range stmts {
			if _, err := db.Exec(s); err != nil {
				t.Fatal(err)
			}
		}
		for _, r := range rows {
			uris, _ := json.Marshal(r.uris)
			if _, err := db.Exec("INSERT INTO conversation_summaries VALUES (?, ?, ?, ?, ?)", r.id, r.title, string(uris), r.parent, r.raw); err != nil {
				t.Fatal(err)
			}
		}
		for id, parent := range parentsTable {
			if _, err := db.Exec("INSERT INTO conversation_parents VALUES (?, ?)", id, parent); err != nil {
				t.Fatal(err)
			}
		}
	}
	if history != nil {
		var data []byte
		for _, l := range history {
			data = append(data, l...)
			data = append(data, '\n')
		}
		if err := os.WriteFile(filepath.Join(app, historyFile), data, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	return app
}

func transcriptPath(app, id, name string) string {
	return filepath.Join(app, "brain", id, ".system_generated", "logs", name)
}

// mainLines is a two-turn conversation on two models: a step logged twice
// counts once, and a truncated last line is skipped.
var mainLines = []string{
	`{"step_index":0,"source":"USER_EXPLICIT","type":"USER_INPUT","status":"DONE","created_at":"2026-12-02T10:00:00Z","content":"<USER_REQUEST>\nFix the login bug\n</USER_REQUEST>\n<ADDITIONAL_METADATA>\nThe current local time is: 2026-12-02T20:00:00+10:00.\n</ADDITIONAL_METADATA>"}`,
	`{"step_index":1,"source":"MODEL","type":"PLANNER_RESPONSE","status":"DONE","created_at":"2026-12-02T10:00:02Z","model":"gemini-4-neon-medium","input_tokens":1000,"cache_read_tokens":0,"output_tokens":100,"thinking":"secret","tool_calls":[{"name":"edit_file","args":{"Path":"/w/app/login.go","Target":"a","Replacement":"b"}},{"name":"read_file","args":{"Path":"/w/app/README.md"}}]}`,
	`{"step_index":2,"source":"MODEL","type":"GENERIC","status":"DONE","created_at":"2026-12-02T10:00:05Z","content":"Created At: ..."}`,
	`{"step_index":3,"source":"MODEL","type":"PLANNER_RESPONSE","status":"DONE","created_at":"2026-12-02T10:00:07Z","model":"gemini-4-neon-medium","input_tokens":200,"cache_read_tokens":1000,"output_tokens":50,"content":"Fixed the bug."}`,
	`{"step_index":3,"source":"MODEL","type":"PLANNER_RESPONSE","status":"DONE","created_at":"2026-12-02T10:00:07Z","model":"gemini-4-neon-medium","input_tokens":200,"cache_read_tokens":1000,"output_tokens":50,"content":"Fixed the bug."}`,
	`{"step_index":4,"source":"USER_EXPLICIT","type":"USER_INPUT","status":"DONE","created_at":"2026-12-02T10:05:00Z","content":"<USER_REQUEST>\nNow add a test\n</USER_REQUEST>"}`,
	`{"step_index":5,"source":"MODEL","type":"PLANNER_RESPONSE","status":"DONE","created_at":"2026-12-02T10:05:01Z","model":"gemini-3.1-pro-low","input_tokens":300,"cache_read_tokens":1200,"output_tokens":30,"content":"Added a test.","tool_calls":[{"name":"write_file","args":{"Path":"/w/app/login_test.go","Content":"package app"}}]}`,
	`{"step_index":6,"source":"SYSTEM","type":"SYSTEM_MESSAGE","status":"DONE","created_at":"2026-12-02T10:05:10Z","content":"<SYSTEM_MESSAGE>task finished</SYSTEM_MESSAGE>"}`,
	`{"step_index":7,"source":"MODEL","ty`,
}

// subLines is a subagent the main conversation spawned.
var subLines = []string{
	`{"step_index":0,"source":"SYSTEM","type":"USER_INPUT","status":"DONE","created_at":"2026-12-02T10:01:00Z","content":"<USER_REQUEST>\nlook around\n</USER_REQUEST>"}`,
	`{"step_index":1,"source":"MODEL","type":"PLANNER_RESPONSE","status":"DONE","created_at":"2026-12-02T10:01:30Z","model":"gemini-4-neon-medium","input_tokens":50,"cache_read_tokens":0,"output_tokens":5,"content":"Subagent text."}`,
}

var mainSummary = protobuf(
	1, "Fix the login bug",
	7, []any{1, 1796205600, 2, 5},
	9, []any{1, "file:///w/app", 2, "file:///w/app", 3, []any{1, "acme/app", 2, "git@github.com:acme/app.git"}, 4, "ske-43-agy"},
)

func standardApp(t *testing.T) string {
	t.Helper()
	return fakeApp(t,
		map[string]map[string][]string{
			"c-main":  {FullTranscript: mainLines, Transcript: mainLines[:2]},
			"c-sub":   {FullTranscript: subLines},
			"c-hist":  {Transcript: {`{"step_index":0,"source":"MODEL","type":"PLANNER_RESPONSE","status":"DONE","created_at":"2026-12-02T11:00:00Z","model":"gemini-4-neon-medium","input_tokens":10,"output_tokens":1,"tool_calls":[{"name":"edit_file","args":{"Path":"\"/w/other/x.go\""}}]}`}},
			"c-ghost": {FullTranscript: {`{"step_index":0,"source":"USER_EXPLICIT","type":"USER_INPUT","created_at":"2026-12-02T12:00:00Z","content":"hi"}`}},
			"c-empty": {FullTranscript: {""}},
		},
		[]summaryRow{
			{id: "c-main", uris: []string{"file:///elsewhere"}, raw: mainSummary},
			{id: "c-sub", parent: "c-main", uris: []string{"file:///w/app"}},
			{id: "c-empty", uris: []string{"file:///w/app"}},
		},
		nil,
		[]string{
			`{"display":"first","timestamp":1,"workspace":"/w/ignored"}`,
			`{"display":"go","timestamp":2,"workspace":"/w/other","conversationId":"c-hist"}`,
			`{"display":"cd","timestamp":3,"workspace":"/w/later","conversationId":"c-hist"}`,
			`{"display":"main","timestamp":4,"workspace":"/w/history-loses","conversationId":"c-main"}`,
			`not json`,
		},
	)
}

func TestParseSession(t *testing.T) {
	app := standardApp(t)
	for _, p := range []string{
		transcriptPath(app, "c-main", FullTranscript),
		// The short transcript leads to the full one, and a subagent's to
		// its parent's session.
		transcriptPath(app, "c-main", Transcript),
		transcriptPath(app, "c-sub", FullTranscript),
	} {
		rep, err := ParseSession(context.Background(), p)
		if err != nil {
			t.Fatal(err)
		}
		if rep.Harness != "agy" || rep.Session != "c-main" || rep.Cwd != "/w/app" || rep.Branch != "ske-43-agy" ||
			rep.Repo != "github.com/acme/app" || rep.Path != transcriptPath(app, "c-main", FullTranscript) ||
			rep.Worktree != "" || !rep.StartedAt.Equal(at("2026-12-02T10:00:00Z")) {
			t.Errorf("%s: report = %+v", p, rep)
		}
		// Each planner response counts once, the subagent's toward the
		// session; runtime is prompt to the turn's last step, the
		// subagent's adding none.
		got := sum(t, rep)
		want := map[string]totals{
			"gemini-4-neon-medium": {Input: 1250, Output: 155, CacheRead: 1000, RuntimeMs: 7000},
			"gemini-3.1-pro-low":   {Input: 300, Output: 30, CacheRead: 1200, RuntimeMs: 10000},
		}
		if len(got) != len(want) || got["gemini-4-neon-medium"] != want["gemini-4-neon-medium"] || got["gemini-3.1-pro-low"] != want["gemini-3.1-pro-low"] {
			t.Errorf("%s: usage = %+v, want %+v", p, got, want)
		}
		d := rep.Digest
		if d == nil || d.FirstPrompt != "Fix the login bug" || d.Turns != 2 || d.Title != "" ||
			!slices.Equal(d.Prompts, []string{"Fix the login bug", "Now add a test"}) ||
			!slices.Equal(d.Texts, []string{"Fixed the bug.", "Added a test."}) ||
			!slices.Equal(d.Files, []string{"/w/app/login.go", "/w/app/login_test.go"}) {
			t.Errorf("%s: digest = %+v", p, d)
		}
		wantTurns := []scanner.Turn{
			{Number: 1, At: at("2026-12-02T10:00:00Z"), Prompt: "Fix the login bug", Branch: "ske-43-agy"},
			{Number: 2, At: at("2026-12-02T10:05:00Z"), Prompt: "Now add a test", Branch: "ske-43-agy"},
		}
		if !slices.Equal(rep.Turns, wantTurns) {
			t.Errorf("%s: turns = %+v, want %+v", p, rep.Turns, wantTurns)
		}
	}
}

func TestPromptsAndTurnsRedacted(t *testing.T) {
	app := fakeApp(t,
		map[string]map[string][]string{"c-sec": {FullTranscript: {
			`{"step_index":0,"source":"USER_EXPLICIT","type":"USER_INPUT","created_at":"2026-12-02T10:00:00Z","content":"<USER_REQUEST>\nUse token ghp_1234567890abcdef1234567890abcdef1234 please\n</USER_REQUEST>"}`,
		}}},
		[]summaryRow{{id: "c-sec", uris: []string{"file:///w/app"}}}, nil, nil)
	rep, err := ParseSession(context.Background(), transcriptPath(app, "c-sec", FullTranscript))
	if err != nil {
		t.Fatal(err)
	}
	if len(rep.Digest.Prompts) != 1 || rep.Digest.Prompts[0] != "Use token [REDACTED] please" {
		t.Errorf("prompts = %q", rep.Digest.Prompts)
	}
	if len(rep.Turns) != 1 || rep.Turns[0].Prompt != "Use token [REDACTED] please" {
		t.Errorf("turns = %+v", rep.Turns)
	}
}

func TestSessionFiles(t *testing.T) {
	app := standardApp(t)
	got, err := SessionFiles(context.Background(), transcriptPath(app, "c-sub", FullTranscript))
	if err != nil {
		t.Fatal(err)
	}
	want := []string{transcriptPath(app, "c-main", FullTranscript), transcriptPath(app, "c-sub", FullTranscript)}
	if !slices.Equal(got, want) {
		t.Errorf("files = %q, want %q", got, want)
	}
}

func TestHistoryFallbackAndShortTranscript(t *testing.T) {
	app := standardApp(t)
	rep, err := ParseSession(context.Background(), transcriptPath(app, "c-hist", Transcript))
	if err != nil {
		t.Fatal(err)
	}
	// The workspace the conversation was first used in; no branch or repo
	// without the summary; arguments encoded twice are decoded.
	if rep.Cwd != "/w/other" || rep.Branch != "" || rep.Repo != "" || rep.Path != transcriptPath(app, "c-hist", Transcript) ||
		!slices.Equal(rep.Digest.Files, []string{"/w/other/x.go"}) || rep.Digest.Turns != 0 {
		t.Errorf("report = %+v, digest %+v", rep, rep.Digest)
	}
}

func TestGhosts(t *testing.T) {
	app := standardApp(t)
	// No workspace anywhere, and no step.
	for _, id := range []string{"c-ghost", "c-empty"} {
		if _, err := ParseSession(context.Background(), transcriptPath(app, id, FullTranscript)); !errors.Is(err, ErrNoSession) {
			t.Errorf("%s: err = %v, want ErrNoSession", id, err)
		}
	}
	// A file outside a conversation's logs directory.
	if _, err := ParseSession(context.Background(), filepath.Join(app, "transcript.jsonl")); !errors.Is(err, ErrNoSession) {
		t.Errorf("stray file: err = %v", err)
	}
}

func TestMissingSummariesAndHistory(t *testing.T) {
	app := fakeApp(t, map[string]map[string][]string{"c-main": {FullTranscript: mainLines}}, nil, nil, nil)
	if _, err := ParseSession(context.Background(), transcriptPath(app, "c-main", FullTranscript)); !errors.Is(err, ErrNoSession) {
		t.Errorf("err = %v, want ErrNoSession", err)
	}
}

// agy's database in shapes skein does not expect never fails a parse:
// what it cannot read adds nothing.
func TestUnreadableSummaries(t *testing.T) {
	ctx := context.Background()
	t.Run("null columns", func(t *testing.T) {
		app := fakeApp(t, map[string]map[string][]string{"c-main": {FullTranscript: mainLines}}, nil, nil, nil)
		db := openDB(t, filepath.Join(app, SummariesFile))
		mustExec(t, db, "CREATE TABLE conversation_summaries (conversation_id text, title text, workspace_uris text, parent_conversation_id text, raw_summary blob)")
		mustExec(t, db, "INSERT INTO conversation_summaries VALUES ('c-main', NULL, NULL, NULL, ?)", mainSummary)
		mustExec(t, db, "INSERT INTO conversation_summaries VALUES (NULL, NULL, NULL, NULL, NULL)")
		db.Close()
		rep, err := ParseSession(ctx, transcriptPath(app, "c-main", FullTranscript))
		if err != nil || rep.Cwd != "/w/app" {
			t.Errorf("report = %+v, %v", rep, err)
		}
	})
	t.Run("no parent column", func(t *testing.T) {
		app := fakeApp(t, map[string]map[string][]string{"c-main": {FullTranscript: mainLines}, "c-sub": {FullTranscript: subLines}}, nil, nil, nil)
		db := openDB(t, filepath.Join(app, SummariesFile))
		mustExec(t, db, "CREATE TABLE conversation_summaries (conversation_id text, title text, workspace_uris text, raw_summary blob)")
		mustExec(t, db, "INSERT INTO conversation_summaries VALUES ('c-main', '', '[]', ?)", mainSummary)
		mustExec(t, db, "CREATE TABLE conversation_parents (conversation_id TEXT PRIMARY KEY, parent_id TEXT NOT NULL)")
		mustExec(t, db, "INSERT INTO conversation_parents VALUES ('c-sub', 'c-main')")
		db.Close()
		rep, err := ParseSession(ctx, transcriptPath(app, "c-sub", FullTranscript))
		if err != nil || rep.Session != "c-main" || rep.Cwd != "/w/app" {
			t.Errorf("report = %+v, %v", rep, err)
		}
	})
	t.Run("not a database", func(t *testing.T) {
		app := fakeApp(t, map[string]map[string][]string{"c-main": {FullTranscript: mainLines}}, nil, nil,
			[]string{`{"workspace":"/w/app","conversationId":"c-main"}`})
		if err := os.WriteFile(filepath.Join(app, SummariesFile), []byte("garbage, not sqlite"), 0o644); err != nil {
			t.Fatal(err)
		}
		// The worker leaves the session to a later run rather than cache a
		// read without its branch and subagents; a scan reports what
		// history gives and reads it again (TestGroupResult).
		if _, err := ParseSession(ctx, transcriptPath(app, "c-main", FullTranscript)); !errors.Is(err, ErrNoSession) {
			t.Errorf("err = %v, want ErrNoSession", err)
		}
		// The inbox's parse still reads turns and files from the transcript.
		if rep, err := ParseTranscript(ctx, transcriptPath(app, "c-main", FullTranscript)); err != nil || rep.Digest == nil ||
			rep.Digest.Turns != 2 || len(rep.Digest.Files) != 2 || rep.Branch != "" {
			t.Errorf("ParseTranscript = %+v, %v", rep, err)
		}
		convos, read, err := readConvos(ctx, app)
		if err != nil || read || convos["c-main"].Cwd != "/w/app" || convos["c-main"].Known {
			t.Errorf("readConvos = %+v, %v, %v", convos, read, err)
		}
		rep, err := parse(ctx, "c-main", []string{transcriptPath(app, "c-main", FullTranscript)}, convos)
		if err != nil || rep.Cwd != "/w/app" || rep.Branch != "" {
			t.Errorf("parse = %+v, %v", rep, err)
		}
	})
}

func TestGroupResult(t *testing.T) {
	rep := scanner.SessionReport{Session: "s"}
	none := fmt.Errorf("x: %w", ErrNoSession)
	boom := errors.New("boom")
	for _, c := range []struct {
		name        string
		err         error
		read, known bool
		reports     int
		wantErr     error
	}{
		{"reported", nil, true, true, 1, nil},
		{"reported from history, not in database yet: read again", nil, true, false, 1, scanner.ErrNotYet},
		{"reported from history, database unreadable: read again", nil, false, false, 1, scanner.ErrNotYet},
		{"not placed yet: read again", none, true, false, 0, scanner.ErrNotYet},
		{"database unreadable: read again", none, false, true, 0, scanner.ErrNotYet},
		{"placed without a workspace: cached", none, true, true, 0, nil},
		{"other errors fail", boom, true, true, 0, boom},
	} {
		got, err := groupResult(rep, c.err, c.read, c.known)
		if len(got) != c.reports || !errors.Is(err, c.wantErr) || (c.wantErr == nil && err != nil) {
			t.Errorf("%s: %d reports, err %v", c.name, len(got), err)
		}
	}
}

func openDB(t *testing.T, path string) *sql.DB {
	t.Helper()
	u := url.URL{Scheme: "file", Path: filepath.ToSlash(path)}
	db, err := sql.Open("sqlite", u.String())
	if err != nil {
		t.Fatal(err)
	}
	return db
}

func mustExec(t *testing.T, db *sql.DB, q string, args ...any) {
	t.Helper()
	if _, err := db.Exec(q, args...); err != nil {
		t.Fatal(err)
	}
}

// A step logged before its tokens were known does not hide them.
func TestUsageOfARewrittenStep(t *testing.T) {
	app := fakeApp(t,
		map[string]map[string][]string{"c1": {FullTranscript: {
			`{"step_index":1,"type":"PLANNER_RESPONSE","created_at":"2026-12-02T10:00:00Z","model":"m"}`,
			`{"step_index":1,"type":"PLANNER_RESPONSE","created_at":"2026-12-02T10:00:00Z","model":"m","input_tokens":5,"output_tokens":2}`,
			`{"step_index":1,"type":"PLANNER_RESPONSE","created_at":"2026-12-02T10:00:00Z","model":"m","input_tokens":5,"output_tokens":2}`,
		}}},
		[]summaryRow{{id: "c1", uris: []string{"file:///w"}}}, nil, nil)
	rep, err := ParseSession(context.Background(), transcriptPath(app, "c1", FullTranscript))
	if err != nil {
		t.Fatal(err)
	}
	if got := sum(t, rep); got["m"] != (totals{Input: 5, Output: 2}) {
		t.Errorf("usage = %+v", got)
	}
}

func TestMissingTranscriptIsNoSession(t *testing.T) {
	app := standardApp(t)
	missing := transcriptPath(app, "c-new", FullTranscript)
	if _, err := SessionFiles(context.Background(), missing); !errors.Is(err, ErrNoSession) {
		t.Errorf("err = %v, want ErrNoSession", err)
	}
	// A --path naming a file holds no conversation.
	if got, err := transcripts(transcriptPath(app, "c-main", FullTranscript)); err != nil || got != nil {
		t.Errorf("transcripts(file) = %v, %v", got, err)
	}
}

func TestParentsTable(t *testing.T) {
	app := fakeApp(t,
		map[string]map[string][]string{"c-main": {FullTranscript: mainLines}, "c-sub": {FullTranscript: subLines}},
		[]summaryRow{{id: "c-main", raw: mainSummary}, {id: "c-sub", uris: []string{"file:///w/app"}}},
		map[string]string{"c-sub": "c-main"},
		nil,
	)
	rep, err := ParseSession(context.Background(), transcriptPath(app, "c-sub", FullTranscript))
	if err != nil {
		t.Fatal(err)
	}
	if rep.Session != "c-main" {
		t.Errorf("session = %q, want the parent's", rep.Session)
	}
}

func TestRootOfStopsAtCycles(t *testing.T) {
	convos := map[string]convo{"a": {Parent: "b"}, "b": {Parent: "a"}, "c": {Parent: "c"}, "d": {Parent: "gone"}}
	if got := rootOf("a", convos); got != "b" && got != "a" {
		t.Errorf("rootOf(a) = %q", got)
	}
	if got := rootOf("c", convos); got != "c" {
		t.Errorf("rootOf(c) = %q", got)
	}
	if got := rootOf("d", convos); got != "gone" {
		t.Errorf("rootOf(d) = %q, want the parent whose row is missing", got)
	}
}

func TestDecodeSummary(t *testing.T) {
	ws := decodeSummary(mainSummary)
	if ws.uri != "file:///w/app" || ws.branch != "ske-43-agy" || ws.remote != "git@github.com:acme/app.git" ||
		!ws.created.Equal(time.Unix(1796205600, 5).UTC()) {
		t.Errorf("workspace = %+v", ws)
	}
	// Truncated or garbled summaries yield what they hold, never a panic.
	for i := range mainSummary {
		decodeSummary(mainSummary[:i])
	}
	decodeSummary([]byte{0xff, 0xff, 0xff})
	decodeSummary([]byte{0x4a, 0xff, 0xff, 0xff, 0xff, 0x0f})
}

func TestFileURIPath(t *testing.T) {
	for in, want := range map[string]string{
		"file:///w/app":         "/w/app",
		"file:///w/my%20app/":   "/w/my app",
		"https://example.com/w": "",
		"file://relative":       "",
		"/not/a/uri":            "",
	} {
		if got := fileURIPath(in); got != filepath.FromSlash(want) {
			t.Errorf("fileURIPath(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestFindTranscript(t *testing.T) {
	app := standardApp(t)
	roots := []string{filepath.Join(app, "brain")}
	if got, err := FindTranscript("c-hist", roots); err != nil || got != transcriptPath(app, "c-hist", Transcript) {
		t.Errorf("FindTranscript(c-hist) = %q, %v", got, err)
	}
	if got, err := FindTranscript("c-main", roots); err != nil || got != transcriptPath(app, "c-main", FullTranscript) {
		t.Errorf("FindTranscript(c-main) = %q, %v", got, err)
	}
	for _, bad := range []string{"", "..", "../c-main", "nope"} {
		if _, err := FindTranscript(bad, roots); !errors.Is(err, ErrNoTranscript) {
			t.Errorf("FindTranscript(%q) err = %v", bad, err)
		}
	}
}

func TestUserRequest(t *testing.T) {
	for in, want := range map[string]string{
		"<USER_REQUEST>\n do it \n</USER_REQUEST>\n<ADDITIONAL_METADATA>x</ADDITIONAL_METADATA>": "do it",
		"  plain prompt ":            "plain prompt",
		"<USER_REQUEST>unterminated": "<USER_REQUEST>unterminated",
	} {
		if got := UserRequest(in); got != want {
			t.Errorf("UserRequest(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestDefaultRoots(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	if got := (Source{}).DefaultRoots(); !slices.Equal(got, []string{filepath.Join(home, ".gemini", "antigravity-cli", "brain")}) {
		t.Errorf("roots = %q", got)
	}
}

func TestRegistered(t *testing.T) {
	if _, err := scanner.Sources.Select([]string{"agy"}); err != nil {
		t.Fatal(err)
	}
}
