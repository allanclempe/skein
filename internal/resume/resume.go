// Package resume builds shell commands that resume local harness threads.
package resume

import (
	"fmt"
	"regexp"
	"strings"

	"github.com/allanclempe/skein/internal/event"
)

// Command returns the shell command that resumes the harness's session in
// cwd, quoted for POSIX shells:
//
//	claude: cd '<cwd>' && claude -r <session>
//	codex:  codex resume -C '<cwd>' <session>
//	agy:    cd '<cwd>' && agy --conversation <session>
func Command(harness, session, cwd string) (string, error) {
	switch harness {
	case event.HarnessClaude:
		return "cd " + ShellQuote(cwd) + " && claude -r " + quoteWord(session), nil
	case event.HarnessCodex:
		return "codex resume -C " + ShellQuote(cwd) + " " + quoteWord(session), nil
	case event.HarnessAgy:
		return "cd " + ShellQuote(cwd) + " && agy --conversation " + quoteWord(session), nil
	}
	return "", fmt.Errorf("skein does not know how to resume a %q thread", harness)
}

// LocalCommand returns the shell command when the thread ran on localDevice
// and has a working directory, or "" otherwise (including for harnesses
// without a known resume command).
func LocalCommand(harness, session, cwd, device, localDevice string) string {
	if device == "" || localDevice == "" || device != localDevice || cwd == "" || session == "" {
		return ""
	}
	cmd, err := Command(harness, session, cwd)
	if err != nil {
		return ""
	}
	return cmd
}

// ShellQuote quotes s in single quotes for a POSIX shell. A single quote
// in s closes the quoting, is escaped with a backslash and reopens it.
func ShellQuote(s string) string {
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}

var plainWord = regexp.MustCompile(`^[A-Za-z0-9._-]+$`)

// quoteWord quotes s unless it is made only of characters a shell leaves
// alone, as session ids are.
func quoteWord(s string) string {
	if plainWord.MatchString(s) {
		return s
	}
	return ShellQuote(s)
}
