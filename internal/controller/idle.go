package controller

import (
	"context"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"strconv"
	"time"

	rexv1alpha1 "github.com/rnakamine/rex-operator/api/v1alpha1"
	"github.com/rnakamine/rex-operator/internal/agent"
)

const (
	defaultIdleTimeout    = 30 * time.Minute
	defaultWaitingTimeout = 10 * time.Minute
)

// AgentProber reads the agent's /status in a session Pod.
type AgentProber interface {
	Probe(ctx context.Context, podIP string) (agent.Status, error)
}

type HTTPProber struct {
	Client *http.Client
}

func (p HTTPProber) Probe(ctx context.Context, podIP string) (agent.Status, error) {
	var st agent.Status
	c := p.Client
	if c == nil {
		c = &http.Client{Timeout: 5 * time.Second}
	}
	url := "http://" + net.JoinHostPort(podIP, strconv.Itoa(agentPort)) + "/status"
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return st, err
	}
	resp, err := c.Do(req)
	if err != nil {
		return st, err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return st, fmt.Errorf("agent status: %s", resp.Status)
	}
	if err := json.NewDecoder(resp.Body).Decode(&st); err != nil {
		return st, err
	}
	if !st.ServerUp {
		return st, fmt.Errorf("rex server unreachable from agent: %s", st.Error)
	}
	return st, nil
}

func durationOr(d *rexv1alpha1.IdleSpec, waiting bool) time.Duration {
	if waiting {
		if d.WaitingTimeout == nil {
			return defaultWaitingTimeout
		}
		return d.WaitingTimeout.Duration
	}
	if d.Timeout == nil {
		return defaultIdleTimeout
	}
	return d.Timeout.Duration
}

// idleDeadline returns when the session should be suspended, or zero if never.
// The idle timer is the base; programs that all wait for the user, with nobody
// attached, bring the deadline forward.
func idleDeadline(spec rexv1alpha1.IdleSpec, a rexv1alpha1.Activity, startedAt time.Time) time.Time {
	var deadline time.Time
	earliest := func(t time.Time) {
		if deadline.IsZero() || t.Before(deadline) {
			deadline = t
		}
	}
	last := startedAt
	if a.LastActivityTime != nil && a.LastActivityTime.After(last) {
		last = a.LastActivityTime.Time
	}
	if d := durationOr(&spec, false); d > 0 {
		earliest(last.Add(d))
	}
	if d := durationOr(&spec, true); d > 0 && a.AgentState == rexv1alpha1.AgentWaiting && a.AttachedClients == 0 {
		since := startedAt
		if a.WaitingSince != nil && a.WaitingSince.After(since) {
			since = a.WaitingSince.Time
		}
		earliest(since.Add(d))
	}
	return deadline
}
