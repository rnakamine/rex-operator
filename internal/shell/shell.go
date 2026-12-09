package shell

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	neturl "net/url"
	"os"
	"os/exec"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"golang.org/x/term"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/remotecommand"
	utilexec "k8s.io/client-go/util/exec"
	"k8s.io/streaming/pkg/httpstream"
	"sigs.k8s.io/controller-runtime/pkg/client"

	rexv1alpha1 "github.com/rnakamine/rex-operator/api/v1alpha1"
)

// workerContainer must match the operator's worker container name.
const workerContainer = "worker"

// Shell connects one pane on the rex-server to its session's worker.
type Shell struct {
	Client    client.Client
	Config    *rest.Config
	Clientset kubernetes.Interface
	Namespace string
	// Session is the pane's Rex session; Block is the pane.
	SessionID string
	Label     string
	Block     string
	Rex       string

	In  *os.File
	Out *os.File

	input *stdinPump
}

func (s *Shell) logf(format string, args ...any) {
	_, _ = fmt.Fprintf(s.Out, "\033[2m[rexsession] "+format+"\033[0m\r\n", args...)
}

// RexSessionInfo asks the local Rex server which session the calling pane belongs to.
func RexSessionInfo(ctx context.Context, rexBin string) (id, label string, err error) {
	out, err := exec.CommandContext(ctx, rexBin, "session", "inspect", "--json").Output()
	if err != nil {
		return "", "", fmt.Errorf("rex session inspect: %w", err)
	}
	var v struct {
		SessionID string `json:"session_id"`
		Label     string `json:"label"`
	}
	if err := json.Unmarshal(out, &v); err != nil {
		return "", "", err
	}
	return strings.TrimPrefix(v.SessionID, "session:"), v.Label, nil
}

// Ensure finds the RexSession bound to this Rex session, or creates one. Its spec stays
// empty: the operator fills it from the namespace defaults. An unbound or closed
// RexSession with the same name is bound instead, so its spec and data are used.
func (s *Shell) Ensure(ctx context.Context) (*rexv1alpha1.RexSession, error) {
	list := &rexv1alpha1.RexSessionList{}
	if err := s.Client.List(ctx, list, client.InNamespace(s.Namespace),
		client.MatchingLabels{rexv1alpha1.LabelSessionID: s.SessionID}); err != nil {
		return nil, err
	}
	if len(list.Items) > 0 {
		return &list.Items[0], nil
	}

	name := NameFor(s.Label, s.SessionID)
	existing := &rexv1alpha1.RexSession{}
	err := s.Client.Get(ctx, client.ObjectKey{Namespace: s.Namespace, Name: name}, existing)
	switch {
	case err == nil && existing.DeletionTimestamp.IsZero() &&
		(existing.Labels[rexv1alpha1.LabelSessionID] == "" || existing.Status.ClosedAt != nil):
		// An unbound RexSession was provisioned for this name; a closed one keeps its data.
		s.logf("binding %s to this session", name)
		patch := client.MergeFrom(existing.DeepCopy())
		metav1.SetMetaDataLabel(&existing.ObjectMeta, rexv1alpha1.LabelSessionID, s.SessionID)
		existing.Spec.Suspend = false
		return existing, s.Client.Patch(ctx, existing, patch)
	case err == nil:
		name = WithSuffix(name, s.SessionID)
	case !apierrors.IsNotFound(err):
		return nil, err
	}

	rs := &rexv1alpha1.RexSession{ObjectMeta: metav1.ObjectMeta{
		Name: name, Namespace: s.Namespace,
		Labels: map[string]string{rexv1alpha1.LabelSessionID: s.SessionID},
	}}
	s.logf("creating RexSession %s", name)
	return rs, s.Client.Create(ctx, rs)
}

// WaitReady resumes the RexSession if needed and waits until its worker accepts panes.
func (s *Shell) WaitReady(ctx context.Context, name string) (*rexv1alpha1.RexSession, error) {
	last := ""
	for {
		rs := &rexv1alpha1.RexSession{}
		if err := s.Client.Get(ctx, client.ObjectKey{Namespace: s.Namespace, Name: name}, rs); err != nil {
			return nil, err
		}
		if !rs.DeletionTimestamp.IsZero() {
			return nil, fmt.Errorf("RexSession %s is being deleted", name)
		}
		if rs.Spec.Suspend {
			s.logf("resuming %s", name)
			patch := client.MergeFrom(rs.DeepCopy())
			rs.Spec.Suspend = false
			if err := s.Client.Patch(ctx, rs, patch); err != nil {
				return nil, err
			}
		}
		if c := meta.FindStatusCondition(rs.Status.Conditions, rexv1alpha1.ConditionReady); c != nil {
			if c.Status == metav1.ConditionTrue && rs.Status.PodName != "" {
				return rs, nil
			}
			if msg := string(rs.Status.Phase) + ": " + c.Message; msg != last {
				s.logf("%s", msg)
				last = msg
			}
		}
		if c := meta.FindStatusCondition(rs.Status.Conditions, rexv1alpha1.ConditionSpecValid); c != nil && c.Status == metav1.ConditionFalse && c.Message != last {
			s.logf("%s", c.Message)
			last = c.Message
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(time.Second):
		}
	}
}

// Attach runs the pane's persistent shell in the worker. dtach keeps it alive when the
// stream breaks, and the next attach with the same pane ID finds it again.
func (s *Shell) Attach(ctx context.Context, pod string) error {
	socket := "/tmp/rex/" + strings.TrimPrefix(s.Block, "block:")
	cmd := []string{"env"}
	for _, k := range []string{"TERM", "TERM_PROGRAM", "TERM_PROGRAM_VERSION", "COLORTERM", "LANG"} {
		if v := os.Getenv(k); v != "" {
			cmd = append(cmd, k+"="+v)
		}
	}
	cmd = append(cmd, "sh", "-c", `mkdir -p /tmp/rex && exec dtach -A "$0" -r winch bash -l`, socket)

	req := s.Clientset.CoreV1().RESTClient().Post().Resource("pods").Namespace(s.Namespace).Name(pod).
		SubResource("exec").VersionedParams(&corev1.PodExecOptions{
		Container: workerContainer, Command: cmd, Stdin: true, Stdout: true, TTY: true,
	}, scheme.ParameterCodec)
	exe, err := newExecutor(s.Config, req.URL().String())
	if err != nil {
		return err
	}

	fd := int(s.In.Fd())
	if term.IsTerminal(fd) {
		state, err := term.MakeRaw(fd)
		if err != nil {
			return err
		}
		defer func() { _ = term.Restore(fd, state) }()
	}
	sizes := newSizeQueue(int(s.Out.Fd()))
	defer sizes.stop()
	done := make(chan struct{})
	defer close(done)
	return exe.StreamWithContext(ctx, remotecommand.StreamOptions{
		Stdin: s.input.reader(done), Stdout: s.Out, Tty: true, TerminalSizeQueue: sizes,
	})
}

// Cleanup ends the pane's shell in the worker, after the pane was closed for good.
func (s *Shell) Cleanup(ctx context.Context, pod string) {
	socket := "/tmp/rex/" + strings.TrimPrefix(s.Block, "block:")
	req := s.Clientset.CoreV1().RESTClient().Post().Resource("pods").Namespace(s.Namespace).Name(pod).
		SubResource("exec").VersionedParams(&corev1.PodExecOptions{
		Container: workerContainer, Command: []string{"pkill", "-HUP", "-f", "dtach -A " + socket + " "}, Stdout: true,
	}, scheme.ParameterCodec)
	if exe, err := newExecutor(s.Config, req.URL().String()); err == nil {
		_ = exe.StreamWithContext(ctx, remotecommand.StreamOptions{Stdout: io.Discard})
	}
}

// PaneExists tells a closed pane from a stopping server: only a running server still
// answers, and it no longer knows a closed pane.
func (s *Shell) PaneExists(ctx context.Context) bool {
	ctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	err := exec.CommandContext(ctx, s.Rex, "--timeout", "2s", "block", "inspect", s.Block, "--json").Run()
	var exit *exec.ExitError
	// Exit status 3 is "target not found".
	return !errors.As(err, &exit) || exit.ExitCode() != 3
}

// waitEnter reads keys without echo, so stray input such as mouse reports stays off the screen.
func (s *Shell) waitEnter() bool {
	if fd := int(s.In.Fd()); term.IsTerminal(fd) {
		if state, err := term.MakeRaw(fd); err == nil {
			defer func() { _ = term.Restore(fd, state) }()
		}
	}
	return s.input.waitEnter()
}

// workerRunning tells a shell that ended from a worker that went away: when the worker is
// deleted, the stream ends as if the shell had exited.
func (s *Shell) workerRunning(ctx context.Context, name, pod string) bool {
	rs := &rexv1alpha1.RexSession{}
	if err := s.Client.Get(ctx, client.ObjectKey{Namespace: s.Namespace, Name: name}, rs); err != nil {
		return false
	}
	if rs.Spec.Suspend || !rs.DeletionTimestamp.IsZero() {
		return false
	}
	p, err := s.Clientset.CoreV1().Pods(s.Namespace).Get(ctx, pod, metav1.GetOptions{})
	return err == nil && p.DeletionTimestamp.IsZero() && p.Status.Phase == corev1.PodRunning
}

// Run drives the pane: create or find the RexSession, wait, attach, and on a broken stream
// offer to resume. It returns the exit status for the pane.
func (s *Shell) Run(ctx context.Context) int {
	ctx, stop := signal.NotifyContext(ctx, syscall.SIGHUP, syscall.SIGTERM)
	defer stop()
	s.input = newStdinPump(s.In)
	rs, err := s.Ensure(ctx)
	if err != nil {
		s.logf("cannot set up the session: %v", err)
		return 1
	}
	for {
		ready, err := s.WaitReady(ctx, rs.Name)
		if ctx.Err() != nil {
			return 0
		}
		if err != nil {
			s.logf("%v", err)
			return 1
		}
		pod := ready.Status.PodName
		err = s.Attach(ctx, pod)
		var code utilexec.CodeExitError
		switch {
		case ctx.Err() != nil:
			if !s.PaneExists(context.Background()) {
				s.Cleanup(context.Background(), pod)
			}
			return 0
		case !s.workerRunning(ctx, rs.Name, pod):
			resetTerminal(s.Out)
			s.logf("%s is suspended. Press Enter to resume, Ctrl-D to close the pane.", rs.Name)
		case err == nil:
			return 0
		case errors.As(err, &code):
			return code.Code
		default:
			resetTerminal(s.Out)
			s.logf("disconnected from %s (%v). Press Enter to reconnect.", rs.Name, err)
		}
		if !s.waitEnter() {
			return 0
		}
	}
}

func newExecutor(cfg *rest.Config, url string) (remotecommand.Executor, error) {
	ws, err := remotecommand.NewWebSocketExecutor(cfg, "GET", url)
	if err != nil {
		return nil, err
	}
	u, err := neturl.Parse(url)
	if err != nil {
		return nil, err
	}
	spdy, err := remotecommand.NewSPDYExecutor(cfg, "POST", u)
	if err != nil {
		return nil, err
	}
	return remotecommand.NewFallbackExecutor(ws, spdy, func(err error) bool {
		return httpstream.IsUpgradeFailure(err) || httpstream.IsHTTPSProxyError(err)
	})
}

type sizeQueue struct {
	ch   chan remotecommand.TerminalSize
	sigs chan os.Signal
	done chan struct{}
}

func newSizeQueue(fd int) *sizeQueue {
	q := &sizeQueue{ch: make(chan remotecommand.TerminalSize, 1), sigs: make(chan os.Signal, 1), done: make(chan struct{})}
	send := func() {
		if w, h, err := term.GetSize(fd); err == nil {
			select {
			case q.ch <- remotecommand.TerminalSize{Width: uint16(w), Height: uint16(h)}:
			default:
			}
		}
	}
	signal.Notify(q.sigs, syscall.SIGWINCH)
	send()
	go func() {
		for {
			select {
			case <-q.sigs:
				send()
			case <-q.done:
				return
			}
		}
	}()
	return q
}

func (q *sizeQueue) Next() *remotecommand.TerminalSize {
	select {
	case s := <-q.ch:
		return &s
	case <-q.done:
		return nil
	}
}

func (q *sizeQueue) stop() {
	signal.Stop(q.sigs)
	close(q.done)
}
