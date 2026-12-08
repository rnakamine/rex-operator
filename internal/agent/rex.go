package agent

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os/exec"
	"time"
)

// RexAPI calls the Rex server control API.
type RexAPI interface {
	Call(ctx context.Context, method string, params any, out any) error
}

// CLI calls the API through the rex binary, because the wire protocol is not documented.
type CLI struct {
	Binary string
	Server string
}

func (c CLI) Call(ctx context.Context, method string, params any, out any) error {
	in, err := json.Marshal(params)
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, c.Binary, "-S", c.Server, "--autostart=false", "api", "call", method, string(in))
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("rex api call %s: %w: %s", method, err, bytes.TrimSpace(stderr.Bytes()))
	}
	if out == nil {
		return nil
	}
	return json.Unmarshal(stdout.Bytes(), out)
}

// NewSession creates a session with one shell in cwd.
func (c CLI) NewSession(ctx context.Context, label, cwd string) error {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, c.Binary, "-S", c.Server, "--autostart=false", "new", label, "--cwd", cwd, "--json")
	if out, err := cmd.CombinedOutput(); err != nil {
		return fmt.Errorf("rex new %s: %w: %s", label, err, bytes.TrimSpace(out))
	}
	return nil
}

type rexClient struct {
	ClientID        string   `json:"client_id"`
	ConnectedAt     string   `json:"connected_at"`
	ConnectionState string   `json:"connection_state"`
	SessionIDs      []string `json:"session_ids"`
}

type rexSession struct {
	SessionID string `json:"session_id"`
	Label     string `json:"label"`
}

type rexBlock struct {
	BlockID     string `json:"block_id"`
	CreatorName string `json:"creator_name"`
}

type rexProgramRecord struct {
	ID           string    `json:"id"`
	State        string    `json:"state"`
	Kind         string    `json:"kind"`
	App          string    `json:"app"`
	EffectiveApp string    `json:"effective_app"`
	Title        string    `json:"title"`
	Msg          string    `json:"msg"`
	UpdatedAt    time.Time `json:"updated_at"`
}

type rexFormat struct {
	Content string `json:"content"`
	ID      int64  `json:"id"`
	Total   int64  `json:"total"`
}

type rexBlob struct {
	Data string `json:"data"`
}

const terminalCreator = "com.superlogical.terminal"
