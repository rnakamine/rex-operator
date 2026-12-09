/*
Copyright 2026.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package controller

import (
	"context"
	"errors"
	"fmt"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	logf "sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/recorder"

	rexv1alpha1 "github.com/rnakamine/rex-operator/api/v1alpha1"
	"github.com/rnakamine/rex-operator/internal/agent"
)

// RexSessionReconciler keeps each RexSession's worker Pod and PVC in line with its spec,
// suspends idle or closed sessions, and deletes closed ones after their retention.
type RexSessionReconciler struct {
	client.Client
	Scheme   *runtime.Scheme
	Recorder recorder.EventRecorder
	Defaults Defaults
	// BlockedEnv are variables a RexSession may not set, such as API keys that would
	// move a coding agent from a subscription to pay-per-use billing.
	BlockedEnv   []string
	Prober       AgentProber
	PollInterval time.Duration
	// CloseGrace is how long a bound Rex session must be missing before it counts as closed,
	// so a rex-server restart is not mistaken for a close.
	CloseGrace time.Duration
	Now        func() time.Time
}

// +kubebuilder:rbac:groups=rex.rnakamine.github.io,resources=rexsessions,verbs=get;list;watch;update;patch;delete
// +kubebuilder:rbac:groups=rex.rnakamine.github.io,resources=rexsessions/status,verbs=get;update;patch
// +kubebuilder:rbac:groups="",resources=pods,verbs=get;list;watch;create;delete
// +kubebuilder:rbac:groups="",resources=persistentvolumeclaims,verbs=get;list;watch;create
// +kubebuilder:rbac:groups="",resources=configmaps,verbs=get;list;watch
// +kubebuilder:rbac:groups=events.k8s.io,resources=events,verbs=create;patch

func (r *RexSessionReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	log := logf.FromContext(ctx)

	rs := &rexv1alpha1.RexSession{}
	if err := r.Get(ctx, req.NamespacedName, rs); err != nil {
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}
	if !rs.DeletionTimestamp.IsZero() {
		// Owner references delete the Pod and the PVC.
		return ctrl.Result{}, nil
	}
	orig := rs.DeepCopy()
	now := r.now()
	patchStatus := func() error {
		rs.Status.ObservedGeneration = rs.Generation
		return r.Status().Patch(ctx, rs, client.MergeFrom(orig))
	}

	nsDefaults, err := r.loadDefaults(ctx, rs.Namespace)
	if err != nil {
		setCondition(rs, rexv1alpha1.ConditionSpecValid, metav1.ConditionFalse, "BadDefaults", err.Error())
		return ctrl.Result{}, errors.Join(err, patchStatus())
	}
	spec := effectiveSpec(&rs.Spec, nsDefaults, r.Defaults)

	if found := blockedEnvInSpec(spec, r.BlockedEnv); len(found) > 0 {
		setCondition(rs, rexv1alpha1.ConditionSpecValid, metav1.ConditionFalse, "BlockedEnv",
			fmt.Sprintf("env sets %v, which this operator does not allow", found))
		rs.Status.Phase = rexv1alpha1.PhaseFailed
		return ctrl.Result{}, patchStatus()
	}
	meta.RemoveStatusCondition(&rs.Status.Conditions, rexv1alpha1.ConditionSpecValid)

	if waiting, err := r.ensurePVC(ctx, rs, spec); err != nil || waiting {
		return ctrl.Result{RequeueAfter: time.Second}, err
	}
	rs.Status.ClaimName = claimName(rs)

	pod := &corev1.Pod{}
	err = r.Get(ctx, client.ObjectKey{Namespace: rs.Namespace, Name: podName(rs)}, pod)
	switch {
	case apierrors.IsNotFound(err):
		pod = nil
	case err != nil:
		return ctrl.Result{}, err
	case !metav1.IsControlledBy(pod, rs):
		return ctrl.Result{}, fmt.Errorf("pod %s exists and is not owned by this RexSession", pod.Name)
	}

	session := r.observeSession(ctx, rs, now)
	if deleted, err := r.applyRetention(ctx, rs, spec, now); err != nil || deleted {
		return ctrl.Result{}, err
	}
	if rs.Status.ClosedAt != nil && !rs.Spec.Suspend {
		return r.suspend(ctx, rs, rexv1alpha1.SuspendReasonClosed, patchStatus)
	}

	var result ctrl.Result
	if rs.Spec.Suspend {
		result, err = r.reconcileSuspended(ctx, rs, pod, now)
	} else {
		result, err = r.reconcileRunning(ctx, rs, spec, pod, session, now, patchStatus)
	}
	if err != nil {
		return ctrl.Result{}, err
	}
	if rs.Status.DeleteAt != nil {
		result.RequeueAfter = minPositive(result.RequeueAfter, rs.Status.DeleteAt.Sub(now)+time.Second)
	}
	if err := patchStatus(); err != nil {
		return ctrl.Result{}, err
	}
	log.V(1).Info("reconciled", "phase", rs.Status.Phase, "requeueAfter", result.RequeueAfter)
	return result, nil
}

func (r *RexSessionReconciler) now() time.Time {
	if r.Now != nil {
		return r.Now()
	}
	return time.Now()
}

// observeSession finds the bound Rex session on the rex-server and records whether it is
// still open. It returns nil when the session is unknown: unbound, closed or unreachable.
func (r *RexSessionReconciler) observeSession(ctx context.Context, rs *rexv1alpha1.RexSession, now time.Time) *agent.Session {
	id := rs.Labels[rexv1alpha1.LabelSessionID]
	if id == "" {
		meta.RemoveStatusCondition(&rs.Status.Conditions, rexv1alpha1.ConditionSessionOpen)
		return nil
	}
	st, err := r.Prober.Probe(ctx, rs.Namespace)
	if err != nil {
		logf.FromContext(ctx).Info("cannot read the rex-server", "error", err.Error())
		setCondition(rs, rexv1alpha1.ConditionActivityKnown, metav1.ConditionFalse, "AgentUnreachable", err.Error())
		return nil
	}
	setCondition(rs, rexv1alpha1.ConditionActivityKnown, metav1.ConditionTrue, "AgentReporting", "The rex-server agent reports activity")
	for i := range st.Sessions {
		if s := &st.Sessions[i]; s.ID == id {
			setCondition(rs, rexv1alpha1.ConditionSessionOpen, metav1.ConditionTrue, "SessionFound", "The Rex session is open on the rex-server")
			rs.Status.Session = s.Label
			rs.Status.ClosedAt = nil
			rs.Status.DeleteAt = nil
			return s
		}
	}
	setCondition(rs, rexv1alpha1.ConditionSessionOpen, metav1.ConditionFalse, "SessionMissing", "The Rex session is not on the rex-server")
	missingSince := meta.FindStatusCondition(rs.Status.Conditions, rexv1alpha1.ConditionSessionOpen).LastTransitionTime.Time
	if rs.Status.ClosedAt == nil && now.Sub(missingSince) >= r.CloseGrace {
		rs.Status.ClosedAt = &metav1.Time{Time: missingSince}
		r.event(rs, corev1.EventTypeNormal, "SessionClosed", "Close", "Rex session closed on the rex-server")
	}
	return nil
}

// applyRetention deletes a closed RexSession, with its PVC, once its retention has passed.
func (r *RexSessionReconciler) applyRetention(ctx context.Context, rs *rexv1alpha1.RexSession, spec *rexv1alpha1.RexSessionSpec, now time.Time) (bool, error) {
	rs.Status.DeleteAt = nil
	if rs.Status.ClosedAt == nil || spec.Retention.Duration <= 0 {
		return false, nil
	}
	deleteAt := rs.Status.ClosedAt.Add(spec.Retention.Duration)
	rs.Status.DeleteAt = &metav1.Time{Time: deleteAt}
	if now.Before(deleteAt) {
		return false, nil
	}
	r.event(rs, corev1.EventTypeNormal, "RetentionExpired", "Delete", "Closed since %s; deleting with its PVC", rs.Status.ClosedAt.Format(time.RFC3339))
	return true, client.IgnoreNotFound(r.Delete(ctx, rs))
}

// ensurePVC creates the PVC. It reports waiting while a PVC of the same name,
// such as one from a deleted RexSession, is still terminating.
func (r *RexSessionReconciler) ensurePVC(ctx context.Context, rs *rexv1alpha1.RexSession, spec *rexv1alpha1.RexSessionSpec) (bool, error) {
	pvc := &corev1.PersistentVolumeClaim{}
	err := r.Get(ctx, client.ObjectKey{Namespace: rs.Namespace, Name: claimName(rs)}, pvc)
	switch {
	case err == nil && !pvc.DeletionTimestamp.IsZero():
		return true, nil
	case err == nil && !metav1.IsControlledBy(pvc, rs):
		return false, fmt.Errorf("pvc %s exists and is not owned by this RexSession", pvc.Name)
	case err == nil || !apierrors.IsNotFound(err):
		return false, err
	}
	pvc = desiredPVC(rs, spec)
	if err := controllerutil.SetControllerReference(rs, pvc, r.Scheme); err != nil {
		return false, err
	}
	return false, r.Create(ctx, pvc)
}

func (r *RexSessionReconciler) reconcileSuspended(ctx context.Context, rs *rexv1alpha1.RexSession, pod *corev1.Pod, now time.Time) (ctrl.Result, error) {
	st := &rs.Status
	if reason := rs.Annotations[annotationSuspendReason]; reason != "" {
		st.SuspendReason = reason
	} else if st.SuspendReason == "" {
		st.SuspendReason = rexv1alpha1.SuspendReasonManual
	}
	setCondition(rs, rexv1alpha1.ConditionReady, metav1.ConditionFalse, "Suspended", "The session is suspended")
	meta.RemoveStatusCondition(&st.Conditions, rexv1alpha1.ConditionPodOutdated)
	st.Programs = nil
	if st.Activity != nil {
		st.Activity.AttachedClients = 0
		st.Activity.IdleDeadline = nil
	}
	// Keep watching a bound session, so a close is noticed while it sleeps.
	result := ctrl.Result{RequeueAfter: 2 * r.PollInterval}

	if pod != nil {
		st.Phase = rexv1alpha1.PhaseSuspending
		st.PodName = pod.Name
		setCondition(rs, rexv1alpha1.ConditionSuspended, metav1.ConditionFalse, "PodTerminating", "Waiting for the worker to stop")
		if pod.DeletionTimestamp.IsZero() {
			if err := r.Delete(ctx, pod); client.IgnoreNotFound(err) != nil {
				return result, err
			}
			r.event(rs, corev1.EventTypeNormal, "Suspending", "Suspend", "Deleting worker %s, keeping PVC %s (%s)", pod.Name, claimName(rs), st.SuspendReason)
		}
		return result, nil
	}

	if st.Phase != rexv1alpha1.PhaseSuspended {
		st.SuspendedAt = &metav1.Time{Time: now}
		r.event(rs, corev1.EventTypeNormal, "Suspended", "Suspend", "Session suspended (%s)", st.SuspendReason)
	}
	st.Phase = rexv1alpha1.PhaseSuspended
	st.PodName = ""
	setCondition(rs, rexv1alpha1.ConditionSuspended, metav1.ConditionTrue, st.SuspendReason, "The worker is deleted and the PVC is kept")
	return result, nil
}

func (r *RexSessionReconciler) reconcileRunning(
	ctx context.Context, rs *rexv1alpha1.RexSession, spec *rexv1alpha1.RexSessionSpec,
	pod *corev1.Pod, session *agent.Session, now time.Time, patchStatus func() error,
) (ctrl.Result, error) {
	st := &rs.Status
	desired := desiredPod(rs, spec, r.BlockedEnv)

	if pod != nil && !pod.DeletionTimestamp.IsZero() {
		// A previous suspend is still finishing; the new Pod needs the same name and PVC.
		st.Phase = rexv1alpha1.PhaseSuspending
		return ctrl.Result{}, nil
	}
	if pod != nil && (pod.Status.Phase == corev1.PodFailed || pod.Status.Phase == corev1.PodSucceeded) {
		// A bare Pod does not come back after eviction or node loss, so replace it.
		r.event(rs, corev1.EventTypeWarning, "PodReplaced", "Recreate", "Worker %s ended in phase %s: %s", pod.Name, pod.Status.Phase, pod.Status.Reason)
		if err := r.Delete(ctx, pod); client.IgnoreNotFound(err) != nil {
			return ctrl.Result{}, err
		}
		st.Phase = rexv1alpha1.PhaseFailed
		return ctrl.Result{}, nil
	}

	if _, ok := rs.Annotations[annotationSuspendReason]; ok {
		patch := client.MergeFrom(rs.DeepCopy())
		delete(rs.Annotations, annotationSuspendReason)
		status := rs.Status.DeepCopy()
		if err := r.Patch(ctx, rs, patch); err != nil {
			return ctrl.Result{}, err
		}
		rs.Status = *status
	}

	if pod == nil {
		if err := controllerutil.SetControllerReference(rs, desired, r.Scheme); err != nil {
			return ctrl.Result{}, err
		}
		if err := r.Create(ctx, desired); err != nil {
			return ctrl.Result{}, err
		}
		if st.Phase == rexv1alpha1.PhaseSuspended || st.Phase == rexv1alpha1.PhaseSuspending {
			st.ResumedAt = &metav1.Time{Time: now}
			r.event(rs, corev1.EventTypeNormal, "Resumed", "Resume", "Recreated worker %s on PVC %s", desired.Name, claimName(rs))
		}
		pod = desired
	}

	st.PodName = pod.Name
	st.SuspendReason = ""
	meta.RemoveStatusCondition(&st.Conditions, rexv1alpha1.ConditionSuspended)
	if pod.Annotations[annotationHash] != desired.Annotations[annotationHash] {
		setCondition(rs, rexv1alpha1.ConditionPodOutdated, metav1.ConditionTrue, "SpecChanged",
			"The spec or the defaults changed after the worker was created; the change applies on the next resume")
	} else {
		meta.RemoveStatusCondition(&st.Conditions, rexv1alpha1.ConditionPodOutdated)
	}

	ready := podReady(pod)
	switch {
	case ready:
		st.Phase = rexv1alpha1.PhaseRunning
		setCondition(rs, rexv1alpha1.ConditionReady, metav1.ConditionTrue, "WorkerReady", "The worker accepts panes")
	case pod.Spec.NodeName == "":
		st.Phase = rexv1alpha1.PhasePending
		setCondition(rs, rexv1alpha1.ConditionReady, metav1.ConditionFalse, "PodPending", "Waiting for the worker to be scheduled")
	default:
		st.Phase = rexv1alpha1.PhaseStarting
		setCondition(rs, rexv1alpha1.ConditionReady, metav1.ConditionFalse, "PodStarting", podWaitingMessage(pod))
	}
	if !ready {
		return ctrl.Result{RequeueAfter: r.PollInterval}, nil
	}

	startedAt := podStartedAt(pod, now)
	recordActivity(rs, session, startedAt, now)

	deadline := idleDeadline(spec.Idle, *st.Activity, startedAt)
	if deadline.IsZero() {
		st.Activity.IdleDeadline = nil
		return ctrl.Result{RequeueAfter: r.PollInterval}, nil
	}
	st.Activity.IdleDeadline = &metav1.Time{Time: deadline}
	if !now.Before(deadline) {
		return r.suspend(ctx, rs, rexv1alpha1.SuspendReasonIdle, patchStatus)
	}
	return ctrl.Result{RequeueAfter: min(r.PollInterval, deadline.Sub(now)+time.Second)}, nil
}

// recordActivity copies the rex-server's view of the session into the status. Without it
// the last known activity stays, so the idle timer still runs out.
func recordActivity(rs *rexv1alpha1.RexSession, s *agent.Session, startedAt, now time.Time) {
	st := &rs.Status
	if st.Activity == nil || st.Activity.LastActivityTime == nil || st.Activity.LastActivityTime.Time.Before(startedAt) {
		st.Activity = &rexv1alpha1.Activity{LastActivityTime: &metav1.Time{Time: startedAt}}
	}
	st.Activity.ObservedTime = &metav1.Time{Time: now}
	if s == nil {
		st.Activity.AgentState = ""
		st.Activity.WaitingSince = nil
		return
	}
	if s.LastActivityTime.After(st.Activity.LastActivityTime.Time) {
		st.Activity.LastActivityTime = &metav1.Time{Time: s.LastActivityTime}
	}
	st.Activity.AttachedClients = int32(s.AttachedClients)
	st.Activity.AgentState = rexv1alpha1.AgentState(s.AgentState)
	st.Activity.WaitingSince = nil
	if !s.WaitingSince.IsZero() {
		st.Activity.WaitingSince = &metav1.Time{Time: s.WaitingSince}
	}
	st.Programs = nil
	for _, p := range s.Programs {
		st.Programs = append(st.Programs, rexv1alpha1.ProgramStatus{
			Block: p.Block, App: p.App, State: p.State, Kind: p.Kind,
			Title: p.Title, Message: p.Message, UpdatedAt: &metav1.Time{Time: p.UpdatedAt},
		})
	}
}

// suspend sets spec.suspend, the one switch the rex-server flips back to resume.
// The reason travels with the spec change; the next reconcile may still see the old status.
func (r *RexSessionReconciler) suspend(ctx context.Context, rs *rexv1alpha1.RexSession, reason string, patchStatus func() error) (ctrl.Result, error) {
	switch a := rs.Status.Activity; {
	case reason == rexv1alpha1.SuspendReasonClosed:
		r.event(rs, corev1.EventTypeNormal, "SessionClosed", "Suspend", "The Rex session was closed")
	case a != nil && a.AgentState == rexv1alpha1.AgentWaiting && a.AttachedClients == 0 && a.WaitingSince != nil:
		r.event(rs, corev1.EventTypeNormal, "IdleTimeout", "Suspend",
			"Programs have waited for the user since %s with no client attached", a.WaitingSince.Format(time.RFC3339))
	case a != nil && a.LastActivityTime != nil:
		r.event(rs, corev1.EventTypeNormal, "IdleTimeout", "Suspend",
			"No activity since %s (agent %q, %d clients attached)", a.LastActivityTime.Format(time.RFC3339), a.AgentState, a.AttachedClients)
	}
	observed := rs.Status.DeepCopy()
	patch := client.MergeFrom(rs.DeepCopy())
	rs.Spec.Suspend = true
	metav1.SetMetaDataAnnotation(&rs.ObjectMeta, annotationSuspendReason, reason)
	if err := r.Patch(ctx, rs, patch); err != nil {
		return ctrl.Result{}, err
	}
	// Patch refreshes rs from the server, which drops the status observed in this pass.
	rs.Status = *observed
	rs.Status.SuspendReason = reason
	// The spec update triggers the next reconcile, which deletes the Pod.
	return ctrl.Result{}, patchStatus()
}

func (r *RexSessionReconciler) event(rs *rexv1alpha1.RexSession, eventType, reason, action, note string, args ...any) {
	if r.Recorder != nil {
		r.Recorder.Eventf(rs, nil, eventType, reason, action, note, args...)
	}
}

func setCondition(rs *rexv1alpha1.RexSession, t string, s metav1.ConditionStatus, reason, msg string) {
	meta.SetStatusCondition(&rs.Status.Conditions, metav1.Condition{
		Type: t, Status: s, Reason: reason, Message: msg, ObservedGeneration: rs.Generation,
	})
}

func podReady(pod *corev1.Pod) bool {
	for _, c := range pod.Status.Conditions {
		if c.Type == corev1.PodReady {
			return c.Status == corev1.ConditionTrue
		}
	}
	return false
}

func podStartedAt(pod *corev1.Pod, now time.Time) time.Time {
	for _, c := range pod.Status.Conditions {
		if c.Type == corev1.PodReady && c.Status == corev1.ConditionTrue {
			return c.LastTransitionTime.Time
		}
	}
	return now
}

func podWaitingMessage(pod *corev1.Pod) string {
	statuses := append(append([]corev1.ContainerStatus{}, pod.Status.InitContainerStatuses...), pod.Status.ContainerStatuses...)
	for _, cs := range statuses {
		if w := cs.State.Waiting; w != nil && w.Reason != "" {
			return fmt.Sprintf("%s: %s %s", cs.Name, w.Reason, w.Message)
		}
		if t := cs.State.Terminated; t != nil && t.ExitCode != 0 {
			return fmt.Sprintf("%s: exited %d (%s)", cs.Name, t.ExitCode, t.Reason)
		}
	}
	return "Waiting for the worker to become ready"
}

func minPositive(a, b time.Duration) time.Duration {
	if a <= 0 || b < a {
		return b
	}
	return a
}

// SetupWithManager sets up the controller with the Manager.
func (r *RexSessionReconciler) SetupWithManager(mgr ctrl.Manager) error {
	if r.PollInterval == 0 {
		r.PollInterval = 30 * time.Second
	}
	if r.CloseGrace == 0 {
		r.CloseGrace = 2 * time.Minute
	}
	return ctrl.NewControllerManagedBy(mgr).
		For(&rexv1alpha1.RexSession{}).
		Owns(&corev1.Pod{}).
		Owns(&corev1.PersistentVolumeClaim{}).
		Named("rexsession").
		Complete(r)
}
