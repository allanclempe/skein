package cli

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/allanclempe/skein/internal/config"
)

// TestMCPHelperProcess is `skein mcp --debug` when run as a subprocess by
// startMCP; it does nothing in a normal test run.
func TestMCPHelperProcess(t *testing.T) {
	if os.Getenv("SKEIN_TEST_MCP") != "1" {
		t.Skip("helper process")
	}
	os.Exit(Execute([]string{"mcp", "--debug"}, os.Stdout, os.Stderr, "v0.1.0"))
}

// lockedBuffer is a buffer safe to write and read concurrently.
type lockedBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (l *lockedBuffer) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.Write(p)
}

func (l *lockedBuffer) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.String()
}

// mcpProcess is `skein mcp` running as a subprocess over stdio, with every
// byte of its stdout and stderr kept.
type mcpProcess struct {
	cs             *mcp.ClientSession
	cmd            *exec.Cmd
	stdout, stderr *lockedBuffer
}

func startMCP(t *testing.T, home string) *mcpProcess {
	t.Helper()
	cmd := exec.Command(os.Args[0], "-test.run=^TestMCPHelperProcess$")
	cmd.Env = append(os.Environ(), "SKEIN_TEST_MCP=1", config.EnvHome+"="+home)
	p := &mcpProcess{cmd: cmd, stdout: &lockedBuffer{}, stderr: &lockedBuffer{}}
	cmd.Stderr = p.stderr
	stdin, err := cmd.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	transport := &mcp.IOTransport{Reader: io.NopCloser(io.TeeReader(stdout, p.stdout)), Writer: stdin}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	t.Cleanup(cancel)
	p.cs, err = mcp.NewClient(&mcp.Implementation{Name: "test", Version: "1"}, nil).Connect(ctx, transport, nil)
	if err != nil {
		t.Fatalf("connect: %v; stderr %s", err, p.stderr)
	}
	return p
}

// stop closes the session, waits for the process to exit and checks that
// its stdout held nothing but JSON-RPC messages.
func (p *mcpProcess) stop(t *testing.T) {
	t.Helper()
	p.cs.Close()
	done := make(chan error, 1)
	go func() { done <- p.cmd.Wait() }()
	select {
	case err := <-done:
		if err != nil {
			t.Errorf("skein mcp exited with %v; stderr %s", err, p.stderr)
		}
	case <-time.After(15 * time.Second):
		p.cmd.Process.Kill()
		t.Fatal("skein mcp did not exit when its stdin closed")
	}
	sc := bufio.NewScanner(strings.NewReader(p.stdout.String()))
	sc.Buffer(nil, 16<<20)
	lines := 0
	for sc.Scan() {
		lines++
		var msg struct {
			JSONRPC string `json:"jsonrpc"`
		}
		if err := json.Unmarshal(sc.Bytes(), &msg); err != nil || msg.JSONRPC != "2.0" {
			t.Errorf("stdout line %d is not JSON-RPC: %q", lines, sc.Text())
		}
	}
	if lines == 0 {
		t.Error("stdout carried no JSON-RPC")
	}
}

func (p *mcpProcess) call(t *testing.T, name string, args map[string]any) (map[string]any, string) {
	t.Helper()
	res, err := p.cs.CallTool(context.Background(), &mcp.CallToolParams{Name: name, Arguments: args})
	if err != nil {
		t.Fatalf("%s: %v; stderr %s", name, err, p.stderr)
	}
	if res.IsError {
		var msg []string
		for _, c := range res.Content {
			if tc, ok := c.(*mcp.TextContent); ok {
				msg = append(msg, tc.Text)
			}
		}
		return nil, strings.Join(msg, "\n")
	}
	raw, _ := json.Marshal(res.StructuredContent)
	var out map[string]any
	if err := json.Unmarshal(raw, &out); err != nil {
		t.Fatal(err)
	}
	return out, ""
}

func (p *mcpProcess) mustCall(t *testing.T, name string, args map[string]any) map[string]any {
	t.Helper()
	out, msg := p.call(t, name, args)
	if msg != "" {
		t.Fatalf("%s(%v): %s", name, args, msg)
	}
	return out
}

func TestMCPBeforeInit(t *testing.T) {
	home := filepath.Join(t.TempDir(), "skein")
	p := startMCP(t, home)
	_, msg := p.call(t, "find_tasks", map[string]any{})
	if !strings.Contains(msg, "not initialized") || !strings.Contains(msg, "skein init") {
		t.Errorf("find_tasks before init = %q", msg)
	}
	p.stop(t)
	if _, err := os.Stat(home); !os.IsNotExist(err) {
		t.Errorf("skein mcp created %s before init (%v)", home, err)
	}
}

func TestMCPStdio(t *testing.T) {
	home := initHome(t)
	cfg, err := config.Load(home)
	if err != nil {
		t.Fatal(err)
	}
	cfg.Tickets.Prefixes = map[string]string{"BLA": "linear"}
	if err := config.Save(home, cfg); err != nil {
		t.Fatal(err)
	}
	// A Claude Code session starts on a ticket branch: the hook records it
	// and tells the agent its session id.
	work, _ := workRepo(t, "https://github.com/acme/app.git")
	if out, err := exec.Command("git", "-C", work, "checkout", "-q", "-b", "feat/bla-1-export").CombinedOutput(); err != nil {
		t.Fatalf("git checkout: %v: %s", err, out)
	}
	in, _ := json.Marshal(map[string]string{"session_id": "s1", "cwd": work, "hook_event_name": "SessionStart", "source": "startup"})
	r := runStdin(t, home, string(in), "hook", "claude", "session-start")
	_, sessionLine, ok := strings.Cut(r.stdout, "session:")
	if !ok {
		t.Fatalf("session-start printed no session id: %+v", r)
	}
	session := "session:" + strings.SplitN(sessionLine, `"`, 2)[0]

	p := startMCP(t, home)
	found := p.mustCall(t, "find_tasks", map[string]any{"query": "export"})
	tasks := found["tasks"].([]any)
	if len(tasks) != 1 {
		t.Fatalf("find_tasks = %v", found)
	}
	hookTask := tasks[0].(map[string]any)
	if th := hookTask["recent_threads"].([]any); len(th) != 1 || th[0].(map[string]any)["local"] != true {
		t.Errorf("recent threads = %v", th)
	}
	shown := p.mustCall(t, "show_task", map[string]any{"task": "BLA-1"})
	if shown["id"] != hookTask["id"] {
		t.Errorf("show_task BLA-1 = %v", shown)
	}

	started := p.mustCall(t, "start_task", map[string]any{"title": "Fix the timezone bug", "ticket": "BLA-2"})
	if started["created"] != true {
		t.Fatalf("start_task = %v", started)
	}
	linked := p.mustCall(t, "link_ticket", map[string]any{"task": started["short_id"], "ticket": "BLA-3"})
	if n := len(linked["changed"].(map[string]any)["tickets"].([]any)); n != 1 {
		t.Errorf("link_ticket = %v", linked)
	}
	switched := p.mustCall(t, "switch_task", map[string]any{"task": "BLA-2", "session": session})
	if switched["switched"] != true || switched["previous"].(map[string]any)["id"] != hookTask["id"] {
		t.Errorf("switch_task = %v", switched)
	}
	resumed := p.mustCall(t, "resume_thread", map[string]any{"session": session})
	if want := "cd '" + work + "' && claude -r s1"; resumed["command"] != want || resumed["local"] != true {
		t.Errorf("resume_thread = %v, want command %q", resumed, want)
	}

	// Another process writes while the server runs; the next call sees it.
	mustRun(t, home, "new", "written", "elsewhere")
	found = p.mustCall(t, "find_tasks", map[string]any{"query": "elsewhere"})
	if len(found["tasks"].([]any)) != 1 {
		t.Errorf("find_tasks after another process wrote = %v", found)
	}

	p.stop(t)
	if logs := p.stderr.String(); !strings.Contains(logs, "tool=switch_task") {
		t.Errorf("--debug logged no tool calls to stderr: %q", logs)
	}
}
