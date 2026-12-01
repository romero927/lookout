// Package activity records what each Claude Code session did: which files
// it changed, and the tools it used in each turn. Everything comes from the
// session transcripts.
package activity

import (
	"fmt"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/romero927/lookout/internal/paths"
	"github.com/romero927/lookout/internal/transcript"
)

// FileChange is one file a session edited.
type FileChange struct {
	Path           string
	Edits          int  // successful edit tool calls
	Failed         int  // edit calls that returned an error
	Added, Removed int  // estimated lines
	Written        bool // created or overwritten with Write
	Subagent       bool // at least one edit came from a subagent
	Scratch        bool // in Claude Code's scratchpad: throwaway
	First, Last    time.Time
}

// Call is one step in a turn: a tool call, or (when Name is empty) a
// message Claude wrote.
type Call struct {
	ID      string // tool_use ID, for loading the full input and output
	Name    string
	Summary string // command, file or pattern
	Text    string // the message, for message steps
	User    bool   // a message you sent while Claude was working
	Agent   string // the subagent that made this step, if any
	At      time.Time
	Error   string        // the start of a failed call's output
	Took    time.Duration // from the call to its result; 0 until it returns
	// Added / Removed are the estimated lines an edit changed.
	Added, Removed int
	Fail           bool
	Subagent       bool
}

// Turn is everything between two prompts you typed.
type Turn struct {
	Start, End time.Time
	Prompt     string
	Command    string // slash command that opened the turn
	Model      string
	Calls      []Call
	Dropped    int // steps beyond maxCalls, not kept
	Tools      int // tool calls in the main conversation (Calls also holds messages)
	Queued     int // messages you sent while Claude was working
	SubTools   int // tool calls made by subagents
	Failed     int
	Files      []string // files edited, in first-edit order
	Output     int64    // output tokens
	Reply      string   // Claude's last text in the turn
}

// Session is one session's activity.
type Session struct {
	ID string
	// AgentTasks maps a subagent's ID to the first line of the task it
	// was given.
	AgentTasks map[string]string
	Turns      []Turn       // newest first
	Files      []FileChange // most recently edited first
	// Scratch are files edited in Claude Code's scratchpad, kept apart
	// from Files: usually throwaway, sometimes a plan worth reading.
	// Most recently edited first.
	Scratch []FileChange
	// Actions are calls that probably changed something besides files:
	// pushes, API writes, deploys, MCP tools that create or send. Newest first.
	Actions []Action
	// Dirs are folders the session worked in besides its own: where its
	// commands ran (cd, git -C) and where it edited files. Most recent first.
	Dirs []string
}

const (
	maxTurns  = 100
	maxCalls  = 300
	maxPrompt = 8000
	maxReply  = 8000 // Claude's final message in a turn
	maxStep   = 4000 // each message along the way
)

var editTools = map[string]bool{"Edit": true, "Write": true, "MultiEdit": true, "NotebookEdit": true}

type pending struct {
	turn           *turn
	call           int // index in turn.calls, -1 if not kept
	file           string
	added, removed int
	action         *Action
}

type turn struct {
	Turn
	seen  map[string]bool
	files map[string]bool
}

type session struct {
	turns   []*turn
	files   map[string]*FileChange
	actions []*Action          // oldest first
	pending map[string]pending // tool_use id -> call
	tools   map[string]bool    // tool_use ids already counted
	ctx     ctxState
	agents  map[string]string // subagent ID -> task
	dirs    []string          // see Session.Dirs; oldest first
	// prompted is when you last sent the session a message: a prompt,
	// a slash command, or a message queued while Claude worked.
	prompted time.Time
	first    string // the first prompt you typed (not a slash command)
	prompts  int    // prompts and slash commands, kept past maxTurns
}

// Engine tracks every session. Safe for concurrent use.
type Engine struct {
	mu       sync.Mutex
	sessions map[string]*session
}

// New returns an empty Engine.
func New() *Engine { return &Engine{sessions: map[string]*session{}} }

// Observe feeds one transcript record into the engine.
func (e *Engine) Observe(r transcript.Record, src transcript.Source) {
	sub := r.Sidechain || src.IsSubagent
	sid := r.SessionID
	if src.IsSubagent || sid == "" {
		sid = src.SessionID
	}
	if sid == "" {
		return
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	if r.Kind == transcript.KindReset {
		if !src.IsSubagent {
			// The transcript is read again from the start (its subagent
			// files too): start over rather than add every turn twice.
			delete(e.sessions, sid)
		}
		return
	}
	s := e.sessions[sid]
	if s == nil {
		s = &session{files: map[string]*FileChange{}, pending: map[string]pending{}, tools: map[string]bool{}, agents: map[string]string{}}
		e.sessions[sid] = s
	}
	if !sub {
		s.ctx.observe(r)
	}
	agent := ""
	if sub {
		agent = agentID(r, src)
		if r.Kind == transcript.KindUser && r.Prompt != "" && s.agents[agent] == "" {
			line, _, _ := strings.Cut(strings.TrimSpace(r.Prompt), "\n")
			s.agents[agent] = clip(line, 200)
		}
	}
	switch r.Kind {
	case transcript.KindQueued:
		if !sub && r.Timestamp.After(s.prompted) {
			s.prompted = r.Timestamp
		}
		if t := s.current(sub, r.Timestamp); t != nil && !sub {
			if len(t.Calls) < maxCalls {
				t.Calls = append(t.Calls, Call{Text: clip(r.Prompt, maxPrompt), User: true, At: r.Timestamp})
				t.Queued++
			} else {
				t.Dropped++
			}
		}
	case transcript.KindUser:
		if r.IsHumanPrompt() && !sub {
			s.newTurn(r)
			return
		}
		if r.Interrupt && !sub && !r.Sidechain && r.Timestamp.After(s.prompted) {
			s.prompted = r.Timestamp // pressing Esc is turning to it too
		}
		for _, tr := range r.ToolResults {
			p, ok := s.pending[tr.ToolUseID]
			if !ok {
				continue
			}
			delete(s.pending, tr.ToolUseID)
			if a := p.action; a != nil {
				a.Done, a.Fail = true, tr.IsError
				if tr.IsError {
					a.Error = errorExcerpt(tr.Text)
				}
			}
			if p.turn != nil && p.call >= 0 && p.call < len(p.turn.Calls) {
				if c := &p.turn.Calls[p.call]; !c.At.IsZero() && r.Timestamp.After(c.At) {
					c.Took = r.Timestamp.Sub(c.At)
				}
			}
			if !tr.IsError {
				continue
			}
			if p.turn != nil {
				p.turn.Failed++
				if p.call >= 0 && p.call < len(p.turn.Calls) {
					p.turn.Calls[p.call].Fail = true
					p.turn.Calls[p.call].Error = errorExcerpt(tr.Text)
				}
			}
			if f := s.files[p.file]; f != nil {
				f.Failed++
				f.Edits--
				f.Added -= p.added
				f.Removed -= p.removed
			}
		}
	case transcript.KindAssistant:
		if r.Model == transcript.SyntheticModel {
			return
		}
		t := s.current(sub, r.Timestamp)
		if t != nil && sub && r.Text != "" {
			textKey := fmt.Sprintf("t:%s:%d:%.64s", r.UsageKey(), len(r.Text), r.Text)
			if !t.seen[textKey] {
				t.seen[textKey] = true
				if len(t.Calls) < maxCalls {
					t.Calls = append(t.Calls, Call{Text: clip(r.Text, maxStep), Agent: agent, Subagent: true, At: r.Timestamp})
				} else {
					t.Dropped++
				}
			}
		}
		if t != nil && !sub {
			if key := r.UsageKey(); !t.seen[key] {
				t.seen[key] = true
				t.Output += r.Usage.Output
			}
			if r.Model != "" {
				t.Model = r.Model
			}
			textKey := fmt.Sprintf("t:%s:%d:%.64s", r.UsageKey(), len(r.Text), r.Text)
			if r.Text != "" && !t.seen[textKey] {
				t.seen[textKey] = true
				t.Reply = clip(r.Text, maxReply)
				if len(t.Calls) < maxCalls {
					t.Calls = append(t.Calls, Call{Text: clip(r.Text, maxStep), At: r.Timestamp})
				} else {
					t.Dropped++
				}
			}
		}
		if t != nil && r.Timestamp.After(t.End) {
			t.End = r.Timestamp
		}
		for _, tu := range r.ToolUses {
			if tu.ID != "" {
				if s.tools[tu.ID] {
					continue
				}
				s.tools[tu.ID] = true
			}
			p := pending{turn: t, call: -1}
			if t != nil {
				if sub {
					t.SubTools++
				} else {
					t.Tools++
				}
				if len(t.Calls) < maxCalls {
					p.call = len(t.Calls)
					t.Calls = append(t.Calls, Call{ID: tu.ID, Name: tu.Name, Summary: summary(tu), Subagent: sub, Agent: agent, At: r.Timestamp, Added: tu.Added, Removed: tu.Removed})
				} else {
					t.Dropped++
				}
			}
			if kind := ActionKind(tu); kind != "" {
				p.action = &Action{ID: tu.ID, Tool: tu.Name, Kind: kind, Summary: summary(tu), At: r.Timestamp, Agent: agent, Subagent: sub}
				s.actions = append(s.actions, p.action)
				if len(s.actions) > maxActions {
					s.actions = s.actions[len(s.actions)-maxActions:]
				}
			}
			if tu.Command != "" {
				for _, d := range commandDirs(tu.Command, r.Cwd) {
					s.addDir(d)
				}
			}
			// Scratchpad files are throwaway: leave them out of the session's
			// folders and changed files (they are listed apart, in Scratch).
			// The turn still lists them.
			scratch := paths.IsScratchpad(tu.FilePath)
			if editTools[tu.Name] && filepath.IsAbs(tu.FilePath) && !scratch {
				s.addDir(filepath.Dir(tu.FilePath))
			}
			if editTools[tu.Name] && tu.FilePath != "" && t != nil && !t.files[tu.FilePath] {
				t.files[tu.FilePath] = true
				t.Files = append(t.Files, tu.FilePath)
			}
			if editTools[tu.Name] && tu.FilePath != "" {
				f := s.files[tu.FilePath]
				if f == nil {
					f = &FileChange{Path: tu.FilePath, First: r.Timestamp, Scratch: scratch}
					s.files[tu.FilePath] = f
				}
				f.Edits++
				f.Added += tu.Added
				f.Removed += tu.Removed
				f.Written = f.Written || tu.Whole
				f.Subagent = f.Subagent || sub
				if r.Timestamp.After(f.Last) {
					f.Last = r.Timestamp
				}
				p.file, p.added, p.removed = tu.FilePath, tu.Added, tu.Removed
			}
			if tu.ID != "" {
				s.pending[tu.ID] = p
			}
		}
	}
}

func (s *session) newTurn(r transcript.Record) {
	if r.Timestamp.After(s.prompted) {
		s.prompted = r.Timestamp
	}
	if p := strings.TrimSpace(r.Prompt); p != "" || r.Command != "" {
		s.prompts++
		if s.first == "" && p != "" && r.Command == "" {
			line, _, _ := strings.Cut(p, "\n")
			s.first = clip(line, 200)
		}
	}
	s.turns = append(s.turns, &turn{
		Turn: Turn{Start: r.Timestamp, End: r.Timestamp, Prompt: clip(r.Prompt, maxPrompt), Command: r.Command},
		seen: map[string]bool{}, files: map[string]bool{},
	})
	if len(s.turns) > maxTurns {
		s.turns = s.turns[len(s.turns)-maxTurns:]
	}
	// Results for calls in dropped turns will never matter.
	if len(s.pending) > 1000 {
		s.pending = map[string]pending{}
	}
}

// current is the turn a record from at belongs to. Subagent records go to
// the last turn that started by then (their file may be read after later
// turns); main-chain records before any prompt start an untitled turn.
func (s *session) current(sub bool, at time.Time) *turn {
	if len(s.turns) == 0 {
		if sub {
			return nil
		}
		s.newTurn(transcript.Record{})
	}
	if sub && !at.IsZero() {
		for i := len(s.turns) - 1; i > 0; i-- {
			if st := s.turns[i].Start; st.IsZero() || !st.After(at) {
				return s.turns[i]
			}
		}
		return s.turns[0]
	}
	return s.turns[len(s.turns)-1]
}

// Brief is a short summary of a session, cheap enough to build for every
// running session on each refresh.
type Brief struct {
	Prompted time.Time // when you last sent it a message
	Prompt   string    // the latest prompt (or slash command), first line
	First    string    // the first prompt you typed, first line: what the session was about
	Prompts  int       // how many prompts and slash commands you sent
	Doing    string    // the main-conversation tool call still running, e.g. "Bash: run the tests"
	Files    int       // files edited this session
}

// Brief summarises one session; the zero Brief if it is unknown.
func (e *Engine) Brief(id string) Brief {
	e.mu.Lock()
	defer e.mu.Unlock()
	s := e.sessions[id]
	if s == nil {
		return Brief{}
	}
	b := Brief{Prompted: s.prompted, First: s.first, Prompts: s.prompts}
	for _, f := range s.files {
		if f.Edits > 0 && !f.Scratch {
			b.Files++
		}
	}
	for i := len(s.turns) - 1; i >= 0; i-- {
		t := s.turns[i]
		if p := strings.TrimSpace(t.Prompt); p != "" || t.Command != "" {
			if p == "" {
				p = t.Command
			}
			line, _, _ := strings.Cut(p, "\n")
			b.Prompt = clip(line, 200)
			break
		}
	}
	if n := len(s.turns); n > 0 {
		calls := s.turns[n-1].Calls
		for i := len(calls) - 1; i >= 0; i-- {
			c := calls[i]
			if c.Subagent || c.User {
				continue
			}
			if c.ID == "" {
				break // a message after the last call: the call returned
			}
			if _, open := s.pending[c.ID]; open {
				b.Doing = c.Name
				if c.Summary != "" {
					b.Doing += ": " + c.Summary
				}
			}
			break
		}
	}
	return b
}

// Session returns a copy of one session's activity.
func (e *Engine) Session(id string) Session {
	e.mu.Lock()
	defer e.mu.Unlock()
	out := Session{ID: id, AgentTasks: map[string]string{}}
	s := e.sessions[id]
	if s == nil {
		return out
	}
	for k, v := range s.agents {
		out.AgentTasks[k] = v
	}
	for i := len(s.dirs) - 1; i >= 0; i-- {
		out.Dirs = append(out.Dirs, s.dirs[i])
	}
	for i := len(s.turns) - 1; i >= 0; i-- {
		t := s.turns[i].Turn
		t.Calls = append([]Call(nil), t.Calls...)
		// Subagent transcripts are separate files, read after the main
		// one: put every step back in time order.
		sort.SliceStable(t.Calls, func(a, b int) bool { return t.Calls[a].At.Before(t.Calls[b].At) })
		t.Files = append([]string(nil), t.Files...)
		out.Turns = append(out.Turns, t)
	}
	for i := len(s.actions) - 1; i >= 0; i-- {
		out.Actions = append(out.Actions, *s.actions[i])
	}
	// Subagent transcripts are read after the main one: newest first by time.
	sort.SliceStable(out.Actions, func(i, j int) bool { return out.Actions[i].At.After(out.Actions[j].At) })
	for _, f := range s.files {
		switch {
		case f.Edits == 0 && f.Failed == 0:
		case f.Scratch:
			out.Scratch = append(out.Scratch, *f)
		default:
			out.Files = append(out.Files, *f)
		}
	}
	byLast := func(fs []FileChange) {
		sort.Slice(fs, func(i, j int) bool {
			if !fs[i].Last.Equal(fs[j].Last) {
				return fs[i].Last.After(fs[j].Last)
			}
			return fs[i].Path < fs[j].Path
		})
	}
	byLast(out.Files)
	byLast(out.Scratch)
	return out
}

// summary is a one-line description of a tool call.
func summary(tu transcript.ToolUse) string {
	switch {
	case tu.Command != "" && strings.TrimSpace(tu.Detail) != "":
		// Bash: the description Claude gave says what the command is for;
		// the command itself is shown when the step is opened.
		line, _, _ := strings.Cut(strings.TrimSpace(tu.Detail), "\n")
		return line
	case tu.Command != "":
		line, _, _ := strings.Cut(strings.TrimSpace(tu.Command), "\n")
		return line
	case tu.FilePath != "":
		return filepath.Base(tu.FilePath)
	default:
		line, _, _ := strings.Cut(strings.TrimSpace(tu.Detail), "\n")
		return line
	}
}

func clip(s string, n int) string {
	if len(s) <= n {
		return s
	}
	for n > 0 && s[n]&0xC0 == 0x80 {
		n-- // don't cut a character in half
	}
	return s[:n] + "…"
}

// agentID names the subagent a record came from: its agentId, or the
// transcript file name (agent-<id>.jsonl).
func agentID(r transcript.Record, src transcript.Source) string {
	if r.AgentID != "" {
		return r.AgentID
	}
	base := strings.TrimSuffix(filepath.Base(src.Path), ".jsonl")
	if id := strings.TrimPrefix(base, "agent-"); id != "" && id != "." {
		return id
	}
	return "subagent"
}

// errorExcerpt keeps the most telling lines of a failed call's output.
func errorExcerpt(s string) string {
	s = strings.TrimSpace(s)
	s = strings.TrimPrefix(s, "<tool_use_error>")
	s = strings.TrimSuffix(s, "</tool_use_error>")
	lines := strings.Split(strings.TrimSpace(s), "\n")
	if len(lines) > 4 {
		lines = append(lines[:3], "…")
	}
	return clip(strings.Join(lines, "\n"), 400)
}
