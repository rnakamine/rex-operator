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
	"fmt"
	"slices"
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

// RexSessionReconciler reconciles a RexSession object
type RexSessionReconciler struct {
	client.Client
	Scheme   *runtime.Scheme
	Recorder recorder.EventRecorder
	Images   Images
	// BlockedEnv are variables a RexSession may not set, such as API keys that would
	// move a coding agent from a subscription to pay-per-use billing.
	BlockedEnv   []string
	Prober       AgentProber
	PollInterval time.Duration
	Now          func() time.Time
}

// +kubebuilder:rbac:groups=rex.rnakamine.github.io,resources=rexsessions,verbs=get;list;watch;update;patch
// +kubebuilder:rbac:groups=rex.rnakamine.github.io,resources=rexsessions/status,verbs=get;update;patch
// +kubebuilder:rbac:groups="",resources=pods,verbs=get;list;watch;create;delete
// +kubebuilder:rbac:groups="",resources=persistentvolumeclaims,verbs=get;list;watch;create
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

	if waiting, err := r.ensurePVC(ctx, rs); err != nil || waiting {
		return ctrl.Result{RequeueAfter: time.Second}, err
	}
	rs.Status.ClaimName = claimName(rs)

	pod := &corev1.Pod{}
	err := r.Get(ctx, client.ObjectKey{Namespace: rs.Namespace, Name: podName(rs)}, pod)
	switch {
	case apierrors.IsNotFound(err):
		pod = nil
	case err != nil:
		return ctrl.Result{}, err
	case !metav1.IsControlledBy(pod, rs):
		return ctrl.Result{}, fmt.Errorf("pod %s exists and is not owned by this RexSession", pod.Name)
	}

	var result ctrl.Result
	if found := blockedEnvInSpec(rs, r.BlockedEnv); len(found) > 0 {
		setCondition(rs, rexv1alpha1.ConditionSpecValid, metav1.ConditionFalse, "BlockedEnv",
			fmt.Sprintf("spec.env sets %v, which this operator does not allow", found))
		if pod == nil {
			rs.Status.Phase = rexv1alpha1.PhaseFailed
		}
		// A running Pod is left alone; the spec change would only apply at the next resume anyway.
		rs.Status.ObservedGeneration = rs.Generation
		return ctrl.Result{}, r.Status().Patch(ctx, rs, client.MergeFrom(orig))
	}
	meta.RemoveStatusCondition(&rs.Status.Conditions, rexv1alpha1.ConditionSpecValid)

	if rs.Spec.Suspend {
		err = r.reconcileSuspended(ctx, rs, pod, now)
	} else {
		result, err = r.reconcileRunning(ctx, rs, pod, now)
	}
	if err != nil {
		return ctrl.Result{}, err
	}

	rs.Status.ObservedGeneration = rs.Generation
	if err := r.Status().Patch(ctx, rs, client.MergeFrom(orig)); err != nil {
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

// ensurePVC creates the PVC. It reports waiting while a PVC of the same name,
// such as one from a deleted RexSession, is still terminating.
func (r *RexSessionReconciler) ensurePVC(ctx context.Context, rs *rexv1alpha1.RexSession) (bool, error) {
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
	pvc = desiredPVC(rs)
	if err := controllerutil.SetControllerReference(rs, pvc, r.Scheme); err != nil {
		return false, err
	}
	return false, r.Create(ctx, pvc)
}

func (r *RexSessionReconciler) reconcileSuspended(
	ctx context.Context, rs *rexv1alpha1.RexSession, pod *corev1.Pod, now time.Time,
) error {
	st := &rs.Status
	if reason := rs.Annotations[annotationSuspendReason]; reason != "" {
		st.SuspendReason = reason
	} else if st.SuspendReason == "" {
		st.SuspendReason = rexv1alpha1.SuspendReasonManual
	}
	setCondition(rs, rexv1alpha1.ConditionReady, metav1.ConditionFalse, "Suspended", "The session is suspended")
	meta.RemoveStatusCondition(&st.Conditions, rexv1alpha1.ConditionPodOutdated)
	st.Programs = nil
	st.Endpoints = nil
	st.Session = ""
	if st.Activity != nil {
		st.Activity.AttachedClients = 0
		st.Activity.IdleDeadline = nil
	}

	if pod != nil {
		st.Phase = rexv1alpha1.PhaseSuspending
		st.PodName = pod.Name
		setCondition(rs, rexv1alpha1.ConditionSuspended, metav1.ConditionFalse, "PodTerminating", "Waiting for the Pod to stop")
		if pod.DeletionTimestamp.IsZero() {
			if err := r.Delete(ctx, pod); client.IgnoreNotFound(err) != nil {
				return err
			}
			r.event(rs, corev1.EventTypeNormal, "Suspending", "Suspend", "Deleting Pod %s, keeping PVC %s (%s)", pod.Name, claimName(rs), st.SuspendReason)
		}
		// The Pod watch brings us back once it is gone.
		return nil
	}

	if st.Phase != rexv1alpha1.PhaseSuspended {
		st.SuspendedAt = &metav1.Time{Time: now}
		r.event(rs, corev1.EventTypeNormal, "Suspended", "Suspend", "Session suspended (%s)", st.SuspendReason)
	}
	st.Phase = rexv1alpha1.PhaseSuspended
	st.PodName = ""
	setCondition(rs, rexv1alpha1.ConditionSuspended, metav1.ConditionTrue, st.SuspendReason, "The Pod is deleted and the PVC is kept")
	return nil
}

func (r *RexSessionReconciler) reconcileRunning(ctx context.Context, rs *rexv1alpha1.RexSession, pod *corev1.Pod, now time.Time) (ctrl.Result, error) {
	st := &rs.Status
	desired := desiredPod(rs, r.Images, r.BlockedEnv)

	if pod != nil && !pod.DeletionTimestamp.IsZero() {
		// A previous suspend is still finishing; the new Pod needs the same name and PVC.
		st.Phase = rexv1alpha1.PhaseSuspending
		return ctrl.Result{}, nil
	}
	if pod != nil && (pod.Status.Phase == corev1.PodFailed || pod.Status.Phase == corev1.PodSucceeded) {
		// A bare Pod does not come back after eviction or node loss, so replace it.
		r.event(rs, corev1.EventTypeWarning, "PodReplaced", "Recreate", "Pod %s ended in phase %s: %s", pod.Name, pod.Status.Phase, pod.Status.Reason)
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
			r.event(rs, corev1.EventTypeNormal, "Resumed", "Resume", "Recreated Pod %s on PVC %s", desired.Name, claimName(rs))
		}
		pod = desired
	}

	st.PodName = pod.Name
	st.SuspendReason = ""
	meta.RemoveStatusCondition(&st.Conditions, rexv1alpha1.ConditionSuspended)
	if pod.Annotations[annotationHash] != desired.Annotations[annotationHash] {
		setCondition(rs, rexv1alpha1.ConditionPodOutdated, metav1.ConditionTrue, "SpecChanged",
			"The spec changed after the Pod was created; it applies on the next resume")
	} else {
		meta.RemoveStatusCondition(&st.Conditions, rexv1alpha1.ConditionPodOutdated)
	}

	ready := podReady(pod)
	switch {
	case ready:
		st.Phase = rexv1alpha1.PhaseRunning
		setCondition(rs, rexv1alpha1.ConditionReady, metav1.ConditionTrue, "ServerReady", "The Rex server accepts connections")
	case pod.Spec.NodeName == "":
		st.Phase = rexv1alpha1.PhasePending
		setCondition(rs, rexv1alpha1.ConditionReady, metav1.ConditionFalse, "PodPending", "Waiting for the Pod to be scheduled")
	default:
		st.Phase = rexv1alpha1.PhaseStarting
		setCondition(rs, rexv1alpha1.ConditionReady, metav1.ConditionFalse, "PodStarting", podWaitingMessage(pod))
	}
	if !ready {
		return ctrl.Result{RequeueAfter: r.PollInterval}, nil
	}

	st.Endpoints = &rexv1alpha1.Endpoints{PortForward: loopbackPort}
	startedAt := podStartedAt(pod, now)
	r.observeActivity(ctx, rs, pod, startedAt, now)

	deadline := idleDeadline(rs.Spec.Idle, *st.Activity, startedAt)
	if deadline.IsZero() {
		st.Activity.IdleDeadline = nil
		return ctrl.Result{RequeueAfter: r.PollInterval}, nil
	}
	st.Activity.IdleDeadline = &metav1.Time{Time: deadline}
	if !now.Before(deadline) {
		return r.suspendForIdle(ctx, rs)
	}
	return ctrl.Result{RequeueAfter: min(r.PollInterval, deadline.Sub(now)+time.Second)}, nil
}

// observeActivity copies the agent's view into the status. When the agent cannot
// be reached, the last known activity stays, so the idle timer still runs out.
func (r *RexSessionReconciler) observeActivity(ctx context.Context, rs *rexv1alpha1.RexSession, pod *corev1.Pod, startedAt, now time.Time) {
	st := &rs.Status
	if st.Activity == nil || st.Activity.LastActivityTime == nil || st.Activity.LastActivityTime.Time.Before(startedAt) {
		st.Activity = &rexv1alpha1.Activity{LastActivityTime: &metav1.Time{Time: startedAt}}
	}
	st.Activity.ObservedTime = &metav1.Time{Time: now}

	var as agent.Status
	err := fmt.Errorf("pod has no IP")
	if pod.Status.PodIP != "" {
		as, err = r.Prober.Probe(ctx, pod.Status.PodIP)
	}
	if err != nil {
		logf.FromContext(ctx).Info("cannot read session activity", "error", err.Error())
		setCondition(rs, rexv1alpha1.ConditionActivityKnown, metav1.ConditionFalse, "AgentUnreachable", err.Error())
		st.Activity.AgentState = ""
		st.Activity.WaitingSince = nil
		return
	}
	setCondition(rs, rexv1alpha1.ConditionActivityKnown, metav1.ConditionTrue, "AgentReporting", "The agent reports activity")

	last := as.LastActivityTime
	if last.Before(st.Activity.LastActivityTime.Time) {
		last = st.Activity.LastActivityTime.Time
	}
	st.Activity.LastActivityTime = &metav1.Time{Time: last}
	st.Activity.AttachedClients = int32(as.AttachedClients)
	st.Activity.AgentState = rexv1alpha1.AgentState(as.AgentState)
	st.Activity.WaitingSince = nil
	if !as.WaitingSince.IsZero() {
		st.Activity.WaitingSince = &metav1.Time{Time: as.WaitingSince}
	}
	st.Session = ""
	if slices.Contains(as.Sessions, rs.Name) {
		st.Session = rs.Name
	}
	st.Programs = nil
	for _, p := range as.Programs {
		st.Programs = append(st.Programs, rexv1alpha1.ProgramStatus{
			Session: p.Session, Block: p.Block, App: p.App, State: p.State, Kind: p.Kind,
			Title: p.Title, Message: p.Message, UpdatedAt: &metav1.Time{Time: p.UpdatedAt},
		})
	}
	if as.TailnetName != "" {
		st.Endpoints.Tailnet = fmt.Sprintf("http://%s:%d", as.TailnetName, rexPort)
	}
}

func (r *RexSessionReconciler) suspendForIdle(ctx context.Context, rs *rexv1alpha1.RexSession) (ctrl.Result, error) {
	a := rs.Status.Activity
	if a.AgentState == rexv1alpha1.AgentWaiting && a.AttachedClients == 0 && a.WaitingSince != nil {
		r.event(rs, corev1.EventTypeNormal, "IdleTimeout", "Suspend",
			"Programs have waited for the user since %s with no client attached", a.WaitingSince.Format(time.RFC3339))
	} else {
		r.event(rs, corev1.EventTypeNormal, "IdleTimeout", "Suspend",
			"No activity since %s (agent %q, %d clients attached)", a.LastActivityTime.Format(time.RFC3339), a.AgentState, a.AttachedClients)
	}
	// spec.suspend is the single switch clients flip to resume, so idle suspend uses it too.
	observed := rs.Status.DeepCopy()
	patch := client.MergeFrom(rs.DeepCopy())
	rs.Spec.Suspend = true
	// The reason travels with the spec change; the next reconcile may still see the old status.
	metav1.SetMetaDataAnnotation(&rs.ObjectMeta, annotationSuspendReason, rexv1alpha1.SuspendReasonIdle)
	if err := r.Patch(ctx, rs, patch); err != nil {
		return ctrl.Result{}, err
	}
	// Patch refreshes rs from the server, which drops the status observed in this pass.
	rs.Status = *observed
	rs.Status.SuspendReason = rexv1alpha1.SuspendReasonIdle
	// The spec update triggers the next reconcile, which deletes the Pod.
	return ctrl.Result{}, nil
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
	return "Waiting for the Rex server to become ready"
}

// SetupWithManager sets up the controller with the Manager.
func (r *RexSessionReconciler) SetupWithManager(mgr ctrl.Manager) error {
	if r.PollInterval == 0 {
		r.PollInterval = 30 * time.Second
	}
	if r.Prober == nil {
		r.Prober = HTTPProber{}
	}
	return ctrl.NewControllerManagedBy(mgr).
		For(&rexv1alpha1.RexSession{}).
		Owns(&corev1.Pod{}).
		Owns(&corev1.PersistentVolumeClaim{}).
		Named("rexsession").
		Complete(r)
}
