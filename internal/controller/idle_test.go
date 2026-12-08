package controller

import (
	"testing"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	rexv1alpha1 "github.com/rnakamine/rex-operator/api/v1alpha1"
)

func TestIdleDeadline(t *testing.T) {
	t0 := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	at := func(m int) *metav1.Time { return &metav1.Time{Time: t0.Add(time.Duration(m) * time.Minute)} }
	d := func(m int) *metav1.Duration { return &metav1.Duration{Duration: time.Duration(m) * time.Minute} }

	tests := []struct {
		name     string
		spec     rexv1alpha1.IdleSpec
		activity rexv1alpha1.Activity
		want     time.Time
	}{
		{
			name:     "defaults count from the last activity",
			activity: rexv1alpha1.Activity{LastActivityTime: at(10)},
			want:     t0.Add(40 * time.Minute),
		},
		{
			name:     "no activity counts from the start",
			spec:     rexv1alpha1.IdleSpec{Timeout: d(15)},
			activity: rexv1alpha1.Activity{},
			want:     t0.Add(15 * time.Minute),
		},
		{
			name:     "zero timeouts never suspend",
			spec:     rexv1alpha1.IdleSpec{Timeout: d(0), WaitingTimeout: d(0)},
			activity: rexv1alpha1.Activity{AgentState: rexv1alpha1.AgentWaiting},
		},
		{
			name: "waiting with nobody attached is earlier",
			spec: rexv1alpha1.IdleSpec{Timeout: d(30), WaitingTimeout: d(5)},
			activity: rexv1alpha1.Activity{
				LastActivityTime: at(20), AgentState: rexv1alpha1.AgentWaiting, WaitingSince: at(12),
			},
			want: t0.Add(17 * time.Minute),
		},
		{
			name: "an attached client keeps the long timeout",
			spec: rexv1alpha1.IdleSpec{Timeout: d(30), WaitingTimeout: d(5)},
			activity: rexv1alpha1.Activity{
				LastActivityTime: at(20), AgentState: rexv1alpha1.AgentWaiting, WaitingSince: at(12), AttachedClients: 1,
			},
			want: t0.Add(50 * time.Minute),
		},
		{
			name:     "working ignores the waiting timeout",
			spec:     rexv1alpha1.IdleSpec{Timeout: d(30), WaitingTimeout: d(5)},
			activity: rexv1alpha1.Activity{LastActivityTime: at(20), AgentState: rexv1alpha1.AgentWorking},
			want:     t0.Add(50 * time.Minute),
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := idleDeadline(tt.spec, tt.activity, t0)
			if !got.Equal(tt.want) {
				t.Fatalf("got %v, want %v", got, tt.want)
			}
		})
	}
}

func TestRepoDir(t *testing.T) {
	for url, want := range map[string]string{
		"https://github.com/rnakamine/rex-operator.git": "rex-operator",
		"https://github.com/rnakamine/rex-operator/":    "rex-operator",
		"git@github.com:rnakamine/dotfiles.git":         "dotfiles",
		"git@host:repo.git":                             "repo",
	} {
		if got := repoDir(&rexv1alpha1.RepoSpec{URL: url}); got != want {
			t.Errorf("repoDir(%q) = %q, want %q", url, got, want)
		}
	}
}
