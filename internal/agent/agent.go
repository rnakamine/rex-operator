// Package agent observes the rex-server from inside its Pod and reports, per Rex
// session, the activity the operator uses to decide when to suspend a worker.
package agent

import (
	"context"
	"crypto/sha256"
	"slices"
	"strings"
	"sync"
	"time"
)

// Status is served at /status and read by the operator.
type Status struct {
	ObservedTime time.Time `json:"observedTime"`
	ServerUp     bool      `json:"serverUp"`
	Error        string    `json:"error,omitempty"`
	// Sessions are all sessions on the server, sorted by ID.
	Sessions []Session `json:"sessions"`
}

// Session is the activity of one Rex session.
type Session struct {
	// ID is the Rex session ID without its "session:" prefix, as in RexSession's session-id label.
	ID               string    `json:"id"`
	Label            string    `json:"label"`
	LastActivityTime time.Time `json:"lastActivityTime"`
	AttachedClients  int       `json:"attachedClients"`
	// AgentState is Working, Waiting or None, from OSC 7501 program status.
	AgentState   string    `json:"agentState"`
	WaitingSince time.Time `json:"waitingSince,omitzero"`
	Programs     []Program `json:"programs,omitempty"`
}

type Program struct {
	Block     string    `json:"block,omitempty"`
	App       string    `json:"app,omitempty"`
	State     string    `json:"state"`
	Kind      string    `json:"kind,omitempty"`
	Title     string    `json:"title,omitempty"`
	Message   string    `json:"message,omitempty"`
	UpdatedAt time.Time `json:"updatedAt"`
}

const (
	StateWorking = "Working"
	StateWaiting = "Waiting"
	StateNone    = "None"
)

// tailBytes is how much of the end of each terminal is hashed to detect output.
const tailBytes = 4096

const maxMessage = 256

// SessionID strips the "session:" prefix of a Rex session ID.
func SessionID(rexID string) string { return strings.TrimPrefix(rexID, "session:") }

type blockState struct {
	signature  [32]byte
	lastChange time.Time
}

type sessionState struct {
	lastActive time.Time
	lastClient time.Time
	clients    map[string]bool
	blocks     map[string]*blockState
}

// Observer polls the Rex server and keeps each session's activity timeline between polls.
type Observer struct {
	API RexAPI
	Now func() time.Time

	mu       sync.Mutex
	started  time.Time
	polled   bool
	sessions map[string]*sessionState
	status   Status
}

func NewObserver(api RexAPI) *Observer {
	o := &Observer{API: api, Now: time.Now, sessions: map[string]*sessionState{}}
	o.started = o.Now()
	o.status = Status{ObservedTime: o.started}
	return o
}

func (o *Observer) Status() Status {
	o.mu.Lock()
	defer o.mu.Unlock()
	return o.status
}

// Poll reads the server once and updates the status.
func (o *Observer) Poll(ctx context.Context) {
	snap, err := o.snapshot(ctx)

	o.mu.Lock()
	defer o.mu.Unlock()
	now := o.Now()
	if err != nil {
		o.status.ObservedTime = now
		o.status.ServerUp = false
		o.status.Error = err.Error()
		return
	}
	o.apply(now, snap)
}

type blockSnapshot struct {
	id        string
	signature [32]byte
	records   []rexProgramRecord
}

type sessionSnapshot struct {
	id     string
	label  string
	blocks []blockSnapshot
}

type snapshot struct {
	clients  []rexClient
	sessions []sessionSnapshot
}

func (o *Observer) snapshot(ctx context.Context) (snapshot, error) {
	var s snapshot
	var cl struct {
		Clients []rexClient `json:"clients"`
	}
	if err := o.API.Call(ctx, "client.list", map[string]any{}, &cl); err != nil {
		return s, err
	}
	s.clients = cl.Clients

	var sl struct {
		Sessions []rexSession `json:"sessions"`
	}
	if err := o.API.Call(ctx, "session.list", map[string]any{}, &sl); err != nil {
		return s, err
	}
	for _, sess := range sl.Sessions {
		ss := sessionSnapshot{id: sess.SessionID, label: sess.Label}
		var bl struct {
			Blocks []rexBlock `json:"blocks"`
		}
		if err := o.API.Call(ctx, "session.list_blocks", map[string]any{"session_id": sess.SessionID}, &bl); err == nil {
			for _, b := range bl.Blocks {
				if b.CreatorName != terminalCreator {
					continue
				}
				if bs, err := o.readBlock(ctx, sess.SessionID, b.BlockID); err == nil {
					ss.blocks = append(ss.blocks, bs)
				}
			}
		}
		s.sessions = append(s.sessions, ss)
	}
	return s, nil
}

func (o *Observer) readBlock(ctx context.Context, sessionID, blockID string) (blockSnapshot, error) {
	bs := blockSnapshot{id: blockID}
	call := func(method string, args any, out any) error {
		return o.API.Call(ctx, "block.method", map[string]any{
			"session_id": sessionID, "block_id": blockID, "method": method, "args": args,
		}, out)
	}
	var ps struct {
		Records []rexProgramRecord `json:"records"`
	}
	if err := call("program_status", map[string]any{}, &ps); err != nil {
		return bs, err
	}
	bs.records = ps.Records

	var f rexFormat
	if err := call("format", map[string]any{"trim": true, "max_bytes": tailBytes}, &f); err != nil {
		return bs, err
	}
	tail := f.Content
	if f.ID != 0 && f.Total > tailBytes {
		// The start of the scrollback stops changing once it is full, so hash the end.
		var blob rexBlob
		if err := call("blob_read", map[string]any{"id": f.ID, "offset": f.Total - tailBytes, "max_bytes": 2 * tailBytes}, &blob); err == nil {
			tail = blob.Data
		}
	}
	bs.signature = sha256.Sum256([]byte(tail))
	return bs, nil
}

func (o *Observer) apply(now time.Time, s snapshot) {
	// Sessions and terminals found on the first poll set a baseline; later ones are activity.
	baseline := !o.polled
	o.polled = true

	attachedBy := map[string][]string{}
	for _, c := range s.clients {
		if c.ConnectionState == "lost" {
			continue
		}
		for _, sid := range c.SessionIDs {
			attachedBy[sid] = append(attachedBy[sid], c.ClientID)
		}
	}

	seen := map[string]*sessionState{}
	out := make([]Session, 0, len(s.sessions))
	for _, ss := range s.sessions {
		st, known := o.sessions[ss.id]
		if !known {
			start := now
			if baseline {
				start = o.started
			}
			st = &sessionState{lastActive: start, clients: map[string]bool{}, blocks: map[string]*blockState{}}
		}
		seen[ss.id] = st
		out = append(out, st.update(now, ss, attachedBy[ss.id], baseline))
	}
	o.sessions = seen
	slices.SortFunc(out, func(a, b Session) int { return strings.Compare(a.ID, b.ID) })
	o.status = Status{ObservedTime: now, ServerUp: true, Sessions: out}
}

func (st *sessionState) update(now time.Time, ss sessionSnapshot, clients []string, baseline bool) Session {
	active := func(t time.Time) {
		if t.After(st.lastActive) {
			st.lastActive = t
		}
	}

	attached := map[string]bool{}
	for _, id := range clients {
		attached[id] = true
		if !st.clients[id] {
			active(now)
		}
	}
	st.clients = attached
	if len(attached) > 0 {
		st.lastClient = now
	}

	var programs []Program
	working, reporting := false, false
	var latestRecord, latestQuiet time.Time
	blocks := map[string]*blockState{}
	for _, b := range ss.blocks {
		bst, known := st.blocks[b.id]
		switch {
		case !known && baseline:
			bst = &blockState{signature: b.signature, lastChange: st.lastActive}
		case !known:
			bst = &blockState{signature: b.signature, lastChange: now}
			active(now)
		case bst.signature != b.signature:
			bst.signature = b.signature
			bst.lastChange = now
			active(now)
		}
		blocks[b.id] = bst
		if len(b.records) == 0 && bst.lastChange.After(latestQuiet) {
			latestQuiet = bst.lastChange
		}
		for _, r := range b.records {
			reporting = true
			if r.State == "working" {
				working = true
			}
			if r.UpdatedAt.After(latestRecord) {
				latestRecord = r.UpdatedAt
			}
			app := r.EffectiveApp
			if app == "" {
				app = r.App
			}
			programs = append(programs, Program{
				Block: b.id, App: app, State: r.State, Kind: r.Kind,
				Title: truncate(r.Title, maxMessage), Message: truncate(r.Msg, maxMessage), UpdatedAt: r.UpdatedAt,
			})
		}
	}
	st.blocks = blocks
	active(latestRecord)

	out := Session{ID: SessionID(ss.id), Label: ss.label, AttachedClients: len(attached), AgentState: StateNone, Programs: programs}
	switch {
	case working:
		out.AgentState = StateWorking
		active(now)
	case reporting:
		out.AgentState = StateWaiting
		// Output from terminals without status, such as a build, also holds the session.
		out.WaitingSince = maxTime(latestRecord, st.lastClient, latestQuiet)
	}
	out.LastActivityTime = st.lastActive
	return out
}

func maxTime(ts ...time.Time) time.Time {
	var m time.Time
	for _, t := range ts {
		if t.After(m) {
			m = t
		}
	}
	return m
}

func truncate(s string, n int) string {
	r := []rune(s)
	if len(r) <= n {
		return s
	}
	return string(r[:n-1]) + "…"
}
