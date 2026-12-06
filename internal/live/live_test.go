package live

import (
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

func TestWriteReadUpdateList(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "live")
	now := time.Date(2026, 12, 6, 10, 0, 0, 0, time.UTC)

	if err := Write(dir, State{
		Harness: "claude", Session: "s1", State: StateWaiting,
		Cwd: "/work/app", Branch: "main", UpdatedAt: now,
	}); err != nil {
		t.Fatal(err)
	}
	got, ok := Read(dir, "claude", "s1")
	if !ok || got.Branch != "main" || got.State != StateWaiting {
		t.Fatalf("Read = %+v, %v", got, ok)
	}

	if err := Update(dir, "claude", "s1", func(s *State) {
		s.State = StateWorking
		s.LastPrompt = "fix sync"
	}); err != nil {
		t.Fatal(err)
	}
	got, ok = Read(dir, "claude", "s1")
	if !ok || got.State != StateWorking || got.LastPrompt != "fix sync" || got.Branch != "main" {
		t.Fatalf("after Update = %+v, %v", got, ok)
	}

	// Corrupt and temp files are ignored by List.
	if err := os.WriteFile(filepath.Join(dir, "bad.json"), []byte("{not json"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, ".live-tmp.json"), []byte("{}"), 0o600); err != nil {
		t.Fatal(err)
	}
	list, err := List(dir)
	if err != nil || len(list) != 1 || list[0].Session != "s1" {
		t.Fatalf("List = %+v, %v", list, err)
	}

	// Unsafe session ids are hashed safely inside dir.
	p := FilePath(dir, "claude", "../../etc/passwd")
	if filepath.Dir(p) != dir {
		t.Errorf("path escaped dir: %q", p)
	}
}

func TestDeriveState(t *testing.T) {
	now := time.Date(2026, 12, 6, 10, 0, 0, 0, time.UTC)
	alive := func(int, uint64) bool { return true }
	dead := func(int, uint64) bool { return false }

	// Transcript written within ActiveWindow => working even if state was waiting.
	tr := filepath.Join(t.TempDir(), "s.jsonl")
	if err := os.WriteFile(tr, []byte("{}\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	recent := now.Add(-10 * time.Second)
	if err := os.Chtimes(tr, recent, recent); err != nil {
		t.Fatal(err)
	}
	s := State{Harness: "claude", Session: "s1", State: StateWaiting, PID: 100, TranscriptPath: tr, UpdatedAt: now.Add(-2 * time.Minute)}
	if got := DeriveState(s, now, alive); got != StateWorking {
		t.Errorf("recent transcript = %q, want working", got)
	}

	// NeedsYou holds while the notification is newer than the transcript.
	s.State = StateNeedsYou
	s.UpdatedAt = now.Add(-5 * time.Second)
	if got := DeriveState(s, now, alive); got != StateNeedsYou {
		t.Errorf("needs_you = %q, want needs_you", got)
	}

	// Dead PID always yields ended.
	if got := DeriveState(s, now, dead); got != StateEnded {
		t.Errorf("dead pid = %q, want ended", got)
	}

	// Old transcript + alive PID + stale working => waiting.
	old := now.Add(-5 * time.Minute)
	if err := os.Chtimes(tr, old, old); err != nil {
		t.Fatal(err)
	}
	s.State = StateWorking
	s.UpdatedAt = old
	if got := DeriveState(s, now, alive); got != StateWaiting {
		t.Errorf("stale working = %q, want waiting", got)
	}

	// Explicit StateEnded stays ended even if PID is alive.
	s.State = StateEnded
	if got := DeriveState(s, now, alive); got != StateEnded {
		t.Errorf("explicit ended = %q, want ended", got)
	}
}

func TestResolveGitDirAndReadHeadBranch(t *testing.T) {
	// Primary repo with .git directory.
	repo := t.TempDir()
	gitDir := filepath.Join(repo, ".git")
	sub := filepath.Join(repo, "a", "b")
	if err := os.MkdirAll(gitDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(sub, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(gitDir, "HEAD"), []byte("ref: refs/heads/feat/ske-38\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if got := ResolveGitDir(sub); got != gitDir {
		t.Fatalf("ResolveGitDir(sub) = %q, want %q", got, gitDir)
	}
	if got := ReadHeadBranch(gitDir); got != "feat/ske-38" {
		t.Errorf("ReadHeadBranch = %q, want feat/ske-38", got)
	}

	// Detached HEAD.
	if err := os.WriteFile(filepath.Join(gitDir, "HEAD"), []byte("6efa3e7000000000000000000000000000000000\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if got := ReadHeadBranch(gitDir); got != "HEAD" {
		t.Errorf("detached HEAD = %q, want HEAD", got)
	}

	// Linked worktree with .git file pointing to gitdir.
	wt := t.TempDir()
	wtGitDir := filepath.Join(repo, ".git", "worktrees", "ske-38")
	if err := os.MkdirAll(wtGitDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(wtGitDir, "HEAD"), []byte("ref: refs/heads/ske-38-live\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(wt, ".git"), []byte("gitdir: "+wtGitDir+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if got := ResolveGitDir(wt); got != wtGitDir {
		t.Fatalf("ResolveGitDir(wt) = %q, want %q", got, wtGitDir)
	}
	if got := ReadHeadBranch(wtGitDir); got != "ske-38-live" {
		t.Errorf("worktree branch = %q, want ske-38-live", got)
	}
}

func TestIsAliveAndRedactedSnippet(t *testing.T) {
	if runtime.GOOS == "linux" {
		pid := os.Getpid()
		st, ok := readProcStat(pid)
		if !ok || st.startTicks == 0 {
			t.Fatalf("readProcStat(self) = %+v, %v", st, ok)
		}
		if !IsAlive(pid, st.startTicks) {
			t.Error("self PID reported dead")
		}
		if IsAlive(pid, st.startTicks+1) {
			t.Error("mismatched startTicks reported alive (PID reuse guard failed)")
		}
	}

	// Secret straddling the 120-rune cap is redacted before truncation.
	raw := strings.Repeat("a ", 53) + "ghp_1234567890abcdef1234567890abcdef1234"
	sn := RedactedSnippet(raw, MaxPromptSnippetRunes)
	if strings.Contains(sn, "ghp_") || !strings.Contains(sn, "[REDACTED]") {
		t.Errorf("RedactedSnippet leaked secret: %q", sn)
	}
}

func TestFocusHint(t *testing.T) {
	if got := FocusHint(State{TmuxPane: "%7", TTY: "pts/3", PID: 42}); got != "tmux %7" {
		t.Errorf("tmux = %q", got)
	}
	if got := FocusHint(State{TTY: "pts/3", PID: 42}); got != "pts/3 · pid 42" {
		t.Errorf("tty+pid = %q", got)
	}
	if got := FocusHint(State{PID: 42}); got != "pid 42" {
		t.Errorf("pid = %q", got)
	}
}

func TestDeriveStateTransitionsAndNoPID(t *testing.T) {
	dir := t.TempDir()
	tp := filepath.Join(dir, "transcript.jsonl")
	if err := os.WriteFile(tp, []byte("{}\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	alive := func(int, uint64) bool { return true }

	// Stop sets StateWaiting with UpdatedAt AFTER transcript mtime -> stays waiting.
	tBefore := now.Add(-2 * time.Second)
	_ = os.Chtimes(tp, tBefore, tBefore)
	st := State{PID: 100, State: StateWaiting, UpdatedAt: now.Add(-1 * time.Second), TranscriptPath: tp}
	if got := DeriveState(st, now, alive); got != StateWaiting {
		t.Errorf("after Stop with older transcript mtime: got %q, want waiting", got)
	}

	// Notification sets StateNeedsYou, then user approves and transcript updates after UpdatedAt -> working.
	tAfter := now.Add(-1 * time.Second)
	_ = os.Chtimes(tp, tAfter, tAfter)
	st = State{PID: 100, State: StateNeedsYou, UpdatedAt: now.Add(-5 * time.Second), TranscriptPath: tp}
	if got := DeriveState(st, now, alive); got != StateWorking {
		t.Errorf("after NeedsYou unblocked by newer transcript: got %q, want working", got)
	}

	// PID == 0 (Windows fallback) uses StaleNoPIDWindow.
	freshNoPID := State{PID: 0, State: StateWorking, UpdatedAt: now.Add(-5 * time.Second)}
	if got := DeriveState(freshNoPID, now, func(int, uint64) bool { return false }); got != StateWorking {
		t.Errorf("fresh PID=0: got %q, want working", got)
	}
	staleNoPID := State{PID: 0, State: StateWaiting, UpdatedAt: now.Add(-StaleNoPIDWindow - time.Second)}
	if got := DeriveState(staleNoPID, now, func(int, uint64) bool { return false }); got != StateEnded {
		t.Errorf("stale PID=0: got %q, want ended", got)
	}
}

func TestPruneEnded(t *testing.T) {
	dir := t.TempDir()
	now := time.Now().UTC()
	oldTime := now.Add(-PruneEndedAfter - time.Hour)
	old := State{Harness: "claude", Session: "old-ended", State: StateEnded, UpdatedAt: oldTime}
	if err := Write(dir, old); err != nil {
		t.Fatal(err)
	}
	p := FilePath(dir, "claude", "old-ended")
	_ = os.Chtimes(p, oldTime, oldTime)

	// Stale crashed/Windows session (StateWaiting, PID=0) is also pruned via DeriveState.
	crashed := State{Harness: "claude", Session: "old-crashed", State: StateWaiting, PID: 0, UpdatedAt: oldTime}
	if err := Write(dir, crashed); err != nil {
		t.Fatal(err)
	}
	pc := FilePath(dir, "claude", "old-crashed")
	_ = os.Chtimes(pc, oldTime, oldTime)

	// Writing a new live file prunes both stale ended files.
	fresh := State{Harness: "claude", Session: "fresh", State: StateWorking, UpdatedAt: now}
	if err := Write(dir, fresh); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(p); !os.IsNotExist(err) {
		t.Errorf("expected old ended file %s to be pruned, err=%v", p, err)
	}
	if _, err := os.Stat(pc); !os.IsNotExist(err) {
		t.Errorf("expected old crashed file %s to be pruned, err=%v", pc, err)
	}
	if _, err := os.Stat(FilePath(dir, "claude", "fresh")); err != nil {
		t.Errorf("fresh file should remain: %v", err)
	}
}
