package controller

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"sync"
	"time"

	rexv1alpha1 "github.com/rnakamine/rex-operator/api/v1alpha1"
	"github.com/rnakamine/rex-operator/internal/agent"
)

// AgentProber reads the activity of every session on the rex-server of a namespace.
type AgentProber interface {
	Probe(ctx context.Context, namespace string) (agent.Status, error)
}

// HTTPProber reads http://<service>.<namespace>.svc:<port>/status. Answers are cached
// briefly because every RexSession of a namespace asks for the same document.
type HTTPProber struct {
	Service string
	Port    int
	TTL     time.Duration
	Client  *http.Client

	mu    sync.Mutex
	cache map[string]cached
}

type cached struct {
	at     time.Time
	status agent.Status
	err    error
}

func (p *HTTPProber) Probe(ctx context.Context, namespace string) (agent.Status, error) {
	url := fmt.Sprintf("http://%s.%s.svc:%d/status", p.Service, namespace, p.Port)
	p.mu.Lock()
	if c, ok := p.cache[url]; ok && time.Since(c.at) < p.TTL {
		p.mu.Unlock()
		return c.status, c.err
	}
	p.mu.Unlock()

	st, err := p.fetch(ctx, url)
	p.mu.Lock()
	if p.cache == nil {
		p.cache = map[string]cached{}
	}
	p.cache[url] = cached{at: time.Now(), status: st, err: err}
	p.mu.Unlock()
	return st, err
}

func (p *HTTPProber) fetch(ctx context.Context, url string) (agent.Status, error) {
	var st agent.Status
	c := p.Client
	if c == nil {
		c = &http.Client{Timeout: 5 * time.Second}
	}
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
		return st, fmt.Errorf("rex-server agent: %s", resp.Status)
	}
	if err := json.NewDecoder(resp.Body).Decode(&st); err != nil {
		return st, err
	}
	if !st.ServerUp {
		return st, fmt.Errorf("rex server unreachable from its agent: %s", st.Error)
	}
	return st, nil
}

// idleDeadline returns when the session should be suspended, or zero if never.
// The idle timer is the base; programs that all wait for the user, with nobody
// attached, bring the deadline forward. spec is the effective spec, so both timeouts are set.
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
	if d := spec.Timeout.Duration; d > 0 {
		earliest(last.Add(d))
	}
	if d := spec.WaitingTimeout.Duration; d > 0 && a.AgentState == rexv1alpha1.AgentWaiting && a.AttachedClients == 0 {
		since := startedAt
		if a.WaitingSince != nil && a.WaitingSince.After(since) {
			since = a.WaitingSince.Time
		}
		earliest(since.Add(d))
	}
	return deadline
}
