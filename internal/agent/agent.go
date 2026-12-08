// Package agent observes a Rex server from inside the session Pod and reports
// the activity the operator uses to decide when to suspend.
package agent

import (
	"context"
	"crypto/sha256"
	"sort"
	"sync"
	"time"
)

// Status is served at /status and read by the operator.
type Status struct {
	ObservedTime     time.Time `json:"observedTime"`
	ServerUp         bool      `json:"serverUp"`
	Error            string    `json:"error,omitempty"`
	LastActivityTime time.Time `json:"lastActivityTime"`
	AttachedClients  int       `json:"attachedClients"`
	// AgentState is Working, Waiting or None, from OSC 7501 program status.
	AgentState   string    `json:"agentState"`
	WaitingSince time.Time `json:"waitingSince,omitzero"`
	Programs     []Program `json:"programs,omitempty"`
	// Sessions are the labels of the Rex sessions on the server.
	Sessions    []string `json:"sessions,omitempty"`
	TailnetName string   `json:"tailnetName,omitempty"`
}

type Program struct {
	Session   string    `json:"session,omitempty"`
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

type blockState struct {
	signature  [32]byte
	lastChange time.Time
	reporting  bool
}

// Observer polls the Rex server and keeps the activity timeline between polls.
type Observer struct {
	API     RexAPI
	Tailnet func(context.Context) (string, error)
	Now     func() time.Time

	// EnsureSession, when set, creates the Pod's one Rex session whenever the server has none:
	// on first start, and after the user closed it.
	EnsureSession func(context.Context) error

	mu         sync.Mutex
	started    time.Time
	blocks     map[string]*blockState
	clients    map[string]bool
	lastActive time.Time
	lastClient time.Time
	status     Status
}

func NewObserver(api RexAPI) *Observer {
	o := &Observer{API: api, Now: time.Now, blocks: map[string]*blockState{}, clients: map[string]bool{}}
	o.started = o.Now()
	o.lastActive = o.started
	o.status = Status{ObservedTime: o.started, LastActivityTime: o.started, AgentState: StateNone}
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
	if err == nil && len(snap.sessions) == 0 && o.EnsureSession != nil {
		err = o.EnsureSession(ctx)
		if err == nil {
			snap, err = o.snapshot(ctx)
		}
	}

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
	if o.Tailnet != nil {
		// Best effort: the name only helps clients find the session.
		if name, err := o.Tailnet(ctx); err == nil {
			o.status.TailnetName = name
		}
	}
}

type blockSnapshot struct {
	id        string
	signature [32]byte
	records   []rexProgramRecord
}

type snapshot struct {
	clients  []rexClient
	sessions map[string]string
	blocks   map[string][]blockSnapshot
}

func (o *Observer) snapshot(ctx context.Context) (snapshot, error) {
	s := snapshot{sessions: map[string]string{}, blocks: map[string][]blockSnapshot{}}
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
		s.sessions[sess.SessionID] = sess.Label
		var bl struct {
			Blocks []rexBlock `json:"blocks"`
		}
		if err := o.API.Call(ctx, "session.list_blocks", map[string]any{"session_id": sess.SessionID}, &bl); err != nil {
			// The session may have closed between the two calls.
			continue
		}
		for _, b := range bl.Blocks {
			if b.CreatorName != terminalCreator {
				continue
			}
			bs, err := o.readBlock(ctx, sess.SessionID, b.BlockID)
			if err != nil {
				continue
			}
			s.blocks[sess.SessionID] = append(s.blocks[sess.SessionID], bs)
		}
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
	active := func(t time.Time) {
		if t.After(o.lastActive) {
			o.lastActive = t
		}
	}

	attached := 0
	seen := map[string]bool{}
	for _, c := range s.clients {
		if c.ConnectionState == "lost" || len(c.SessionIDs) == 0 {
			continue
		}
		attached++
		seen[c.ClientID] = true
		if !o.clients[c.ClientID] {
			active(now)
		}
	}
	o.clients = seen
	if attached > 0 {
		o.lastClient = now
	}

	var programs []Program
	working, reporting := false, false
	var latestRecord, latestQuiet time.Time
	alive := map[string]*blockState{}
	for sessionID, blocks := range s.blocks {
		for _, b := range blocks {
			st, known := o.blocks[b.id]
			if !known {
				st = &blockState{signature: b.signature, lastChange: now}
				// A new terminal is activity; terminals found on the first poll are not.
				if len(o.blocks) > 0 || o.status.ServerUp {
					active(now)
				} else {
					st.lastChange = o.started
				}
			} else if st.signature != b.signature {
				st.signature = b.signature
				st.lastChange = now
				active(now)
			}
			st.reporting = len(b.records) > 0
			alive[b.id] = st
			if !st.reporting && st.lastChange.After(latestQuiet) {
				latestQuiet = st.lastChange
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
					Session: s.sessions[sessionID], Block: b.id, App: app, State: r.State, Kind: r.Kind,
					Title: truncate(r.Title, maxMessage), Message: truncate(r.Msg, maxMessage), UpdatedAt: r.UpdatedAt,
				})
			}
		}
	}
	o.blocks = alive
	active(latestRecord)

	state := StateNone
	var waitingSince time.Time
	switch {
	case working:
		state = StateWorking
		active(now)
	case reporting:
		state = StateWaiting
		// Output from terminals without status, such as a build, also holds the session.
		waitingSince = maxTime(o.started, latestRecord, o.lastClient, latestQuiet)
	}

	sessions := make([]string, 0, len(s.sessions))
	for _, label := range s.sessions {
		sessions = append(sessions, label)
	}
	sort.Strings(sessions)

	o.status = Status{
		Sessions:         sessions,
		ObservedTime:     now,
		ServerUp:         true,
		LastActivityTime: o.lastActive,
		AttachedClients:  attached,
		AgentState:       state,
		WaitingSince:     waitingSince,
		Programs:         programs,
		TailnetName:      o.status.TailnetName,
	}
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
