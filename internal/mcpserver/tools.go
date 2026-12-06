package mcpserver

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/allanclempe/skein/internal/config"
	"github.com/allanclempe/skein/internal/event"
	"github.com/allanclempe/skein/internal/index"
	"github.com/allanclempe/skein/internal/task"
)

func ptr[T any](v T) *T { return &v }

// Annotations: every tool works on the local skein log only (closed
// world). Writes only add events; nothing is ever destroyed.
var (
	readOnly = func(title string) *mcp.ToolAnnotations {
		return &mcp.ToolAnnotations{Title: title, ReadOnlyHint: true, OpenWorldHint: ptr(false)}
	}
	additive = func(title string, idempotent bool) *mcp.ToolAnnotations {
		return &mcp.ToolAnnotations{Title: title, DestructiveHint: ptr(false), IdempotentHint: idempotent, OpenWorldHint: ptr(false)}
	}
)

func (h *handlers) register(s *mcp.Server) {
	mcp.AddTool(s, &mcp.Tool{
		Name: "find_tasks",
		Description: "Find skein tasks: full-text search over task titles, linked ticket keys and titles, thread summaries, and local redacted prompts and titles, " +
			"best match first; without a query, the newest tasks. Each task comes with its state (open or closed), its status derived " +
			"from its pull requests (active, in review or done), and its 3 most recent threads and their summaries.",
		Annotations: readOnly("Find tasks"),
	}, call(h, "find_tasks", findTasks))
	mcp.AddTool(s, &mcp.Tool{
		Name: "show_task",
		Description: "Show one task, by id, short id or linked ticket key (BLA-733): its status (active, in review or done), " +
			"its tickets, pull requests with their status (open, draft, merged or closed), commits, " +
			"cost so far, and every thread with its handoff summary and whether it can be resumed on this machine.",
		Annotations: readOnly("Show task"),
	}, call(h, "show_task", showTask))
	mcp.AddTool(s, &mcp.Tool{
		Name: "start_task",
		Description: "Start a task: create it, linked to a ticket when one is given, and move this session onto it when its session id " +
			"is given (claiming earlier unattached usage when the session has never had a segment and is not detached). With a ticket, an open task already linked to it is reused unless force_new is true.",
		Annotations: additive("Start task", false),
	}, call(h, "start_task", startTask))
	mcp.AddTool(s, &mcp.Tool{
		Name:        "link_ticket",
		Description: "Link a tracker ticket (BLA-733, linear:BLA-733 or a Linear or Jira URL) to a task. Linking it again does nothing.",
		Annotations: additive("Link ticket", true),
	}, call(h, "link_ticket", linkTicket))
	mcp.AddTool(s, &mcp.Tool{
		Name: "switch_task",
		Description: "Move this session onto another open task, so its usage counts toward it (claiming earlier unattached usage when the session has never had a segment and is not detached). Pass the session id from " +
			"the [skein] context line (session:<id>); the call fails when it is missing or names no session skein has seen.",
		Annotations: additive("Switch task", true),
	}, call(h, "switch_task", switchTask))
	mcp.AddTool(s, &mcp.Tool{
		Name: "detach",
		Description: "Detach this session from its current task, keeping it untasked (acknowledged ad-hoc) across resumes and compaction. " +
			"Pass the session id from the [skein] context line (session:<id>); the call fails when it is missing or names no session skein has seen. Already detached: nothing is written.",
		Annotations: additive("Detach session", true),
	}, call(h, "detach", detachSession))
	mcp.AddTool(s, &mcp.Tool{
		Name: "resume_thread",
		Description: "Get the shell command that resumes a thread (by session id, or a task's most recent thread). A thread from " +
			"another device has local: false and no command: read its handoff summary instead.",
		Annotations: readOnly("Resume thread"),
	}, call(h, "resume_thread", resumeThread))
}

// FindTasksInput is find_tasks' input.
type FindTasksInput struct {
	Query  string `json:"query,omitempty" jsonschema:"words to search for; a word ending in * matches as a prefix; empty lists the newest tasks"`
	Status string `json:"status,omitempty" jsonschema:"open (default), closed or all"`
	Ticket string `json:"ticket,omitempty" jsonschema:"keep the tasks linked to this ticket key (BLA-733 or linear:BLA-733)"`
	Limit  int    `json:"limit,omitempty" jsonschema:"most tasks to return; default 10"`
}

// FindTasksOutput is find_tasks' output.
type FindTasksOutput struct {
	Tasks []FoundTask `json:"tasks"`
}

// FoundTask is a task find_tasks found.
type FoundTask struct {
	task.Task
	State   string   `json:"state"`
	Tickets []string `json:"tickets"`
	// RecentThreads are its 3 most recent threads.
	RecentThreads []ThreadBrief `json:"recent_threads"`
}

// ThreadBrief is a thread at a glance.
type ThreadBrief struct {
	Harness   string `json:"harness"`
	Session   string `json:"session"`
	StartedAt string `json:"started_at,omitempty"`
	Branch    string `json:"branch,omitempty"`
	Cwd       string `json:"cwd,omitempty"`
	Device    string `json:"device,omitempty"`
	// Local is true when the thread ran on this device, so resume_thread
	// can give a command for it.
	Local bool `json:"local"`
	// Current is false when the thread has moved on to another task.
	Current bool   `json:"current"`
	Summary string `json:"summary,omitempty"`
}

const (
	defaultFindLimit = 10
	recentThreads    = 3
)

func findTasks(ctx context.Context, b *Backend, in FindTasksInput) (FindTasksOutput, error) {
	opts := task.ListOptions{Query: strings.TrimSpace(in.Query), Ticket: strings.TrimSpace(in.Ticket), Limit: in.Limit}
	switch strings.ToLower(strings.TrimSpace(in.Status)) {
	case "", "open":
		opts.Status = task.Open
	case "closed":
		opts.Status = task.Closed
	case "all":
		opts.Status = task.All
	default:
		return FindTasksOutput{}, fmt.Errorf("status %q: use open, closed or all", in.Status)
	}
	if opts.Limit < 0 {
		return FindTasksOutput{}, errors.New("limit must be 0 or more")
	}
	if opts.Limit == 0 {
		opts.Limit = defaultFindLimit
	}
	tasks, err := b.Tasks.List(ctx, opts)
	if err != nil {
		return FindTasksOutput{}, err
	}
	out := FindTasksOutput{Tasks: []FoundTask{}}
	for _, t := range tasks {
		f := FoundTask{Task: t, State: t.State(), Tickets: []string{}, RecentThreads: []ThreadBrief{}}
		tickets, err := b.Tasks.Tickets(ctx, t.ID)
		if err != nil {
			return FindTasksOutput{}, err
		}
		f.Tickets = append(f.Tickets, tickets...)
		threads, err := b.Tasks.RecentThreads(ctx, t.ID, recentThreads)
		if err != nil {
			return FindTasksOutput{}, err
		}
		for _, th := range threads {
			f.RecentThreads = append(f.RecentThreads, brief(b, th))
		}
		out.Tasks = append(out.Tasks, f)
	}
	return out, nil
}

func brief(b *Backend, th task.Thread) ThreadBrief {
	out := ThreadBrief{
		Harness: th.Harness, Session: th.Session, Branch: th.Branch, Cwd: th.Cwd, Device: th.Device,
		Local: isLocal(b, th.Device), Current: th.Current, Summary: th.Summary,
	}
	if th.StartedAt != nil {
		out.StartedAt = th.StartedAt.Format("2006-01-02T15:04:05Z07:00")
	}
	return out
}

func isLocal(b *Backend, device string) bool { return device != "" && device == b.Tasks.Device() }

// TaskInput names a task.
type TaskInput struct {
	Task string `json:"task" jsonschema:"the task: its id, short id, or a linked ticket key such as BLA-733"`
}

// ShowTaskOutput is show_task's output.
type ShowTaskOutput struct {
	task.Task
	State        string             `json:"state"`
	Tickets      []task.Ticket      `json:"tickets"`
	PullRequests []task.PullRequest `json:"pull_requests"`
	Commits      []task.Commit      `json:"commits"`
	// Threads are every thread with a segment on the task, newest first.
	Threads []ShownThread     `json:"threads"`
	Usage   []task.ModelUsage `json:"usage"`
	Cost    task.Spend        `json:"cost"`
	// PricingWarning says why costs were estimated from the built-in
	// price table only, or not at all.
	PricingWarning string `json:"pricing_warning,omitempty"`
}

// ShownThread is a thread of a shown task.
type ShownThread struct {
	task.Thread
	// Local is true when the thread ran on this device.
	Local bool `json:"local"`
}

func showTask(ctx context.Context, b *Backend, in TaskInput) (ShowTaskOutput, error) {
	t, err := b.Tasks.Find(ctx, strings.TrimSpace(in.Task))
	if err != nil {
		return ShowTaskOutput{}, err
	}
	d, err := b.Tasks.Show(ctx, t.ID)
	if err != nil {
		return ShowTaskOutput{}, err
	}
	out := ShowTaskOutput{
		Task: d.Task, State: d.State(), Tickets: d.Tickets, PullRequests: d.PullRequests,
		Commits: d.Commits, Threads: []ShownThread{}, Usage: d.Usage, Cost: d.Cost,
	}
	for _, th := range d.Threads {
		out.Threads = append(out.Threads, ShownThread{Thread: th, Local: isLocal(b, th.Device)})
	}
	if b.PricingWarning != nil {
		out.PricingWarning = b.PricingWarning.Error()
	}
	return out, nil
}

// StartTaskInput is start_task's input.
type StartTaskInput struct {
	Title     string `json:"title,omitempty" jsonschema:"the task's title; may be empty with a ticket, whose key then titles it"`
	Ticket    string `json:"ticket,omitempty" jsonschema:"ticket to link: BLA-733, linear:BLA-733 or a Linear or Jira issue URL"`
	TicketURL string `json:"ticket_url,omitempty" jsonschema:"the ticket's URL, when ticket is a key"`
	ForceNew  bool   `json:"force_new,omitempty" jsonschema:"create a task even when an open task is linked to the ticket"`
	Session   string `json:"session,omitempty" jsonschema:"this session's id from the [skein] context line (session:<id>), to move the session onto the task"`
	Harness   string `json:"harness,omitempty" jsonschema:"claude, codex or agy; needed only when several harnesses have a session with this id"`
}

// StartTaskOutput is start_task's output.
type StartTaskOutput struct {
	task.StartResult
	State string `json:"state"`
	// Thread is the session moved onto the task; nil when none was given.
	Thread *task.ThreadRef `json:"thread,omitempty"`
}

func startTask(ctx context.Context, b *Backend, in StartTaskInput) (StartTaskOutput, error) {
	opts := task.StartOptions{Title: in.Title, ForceNew: in.ForceNew}
	if strings.TrimSpace(in.Ticket) != "" {
		tk, err := parseTicket(b.Config, in.Ticket, in.TicketURL)
		if err != nil {
			return StartTaskOutput{}, err
		}
		opts.Ticket = &tk
	} else if in.TicketURL != "" {
		return StartTaskOutput{}, errors.New("ticket_url needs a ticket")
	}
	if strings.TrimSpace(in.Session) != "" || in.Harness != "" {
		th, err := findThread(ctx, b, in.Session, in.Harness)
		if err != nil {
			return StartTaskOutput{}, err
		}
		opts.Thread = &th
	}
	res, err := b.Tasks.Start(ctx, opts)
	if err != nil {
		return StartTaskOutput{}, err
	}
	return StartTaskOutput{StartResult: res, State: res.State(), Thread: opts.Thread}, nil
}

// LinkTicketInput is link_ticket's input.
type LinkTicketInput struct {
	Task   string `json:"task" jsonschema:"the task: its id, short id, or a ticket key already linked to it"`
	Ticket string `json:"ticket" jsonschema:"ticket to link: BLA-733, linear:BLA-733 or a Linear or Jira issue URL"`
	URL    string `json:"url,omitempty" jsonschema:"the ticket's URL, when ticket is a key"`
}

func linkTicket(ctx context.Context, b *Backend, in LinkTicketInput) (task.LinkResult, error) {
	tk, err := parseTicket(b.Config, in.Ticket, in.URL)
	if err != nil {
		return task.LinkResult{}, err
	}
	t, err := b.Tasks.Find(ctx, strings.TrimSpace(in.Task))
	if err != nil {
		return task.LinkResult{}, err
	}
	return b.Tasks.Link(ctx, t.ID, task.Refs{Tickets: []task.TicketRef{tk}})
}

// SwitchTaskInput is switch_task's input.
type SwitchTaskInput struct {
	Task    string `json:"task" jsonschema:"the open task to switch to: its id, short id, or a linked ticket key"`
	Session string `json:"session" jsonschema:"this session's id from the [skein] context line (session:<id>)"`
	Harness string `json:"harness,omitempty" jsonschema:"claude, codex or agy; needed only when several harnesses have a session with this id"`
}

// SwitchTaskOutput is switch_task's output.
type SwitchTaskOutput struct {
	task.SwitchResult
	Thread task.ThreadRef `json:"thread"`
}

func switchTask(ctx context.Context, b *Backend, in SwitchTaskInput) (SwitchTaskOutput, error) {
	th, err := findThread(ctx, b, in.Session, in.Harness)
	if err != nil {
		return SwitchTaskOutput{}, err
	}
	res, err := b.Tasks.Switch(ctx, strings.TrimSpace(in.Task), th)
	if err != nil {
		return SwitchTaskOutput{}, err
	}
	return SwitchTaskOutput{SwitchResult: res, Thread: th}, nil
}

// DetachInput is detach's input.
type DetachInput struct {
	Session string `json:"session" jsonschema:"this session's id from the [skein] context line (session:<id>)"`
	Harness string `json:"harness,omitempty" jsonschema:"claude, codex or agy; needed only when several harnesses have a session with this id"`
}

func detachSession(ctx context.Context, b *Backend, in DetachInput) (task.DetachResult, error) {
	th, err := findThread(ctx, b, in.Session, in.Harness)
	if err != nil {
		return task.DetachResult{}, err
	}
	return b.Tasks.DetachThread(ctx, th)
}

// parseTicket reads a ticket and its URL, taking the tracker of a bare
// key from the configured [tickets] prefixes, as hooks do.
func parseTicket(cfg *config.Config, s, url string) (task.TicketRef, error) {
	tk, err := task.ParseTicket(s)
	if err != nil {
		return task.TicketRef{}, err
	}
	if url = strings.TrimSpace(url); url != "" {
		if tk.URL != "" && tk.URL != url {
			return task.TicketRef{}, errors.New("give the ticket's URL once")
		}
		tk.URL = url
	}
	if tk.Provider == "" && cfg != nil {
		if prefix, _, ok := strings.Cut(tk.Key, "-"); ok {
			tk.Provider = cfg.Tickets.TicketPrefixes()[strings.ToUpper(prefix)]
		}
	}
	return tk, nil
}

// errNoSession says where the session id comes from.
var errNoSession = errors.New("session is required: pass this session's id from the [skein] context line at session start (session:<id>)")

// findThread finds the thread a session id names, failing closed: a
// missing id, an id skein has not seen, or one two harnesses share without
// a harness to choose is an error.
func findThread(ctx context.Context, b *Backend, session, harness string) (task.ThreadRef, error) {
	session = strings.TrimSpace(session)
	session = strings.TrimSpace(strings.TrimPrefix(session, "session:"))
	if session == "" {
		return task.ThreadRef{}, errNoSession
	}
	harness = strings.ToLower(strings.TrimSpace(harness))
	threads, err := b.Tasks.SessionThreads(ctx, session)
	if err != nil {
		return task.ThreadRef{}, err
	}
	var match []index.Thread
	for _, th := range threads {
		if harness == "" || th.Harness == harness {
			match = append(match, th)
		}
	}
	switch len(match) {
	case 0:
		if harness != "" {
			return task.ThreadRef{}, fmt.Errorf("%w: %s session %s; check the session id in the [skein] context line", task.ErrUnknownThread, harness, session)
		}
		return task.ThreadRef{}, fmt.Errorf("%w: session %s; check the session id in the [skein] context line, and that skein's hooks are installed", task.ErrUnknownThread, session)
	case 1:
		return task.ThreadRef{Harness: match[0].Harness, Session: session}, nil
	}
	return task.ThreadRef{}, fmt.Errorf("session %s is known to several harnesses; give harness (%s)", session, strings.Join(event.Harnesses(), ", "))
}
