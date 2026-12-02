// Package tui is the interactive triage of skein inbox (ADR 0031): a
// keyboard-driven view over the proposals of package inbox, which records
// what the user decided through inbox.Service.Apply, in one batch, and
// only on an explicit write. Bubble Tea lives here alone, so the hooks and
// the inbox engine never load it.
package tui

import (
	"context"
	"errors"
	"fmt"
	"io"
	"sort"
	"strings"
	"time"
	"unicode"

	tea "charm.land/bubbletea/v2"
	"charm.land/lipgloss/v2"
	"github.com/charmbracelet/x/ansi"

	"github.com/allanclempe/skein/internal/format"
	"github.com/allanclempe/skein/internal/inbox"
	"github.com/allanclempe/skein/internal/task"
)

// Source lists proposals and tasks and applies decisions:
// *inbox.Service, or a fake in tests.
type Source interface {
	List(ctx context.Context) (inbox.Inbox, error)
	Tasks(ctx context.Context) ([]inbox.TaskOption, error)
	Apply(ctx context.Context, decisions []inbox.Decision) (inbox.Applied, error)
}

// Run shows the inbox in until the user writes (w) or quits (q). It
// returns what was written, nil when the user quit without writing.
func Run(ctx context.Context, src Source, in inbox.Inbox, tasks []inbox.TaskOption, input io.Reader, output io.Writer) (*inbox.Applied, error) {
	p := tea.NewProgram(New(ctx, src, in, tasks), tea.WithContext(ctx), tea.WithInput(input), tea.WithOutput(output))
	final, err := p.Run()
	if err != nil {
		return nil, err
	}
	m := final.(Model)
	return m.applied, m.err
}

type mode int

const (
	modeList mode = iota
	modePick
	modeRename
)

// row is one group on screen: a proposal, or part of one after a split,
// and what the user decided for it.
type row struct {
	prop    int   // index in Inbox.Proposals
	threads []int // indexes in the proposal's Threads
	split   bool  // part of a proposal that was split
	open    bool  // threads shown
	action  inbox.Action
	task    *inbox.TaskOption // reassigned to an existing task
	title   string            // renamed: a new task with this title
}

// item is one selectable line: a row's header (thread -1) or one of its
// threads while it is open.
type item struct{ row, thread int }

// Model is the Bubble Tea model of the triage.
type Model struct {
	ctx   context.Context
	src   Source
	in    inbox.Inbox
	tasks []inbox.TaskOption
	rows  []row

	cursor int // in items()
	mode   mode
	input  []rune
	picks  []int // tasks matching input, best first
	pick   int

	status    string
	statusErr bool
	busy      bool
	width     int
	height    int

	applied *inbox.Applied
	err     error
}

// New returns the model over the proposals of in, offering tasks to
// reassign them to.
func New(ctx context.Context, src Source, in inbox.Inbox, tasks []inbox.TaskOption) Model {
	m := Model{ctx: ctx, src: src}
	m.load(in, tasks)
	return m
}

// load replaces the proposals and drops every decision.
func (m *Model) load(in inbox.Inbox, tasks []inbox.TaskOption) {
	m.in, m.tasks, m.rows, m.cursor = in, tasks, nil, 0
	for i, p := range in.Proposals {
		r := row{prop: i}
		for j := range p.Threads {
			r.threads = append(r.threads, j)
		}
		m.rows = append(m.rows, r)
	}
}

// Applied is what the write recorded, nil when nothing was written.
func (m Model) Applied() *inbox.Applied { return m.applied }

// Err is the error the write ended with, if any.
func (m Model) Err() error { return m.err }

type appliedMsg struct {
	res inbox.Applied
	err error
}

type loadedMsg struct {
	in    inbox.Inbox
	tasks []inbox.TaskOption
	err   error
}

// Init implements tea.Model.
func (m Model) Init() tea.Cmd { return nil }

// Update implements tea.Model.
func (m Model) Update(msg tea.Msg) (tea.Model, tea.Cmd) {
	switch msg := msg.(type) {
	case tea.WindowSizeMsg:
		m.width, m.height = msg.Width, msg.Height
	case appliedMsg:
		m.busy = false
		written := len(msg.res.Accepted)+len(msg.res.Dismissed) > 0
		switch {
		case msg.err == nil || written:
			// Written, even when the index could not follow.
			res := msg.res
			m.applied, m.err = &res, msg.err
			return m, tea.Quit
		case errors.Is(msg.err, inbox.ErrUnknownProposal):
			m.setError("The inbox changed since it was listed (new threads joined a group); nothing was written. Press ctrl+r to reload it; your choices are dropped.")
		default:
			m.setError("Nothing was written: " + msg.err.Error())
		}
	case loadedMsg:
		m.busy = false
		if msg.err != nil {
			m.setError("Reload failed: " + msg.err.Error())
			break
		}
		m.load(msg.in, msg.tasks)
		m.mode = modeList
		m.setStatus(fmt.Sprintf("Reloaded: %d %s.", len(m.rows), plural(len(m.rows), "proposal", "proposals")))
	case tea.KeyPressMsg:
		if m.busy {
			return m, nil
		}
		switch m.mode {
		case modePick:
			return m.updatePick(msg)
		case modeRename:
			return m.updateRename(msg)
		}
		return m.updateList(msg)
	}
	return m, nil
}

func (m *Model) setStatus(s string) { m.status, m.statusErr = s, false }
func (m *Model) setError(s string)  { m.status, m.statusErr = s, true }

func (m Model) updateList(msg tea.KeyPressMsg) (tea.Model, tea.Cmd) {
	m.status = ""
	items := m.items()
	switch msg.String() {
	case "q", "esc", "ctrl+c":
		return m, tea.Quit
	case "up", "k":
		if m.cursor > 0 {
			m.cursor--
		}
	case "down", "j":
		if m.cursor < len(items)-1 {
			m.cursor++
		}
	case "home":
		m.cursor = 0
	case "end":
		m.cursor = max(len(items)-1, 0)
	case "e", "enter", "space":
		if it, ok := m.current(); ok {
			r := &m.rows[it.row]
			r.open = !r.open
			m.cursor = m.indexOf(item{it.row, -1})
		}
	case "s":
		m.split()
	case "a":
		m.decide(inbox.ActionAccept)
	case "d":
		m.decide(inbox.ActionDismiss)
	case "A":
		n := 0
		for i := range m.rows {
			if m.rows[i].action == "" {
				m.rows[i].action = inbox.ActionAccept
				n++
			}
		}
		m.setStatus(fmt.Sprintf("Accepted %d more %s; press w to write.", n, plural(n, "group", "groups")))
	case "m":
		if _, ok := m.current(); !ok {
			break
		}
		if len(m.tasks) == 0 {
			m.setError("There is no task to pick; press r to name a new one.")
			break
		}
		m.mode, m.input, m.pick = modePick, nil, 0
		m.filter()
	case "r":
		it, ok := m.current()
		if !ok {
			break
		}
		m.mode, m.input = modeRename, []rune(m.newTitle(m.rows[it.row]))
	case "w":
		ds := m.Decisions()
		if len(ds) == 0 {
			m.setError("Nothing to write: accept (a) or dismiss (d) a group first, or quit (q).")
			break
		}
		m.busy = true
		m.setStatus("Writing…")
		ctx, src := m.ctx, m.src
		return m, func() tea.Msg {
			res, err := src.Apply(ctx, ds)
			return appliedMsg{res, err}
		}
	case "ctrl+r":
		m.busy = true
		m.setStatus("Reloading…")
		ctx, src := m.ctx, m.src
		return m, func() tea.Msg {
			in, err := src.List(ctx)
			if err != nil {
				return loadedMsg{err: err}
			}
			tasks, err := src.Tasks(ctx)
			return loadedMsg{in: in, tasks: tasks, err: err}
		}
	}
	return m, nil
}

// decide sets the action of the current row, or clears it when it is
// already set.
func (m *Model) decide(a inbox.Action) {
	it, ok := m.current()
	if !ok {
		return
	}
	r := &m.rows[it.row]
	if r.action == a {
		r.action = ""
		return
	}
	r.action = a
}

// split moves the thread under the cursor out of its group into a group
// of its own; on a group's header, it splits every thread out.
func (m *Model) split() {
	it, ok := m.current()
	if !ok {
		return
	}
	r := m.rows[it.row]
	if len(r.threads) < 2 {
		m.setError("A single thread cannot be split.")
		return
	}
	var parts []row
	if it.thread < 0 {
		for _, t := range r.threads {
			parts = append(parts, row{prop: r.prop, threads: []int{t}, split: true})
		}
	} else {
		keep := r
		keep.split, keep.threads = true, nil
		for _, t := range r.threads {
			if t != it.thread {
				keep.threads = append(keep.threads, t)
			}
		}
		parts = []row{keep, {prop: r.prop, threads: []int{it.thread}, split: true}}
	}
	rows := append([]row{}, m.rows[:it.row]...)
	rows = append(rows, parts...)
	m.rows = append(rows, m.rows[it.row+1:]...)
	m.cursor = min(m.cursor, max(len(m.items())-1, 0))
	m.setStatus(fmt.Sprintf("Split into %d groups.", len(parts)))
}

func (m Model) updatePick(msg tea.KeyPressMsg) (tea.Model, tea.Cmd) {
	switch msg.String() {
	case "esc", "ctrl+c":
		m.mode = modeList
		return m, nil
	case "enter":
		if len(m.picks) == 0 {
			return m, nil
		}
		if it, ok := m.current(); ok {
			t := m.tasks[m.picks[m.pick]]
			r := &m.rows[it.row]
			r.task, r.title, r.action = &t, "", inbox.ActionAccept
			m.setStatus("Attach to " + t.ShortID + "  " + t.Title)
		}
		m.mode = modeList
		return m, nil
	case "up", "ctrl+p":
		if m.pick > 0 {
			m.pick--
		}
		return m, nil
	case "down", "ctrl+n":
		if m.pick < len(m.picks)-1 {
			m.pick++
		}
		return m, nil
	}
	if m.edit(msg) {
		m.pick = 0
		m.filter()
	}
	return m, nil
}

func (m Model) updateRename(msg tea.KeyPressMsg) (tea.Model, tea.Cmd) {
	switch msg.String() {
	case "esc", "ctrl+c":
		m.mode = modeList
		return m, nil
	case "enter":
		title := strings.Join(strings.Fields(string(m.input)), " ")
		if title == "" {
			m.setError("The title is empty.")
			return m, nil
		}
		if it, ok := m.current(); ok {
			r := &m.rows[it.row]
			r.title, r.task, r.action = title, nil, inbox.ActionAccept
			m.setStatus(fmt.Sprintf("Attach to a new task %q", title))
		}
		m.mode = modeList
		return m, nil
	}
	m.edit(msg)
	return m, nil
}

// edit applies a key to the text input; it reports whether it changed.
func (m *Model) edit(msg tea.KeyPressMsg) bool {
	switch msg.String() {
	case "backspace":
		if len(m.input) == 0 {
			return false
		}
		m.input = m.input[:len(m.input)-1]
		return true
	case "ctrl+u":
		m.input = nil
		return true
	}
	if msg.Text == "" || msg.Mod&(tea.ModCtrl|tea.ModAlt) != 0 {
		return false
	}
	for _, r := range msg.Text {
		if unicode.IsPrint(r) {
			m.input = append(m.input, r)
		}
	}
	return true
}

// filter ranks the tasks against the input.
func (m *Model) filter() {
	q := string(m.input)
	type scored struct{ i, score int }
	var found []scored
	for i, t := range m.tasks {
		s := Fuzzy(q, t.ShortID+" "+t.Title+" "+strings.Join(t.Tickets, " "))
		if s >= 0 {
			found = append(found, scored{i, s})
		}
	}
	sort.SliceStable(found, func(a, b int) bool { return found[a].score > found[b].score })
	m.picks = m.picks[:0]
	for _, f := range found {
		m.picks = append(m.picks, f.i)
	}
}

// Fuzzy scores how well query matches s, case-insensitively: -1 when the
// query's characters are not all in s in order; higher for consecutive
// characters and for matches starting a word. An empty query matches
// everything with 0.
func Fuzzy(query, s string) int {
	q := []rune(strings.ToLower(strings.Join(strings.Fields(query), "")))
	if len(q) == 0 {
		return 0
	}
	r := []rune(strings.ToLower(s))
	score, qi, prev := 0, 0, -2
	for i := 0; i < len(r) && qi < len(q); i++ {
		if r[i] != q[qi] {
			continue
		}
		score++
		if i == prev+1 {
			score += 3
		}
		if i == 0 || !unicode.IsLetter(r[i-1]) && !unicode.IsDigit(r[i-1]) {
			score += 2
		}
		prev = i
		qi++
	}
	if qi < len(q) {
		return -1
	}
	return score
}

// Decisions are what a write records: one per decided group, in screen
// order. A group that holds its whole proposal names no threads.
func (m Model) Decisions() []inbox.Decision {
	var out []inbox.Decision
	for _, r := range m.rows {
		if r.action == "" {
			continue
		}
		p := m.in.Proposals[r.prop]
		d := inbox.Decision{Proposal: p.ID, Action: r.action}
		if len(r.threads) < len(p.Threads) {
			for _, t := range r.threads {
				th := p.Threads[t]
				d.Threads = append(d.Threads, task.ThreadRef{Harness: th.Harness, Session: th.Session})
			}
		}
		if r.action == inbox.ActionAccept {
			switch {
			case r.task != nil:
				d.To.Task = r.task.ID
			case r.title != "":
				d.To.Title = r.title
			}
		}
		out = append(out, d)
	}
	return out
}

func (m Model) items() []item {
	var out []item
	for i, r := range m.rows {
		out = append(out, item{i, -1})
		if r.open {
			for _, t := range r.threads {
				out = append(out, item{i, t})
			}
		}
	}
	return out
}

func (m Model) current() (item, bool) {
	items := m.items()
	if m.cursor < 0 || m.cursor >= len(items) {
		return item{}, false
	}
	return items[m.cursor], true
}

func (m Model) indexOf(it item) int {
	for i, x := range m.items() {
		if x == it {
			return i
		}
	}
	return 0
}

// currentID is the proposal ID of the group under the cursor.
func (m Model) currentID() string {
	it, ok := m.current()
	if !ok {
		return ""
	}
	return m.in.Proposals[m.rows[it.row].prop].ID
}

// newTitle is the title a new task for r would get.
func (m Model) newTitle(r row) string {
	if r.title != "" {
		return r.title
	}
	return m.in.Proposals[r.prop].Title
}

var (
	bold     = lipgloss.NewStyle().Bold(true)
	faint    = lipgloss.NewStyle().Faint(true)
	accepted = lipgloss.NewStyle().Foreground(lipgloss.Color("2")).Bold(true)
	dismiss  = lipgloss.NewStyle().Foreground(lipgloss.Color("1")).Bold(true)
	selected = lipgloss.NewStyle().Reverse(true)
	errStyle = lipgloss.NewStyle().Foreground(lipgloss.Color("1"))
	help     = lipgloss.NewStyle().Faint(true)
)

// View implements tea.Model.
func (m Model) View() tea.View {
	v := tea.NewView(m.render())
	v.AltScreen = true
	return v
}

func (m Model) render() string {
	var head []string
	head = append(head, bold.Render("skein inbox")+"  "+fmt.Sprintf("%d unattached %s in %d %s, %s unclaimed",
		m.in.Threads, plural(m.in.Threads, "thread", "threads"), len(m.in.Proposals), plural(len(m.in.Proposals), "proposal", "proposals"), spent(m.in.Cost)))
	var acc, dis int
	for _, r := range m.rows {
		switch r.action {
		case inbox.ActionAccept:
			acc += len(r.threads)
		case inbox.ActionDismiss:
			dis += len(r.threads)
		}
	}
	head = append(head, faint.Render(fmt.Sprintf("to write: %d to attach, %d to dismiss", acc, dis)), "")

	var foot []string
	switch m.mode {
	case modePick:
		foot = append(foot, m.renderPick()...)
	case modeRename:
		foot = append(foot, "", "New task for "+m.currentID()+": "+string(m.input)+"█",
			help.Render("enter confirm · esc cancel · ctrl+u clear"))
	default:
		foot = append(foot, "", help.Render("↑/↓ move · e expand · s split · a accept · d dismiss · A accept all · m pick task · r rename · w write · q quit"))
	}
	if m.status != "" {
		st := m.status
		if m.statusErr {
			st = errStyle.Render(st)
		}
		foot = append(foot, st)
	}

	body, at := m.renderBody()
	if len(m.rows) == 0 {
		body = []string{"Inbox empty: every thread is attached or dismissed."}
	}
	if m.height > 0 {
		room := max(m.height-len(head)-len(foot), 3)
		if len(body) > room {
			start := min(max(at-room/2, 0), len(body)-room)
			body = body[start : start+room]
		}
	}
	lines := append(append(head, body...), foot...)
	if m.width > 0 {
		for i, l := range lines {
			lines[i] = ansi.Truncate(l, m.width, "…")
		}
	}
	return strings.Join(lines, "\n")
}

// renderBody renders the groups and returns the line the cursor is on.
func (m Model) renderBody() ([]string, int) {
	var lines []string
	at := 0
	cur, _ := m.current()
	for i, r := range m.rows {
		p := m.in.Proposals[r.prop]
		var cost task.Spend
		for _, t := range r.threads {
			cost.Add(p.Threads[t].Cost)
		}
		mark := "[ ]"
		switch r.action {
		case inbox.ActionAccept:
			mark = accepted.Render("[a]")
		case inbox.ActionDismiss:
			mark = dismiss.Render("[d]")
		}
		id := p.ID
		if r.split {
			id += " (split)"
		}
		header := fmt.Sprintf("%s %d %s  %s  → %s", id, len(r.threads), plural(len(r.threads), "thread", "threads"), spent(cost), m.target(r))
		if cur == (item{i, -1}) {
			at = len(lines)
			header = selected.Render(header)
		}
		lines = append(lines, mark+" "+header)
		if len(p.Reasons) > 0 {
			lines = append(lines, faint.Render("    grouped: "+strings.Join(p.Reasons, "; ")))
		}
		if p.Match != nil && r.task == nil && r.title == "" && r.action != inbox.ActionDismiss && len(p.Match.Reasons) > 0 {
			lines = append(lines, faint.Render("    matched: "+strings.Join(p.Match.Reasons, "; ")))
		}
		if !r.open {
			continue
		}
		for _, t := range r.threads {
			th := p.Threads[t]
			turns := "—"
			if th.Turns != nil {
				turns = fmt.Sprintf("%d %s", *th.Turns, plural(*th.Turns, "turn", "turns"))
			}
			started := "—"
			if th.StartedAt != nil {
				started = th.StartedAt.Local().Format(time.DateTime[:16])
			}
			line := fmt.Sprintf("%s %s  %s  %s  %s  %s  %s", th.Harness, th.Session, started, orNone(th.Branch), turns, spent(th.Cost),
				orNone(firstLine(th.Summary)))
			if cur == (item{i, t}) {
				at = len(lines)
				line = selected.Render(line)
			}
			lines = append(lines, "      "+line)
		}
	}
	return lines, at
}

// target says where r's threads go.
func (m Model) target(r row) string {
	p := m.in.Proposals[r.prop]
	switch {
	case r.action == inbox.ActionDismiss:
		return "dismiss"
	case r.task != nil:
		return r.task.ShortID + "  " + r.task.Title
	case r.title != "":
		return fmt.Sprintf("new task %q", r.title)
	case p.Match != nil:
		return fmt.Sprintf("%s  %s  (match %.2f)", p.Match.ShortID, p.Match.Title, p.Match.Scores.Total)
	}
	return fmt.Sprintf("new task %q", p.Title)
}

func (m Model) renderPick() []string {
	out := []string{"", "Attach " + m.currentID() + " to task: " + string(m.input) + "█"}
	const shown = 8
	start := 0
	if m.pick >= shown {
		start = m.pick - shown + 1
	}
	for i := start; i < len(m.picks) && i < start+shown; i++ {
		t := m.tasks[m.picks[i]]
		line := t.ShortID + "  " + t.Title
		if len(t.Tickets) > 0 {
			line += "  " + strings.Join(t.Tickets, ", ")
		}
		if t.Closed {
			line += "  (closed)"
		}
		if i == m.pick {
			line = selected.Render(line)
		}
		out = append(out, "  "+line)
	}
	if len(m.picks) == 0 {
		out = append(out, faint.Render("  no task matches"))
	}
	return append(out, help.Render("type to filter · ↑/↓ choose · enter attach · esc cancel"))
}

// spent is the cost of s, or — without usage.
func spent(s task.Spend) string {
	if s == (task.Spend{}) {
		return "—"
	}
	return format.USD(s.CostUSD, s.Estimated, s.Unknown)
}

func orNone(s string) string {
	if s == "" {
		return "—"
	}
	return s
}

func firstLine(s string) string {
	s, _, _ = strings.Cut(strings.TrimSpace(s), "\n")
	return s
}

func plural(n int, one, many string) string {
	if n == 1 {
		return one
	}
	return many
}
