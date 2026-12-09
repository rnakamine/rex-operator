package agent

import (
	"context"
	"encoding/json"
	"fmt"
	"testing"
	"time"
)

// fakeRex answers the API calls the observer makes from fixed data.
type fakeRex struct {
	clients  []rexClient
	sessions map[string][]string // session ID -> block IDs
	screens  map[string]string
	records  map[string][]rexProgramRecord
}

func (f *fakeRex) Call(_ context.Context, method string, params any, out any) error {
	var resp any
	p, _ := params.(map[string]any)
	switch method {
	case "client.list":
		resp = map[string]any{"clients": f.clients}
	case "session.list":
		sessions := make([]rexSession, 0, len(f.sessions))
		for id := range f.sessions {
			sessions = append(sessions, rexSession{SessionID: id, Label: "label-" + id})
		}
		resp = map[string]any{"sessions": sessions}
	case "session.list_blocks":
		ids := f.sessions[p["session_id"].(string)]
		blocks := make([]rexBlock, 0, len(ids))
		for _, id := range ids {
			blocks = append(blocks, rexBlock{BlockID: id, CreatorName: terminalCreator})
		}
		resp = map[string]any{"blocks": blocks}
	case "block.method":
		id := p["block_id"].(string)
		switch p["method"] {
		case "program_status":
			resp = map[string]any{"records": f.records[id]}
		case "format":
			resp = rexFormat{Content: f.screens[id], Total: int64(len(f.screens[id]))}
		default:
			return fmt.Errorf("unexpected block method %v", p["method"])
		}
	default:
		return fmt.Errorf("unexpected method %s", method)
	}
	b, _ := json.Marshal(resp)
	return json.Unmarshal(b, out)
}

func TestObserver(t *testing.T) {
	t0 := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	now := t0
	rex := &fakeRex{
		sessions: map[string][]string{"session:a": {"block:a1"}, "session:b": {"block:b1"}},
		screens:  map[string]string{"block:a1": "$ ", "block:b1": "$ "},
		records:  map[string][]rexProgramRecord{},
	}
	o := NewObserver(rex)
	o.Now = func() time.Time { return now }
	o.started = t0
	ctx := context.Background()

	step := func(d time.Duration) map[string]Session {
		now = now.Add(d)
		o.Poll(ctx)
		out := map[string]Session{}
		for _, s := range o.Status().Sessions {
			out[s.ID] = s
		}
		return out
	}

	st := step(time.Minute)
	if !st["a"].LastActivityTime.Equal(t0) || st["a"].Label != "label-session:a" {
		t.Fatalf("first poll should only set a baseline: %+v", st["a"])
	}

	rex.screens["block:a1"] = "$ ls\nfoo\n$ "
	st = step(time.Minute)
	if !st["a"].LastActivityTime.Equal(now) || !st["b"].LastActivityTime.Equal(t0) {
		t.Fatalf("output counts for its own session only: a=%v b=%v", st["a"].LastActivityTime, st["b"].LastActivityTime)
	}

	rex.records["block:b1"] = []rexProgramRecord{{State: "working", App: "coding-agent", UpdatedAt: now}}
	st = step(time.Minute)
	if st["b"].AgentState != StateWorking || !st["b"].LastActivityTime.Equal(now) || st["a"].AgentState != StateNone {
		t.Fatalf("a working program is activity of its session: %+v", st)
	}

	blockedAt := now.Add(30 * time.Second)
	rex.records["block:b1"] = []rexProgramRecord{{State: "blocked", Kind: "permission", App: "coding-agent", UpdatedAt: blockedAt}}
	st = step(time.Minute)
	if st["b"].AgentState != StateWaiting || !st["b"].WaitingSince.Equal(blockedAt) || st["b"].Programs[0].Kind != "permission" {
		t.Fatalf("a blocked program waits since its report: %+v", st["b"])
	}

	rex.clients = []rexClient{{ClientID: "client:1", ConnectionState: "connected", SessionIDs: []string{"session:b"}}}
	st = step(time.Minute)
	if st["b"].AttachedClients != 1 || !st["b"].LastActivityTime.Equal(now) || st["a"].AttachedClients != 0 {
		t.Fatalf("a client attaching is activity of that session: %+v", st)
	}
	rex.clients = nil
	st = step(time.Minute)
	if !st["b"].WaitingSince.Equal(now.Add(-time.Minute)) {
		t.Fatalf("waiting restarts when the last client leaves: %+v", st["b"])
	}

	rex.sessions["session:b"] = append(rex.sessions["session:b"], "block:b2")
	rex.screens["block:b2"] = "building..."
	st = step(time.Minute)
	rex.screens["block:b2"] = "building... done"
	st = step(time.Minute)
	if !st["b"].WaitingSince.Equal(now) {
		t.Fatalf("output in a pane without status holds the session: %+v", st["b"])
	}

	delete(rex.sessions, "session:a")
	rex.sessions["session:c"] = []string{"block:c1"}
	st = step(time.Minute)
	if _, ok := st["a"]; ok {
		t.Fatalf("a closed session must disappear")
	}
	if !st["c"].LastActivityTime.Equal(now) {
		t.Fatalf("a new session is activity: %+v", st["c"])
	}
}
