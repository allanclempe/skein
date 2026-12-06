package agy

import (
	"bufio"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	_ "modernc.org/sqlite" // registers the "sqlite" driver
)

// SummariesFile is the database where Antigravity CLI keeps one row per
// conversation, in its app data directory.
const SummariesFile = "conversation_summaries.db"

// historyFile is the prompt history, one JSON line per prompt.
const historyFile = "history.jsonl"

// convo is what agy's own records say about a conversation: where it ran
// and which conversation spawned it. Transcripts say none of it.
type convo struct {
	ID     string
	Parent string
	Title  string
	// Cwd is the workspace directory; Branch and Remote are its git branch
	// and origin as agy recorded them, empty outside a repository.
	Cwd, Branch, Remote string
	Created             time.Time
	// Known: the summaries database has the conversation, so what it says
	// is what agy recorded, not yet to come.
	Known bool
}

// readConvos reads every conversation of the app data directory app: the
// summaries database, with the prompt history filling in the workspace of
// conversations the database lacks. Both are agy's, so neither can fail a
// scan: one that is missing, locked or not in a shape skein reads adds
// nothing (ADR 0039). read is false when the database exists but could not
// be read whole: what was read from it may lack branches, repos and
// parents, so callers read its conversations again later. Only ctx ending
// is an error.
func readConvos(ctx context.Context, app string) (convos map[string]convo, read bool, err error) {
	out, serr := readSummaries(ctx, filepath.Join(app, SummariesFile))
	if out == nil {
		out = map[string]convo{}
	}
	hist, _ := readHistory(ctx, filepath.Join(app, historyFile))
	if err := ctx.Err(); err != nil {
		return nil, false, err
	}
	for id, cwd := range hist {
		c := out[id]
		if c.Cwd == "" {
			c.ID, c.Cwd = id, cwd
			out[id] = c
		}
	}
	return out, serr == nil, nil
}

// readSummaries reads the summaries database at path, read only. A missing
// database is an empty one; on an error, the rows read so far are returned
// with it.
func readSummaries(ctx context.Context, path string) (map[string]convo, error) {
	out := map[string]convo{}
	if _, err := os.Stat(path); errors.Is(err, fs.ErrNotExist) {
		return out, nil
	} else if err != nil {
		return out, err
	}
	// mode=ro never writes agy's tables. SQLite still needs the WAL's
	// shared memory index, so opening a WAL database while agy is not
	// running creates the -wal and -shm files beside it, as agy itself
	// would (ADR 0039). busy_timeout rides out agy writing to it.
	u := url.URL{Scheme: "file", Path: filepath.ToSlash(path), RawQuery: "mode=ro&_pragma=busy_timeout(2000)"}
	db, err := sql.Open("sqlite", u.String())
	if err != nil {
		return out, fmt.Errorf("%s: %w", path, err)
	}
	defer db.Close()
	rows, err := db.QueryContext(ctx, `SELECT conversation_id, title, workspace_uris, parent_conversation_id, raw_summary FROM conversation_summaries`)
	if err != nil {
		// Older databases have no parent column: parents are in
		// conversation_parents, read below.
		rows, err = db.QueryContext(ctx, `SELECT conversation_id, title, workspace_uris, '', raw_summary FROM conversation_summaries`)
	}
	if err != nil {
		return out, fmt.Errorf("%s: %w", path, err)
	}
	defer rows.Close()
	for rows.Next() {
		var (
			c                    convo
			id, title, uris, par sql.NullString
			summary              []byte
		)
		if err := rows.Scan(&id, &title, &uris, &par, &summary); err != nil || id.String == "" {
			continue
		}
		c.ID, c.Title, c.Parent, c.Known = id.String, strings.TrimSpace(title.String), par.String, true
		var list []string
		if json.Unmarshal([]byte(uris.String), &list) == nil && len(list) > 0 {
			c.Cwd = fileURIPath(list[0])
		}
		ws := decodeSummary(summary)
		if p := fileURIPath(ws.uri); p != "" {
			c.Cwd = p
		}
		c.Branch, c.Remote, c.Created = ws.branch, ws.remote, ws.created
		out[c.ID] = c
	}
	rerr := rows.Err()
	// Older databases name parents in a table of their own.
	if prow, err := db.QueryContext(ctx, `SELECT conversation_id, parent_id FROM conversation_parents`); err == nil {
		defer prow.Close()
		for prow.Next() {
			var id, parent sql.NullString
			if prow.Scan(&id, &parent) == nil {
				if c := out[id.String]; id.String != "" && c.Parent == "" {
					c.ID, c.Parent = id.String, parent.String
					out[id.String] = c
				}
			}
		}
	}
	if rerr != nil {
		return out, fmt.Errorf("%s: %w", path, rerr)
	}
	return out, nil
}

// readHistory returns the workspace of each conversation the prompt
// history at path names: the first one it was used in. A missing file is
// an empty history; lines that are not JSON are skipped.
func readHistory(ctx context.Context, path string) (map[string]string, error) {
	out := map[string]string{}
	f, err := os.Open(path)
	if errors.Is(err, fs.ErrNotExist) {
		return out, nil
	}
	if err != nil {
		return nil, err
	}
	defer f.Close()
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 0, 64<<10), 16<<20)
	for n := 0; sc.Scan(); n++ {
		if n%1024 == 0 {
			if err := ctx.Err(); err != nil {
				return nil, err
			}
		}
		var r struct {
			Conversation string `json:"conversationId"`
			Workspace    string `json:"workspace"`
		}
		if json.Unmarshal(sc.Bytes(), &r) != nil || r.Conversation == "" || !filepath.IsAbs(r.Workspace) {
			continue
		}
		if _, ok := out[r.Conversation]; !ok {
			out[r.Conversation] = r.Workspace
		}
	}
	return out, sc.Err()
}

// fileURIPath returns the local path of a file:// URI, "" for anything
// else.
func fileURIPath(uri string) string {
	u, err := url.Parse(uri)
	if err != nil || u.Scheme != "file" || u.Path == "" {
		return ""
	}
	p := filepath.FromSlash(u.Path)
	// file:///C:/x on Windows.
	if runtime.GOOS == "windows" && len(p) > 2 && p[0] == filepath.Separator && p[2] == ':' {
		p = p[1:]
	}
	if !filepath.IsAbs(p) {
		return ""
	}
	return filepath.Clean(p)
}

// workspace is what decodeSummary reads from a raw_summary.
type workspace struct {
	uri, branch, remote string
	created             time.Time
}

// decodeSummary reads a conversation's raw_summary, a protocol buffer
// whose schema agy does not publish (ADR 0039). Fields skein reads:
//
//	7 created  {1: seconds, 2: nanos}
//	9 workspace {1: workspace URI, 2: repository root URI,
//	             3: {1: owner/name, 2: origin URL}, 4: branch}
//
// Anything malformed is skipped: the summary only adds facts.
func decodeSummary(b []byte) workspace {
	var ws workspace
	for _, f := range wireFields(b) {
		switch {
		case f.num == 7 && f.bytes != nil && ws.created.IsZero():
			var sec, nano uint64
			for _, t := range wireFields(f.bytes) {
				switch t.num {
				case 1:
					sec = t.varint
				case 2:
					nano = t.varint
				}
			}
			if sec > 0 && sec < 1<<40 && nano < 1e9 {
				ws.created = time.Unix(int64(sec), int64(nano)).UTC()
			}
		case f.num == 9 && f.bytes != nil && ws.uri == "":
			for _, w := range wireFields(f.bytes) {
				switch {
				case w.num == 1 && w.bytes != nil:
					ws.uri = string(w.bytes)
				case w.num == 3 && w.bytes != nil:
					for _, r := range wireFields(w.bytes) {
						if r.num == 2 && r.bytes != nil {
							ws.remote = string(r.bytes)
						}
					}
				case w.num == 4 && w.bytes != nil:
					ws.branch = string(w.bytes)
				}
			}
		}
	}
	return ws
}

// wireField is one field of a protocol buffer message: a varint, or the
// bytes of a length-delimited field (nil for other wire types).
type wireField struct {
	num    uint64
	varint uint64
	bytes  []byte
}

// wireFields splits b into its fields, stopping at the first malformed
// one.
func wireFields(b []byte) []wireField {
	var out []wireField
	for len(b) > 0 {
		key, n := uvarint(b)
		if n <= 0 {
			return out
		}
		b = b[n:]
		f := wireField{num: key >> 3}
		if f.num == 0 {
			return out
		}
		switch key & 7 {
		case 0:
			v, n := uvarint(b)
			if n <= 0 {
				return out
			}
			f.varint, b = v, b[n:]
		case 1:
			if len(b) < 8 {
				return out
			}
			b = b[8:]
		case 2:
			l, n := uvarint(b)
			if n <= 0 || uint64(len(b)-n) < l {
				return out
			}
			f.bytes, b = b[n:n+int(l)], b[n+int(l):]
		case 5:
			if len(b) < 4 {
				return out
			}
			b = b[4:]
		default:
			return out
		}
		out = append(out, f)
	}
	return out
}

// uvarint decodes a base 128 varint; n <= 0 when b does not start with
// one.
func uvarint(b []byte) (v uint64, n int) {
	for i := 0; i < len(b) && i < 10; i++ {
		v |= uint64(b[i]&0x7f) << (7 * i)
		if b[i] < 0x80 {
			return v, i + 1
		}
	}
	return 0, 0
}
