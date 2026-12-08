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
	noSession bool
	clients   []rexClient
	screens   map[string]string
	records   map[string][]rexProgramRecord
}

func (f *fakeRex) Call(_ context.Context, method string, params any, out any) error {
	var resp any
	p, _ := params.(map[string]any)
	switch method {
	case "client.list":
		resp = map[string]any{"clients": f.clients}
	case "session.list":
		var sessions []rexSession
		if !f.noSession {
			sessions = []rexSession{{SessionID: "session:1", Label: "main"}}
		}
		resp = map[string]any{"sessions": sessions}
	case "session.list_blocks":
		blocks := make([]rexBlock, 0, len(f.screens))
		for id := range f.screens {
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
	rex := &fakeRex{screens: map[string]string{"block:a": "$ "}}
	o := NewObserver(rex)
	o.Now = func() time.Time { return now }
	o.started = t0
	o.lastActive = t0
	ctx := context.Background()

	step := func(d time.Duration) Status {
		now = now.Add(d)
		o.Poll(ctx)
		return o.Status()
	}

	st := step(time.Minute)
	if !st.LastActivityTime.Equal(t0) || st.AgentState != StateNone {
		t.Fatalf("first poll should only set a baseline: %+v", st)
	}

	rex.screens["block:a"] = "$ ls\nfoo\n$ "
	st = step(time.Minute)
	if !st.LastActivityTime.Equal(now) {
		t.Fatalf("output should count as activity: %+v", st)
	}
	lastOutput := now

	st = step(time.Minute)
	if !st.LastActivityTime.Equal(lastOutput) {
		t.Fatalf("an unchanged screen is not activity: %+v", st)
	}

	rex.records = map[string][]rexProgramRecord{"block:a": {{State: "working", App: "coding-agent", UpdatedAt: now}}}
	st = step(time.Minute)
	if st.AgentState != StateWorking || !st.LastActivityTime.Equal(now) {
		t.Fatalf("a working program is activity: %+v", st)
	}

	blockedAt := now.Add(30 * time.Second)
	rex.records["block:a"] = []rexProgramRecord{{State: "blocked", Kind: "permission", App: "coding-agent", UpdatedAt: blockedAt}}
	st = step(time.Minute)
	if st.AgentState != StateWaiting || !st.WaitingSince.Equal(blockedAt) {
		t.Fatalf("a blocked program waits since its report: %+v", st)
	}
	if len(st.Programs) != 1 || st.Programs[0].Kind != "permission" {
		t.Fatalf("programs should be reported: %+v", st.Programs)
	}

	rex.clients = []rexClient{{ClientID: "client:1", ConnectionState: "connected", SessionIDs: []string{"session:1"}}}
	st = step(time.Minute)
	if st.AttachedClients != 1 || !st.LastActivityTime.Equal(now) {
		t.Fatalf("a client connecting is activity: %+v", st)
	}
	rex.clients = nil
	st = step(time.Minute)
	if !st.WaitingSince.Equal(now.Add(-time.Minute)) {
		t.Fatalf("waiting restarts when the last client leaves: %+v", st)
	}

	rex.screens["block:b"] = "building..."
	st = step(time.Minute)
	rex.screens["block:b"] = "building... done"
	st = step(time.Minute)
	if !st.WaitingSince.Equal(now) {
		t.Fatalf("output in a terminal without status holds the session: %+v", st)
	}
}

func TestObserverEnsuresSession(t *testing.T) {
	rex := &fakeRex{noSession: true, screens: map[string]string{}}
	o := NewObserver(rex)
	created := 0
	o.EnsureSession = func(context.Context) error {
		created++
		rex.noSession = false
		return nil
	}
	o.Poll(context.Background())
	if created != 1 {
		t.Fatalf("created %d sessions, want 1", created)
	}
	if st := o.Status(); len(st.Sessions) != 1 || st.Sessions[0] != "main" {
		t.Fatalf("sessions = %v", st.Sessions)
	}
	o.Poll(context.Background())
	if created != 1 {
		t.Fatalf("an existing session must not be created again")
	}
}
