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
	"strings"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	rexv1alpha1 "github.com/rnakamine/rex-operator/api/v1alpha1"
	"github.com/rnakamine/rex-operator/internal/agent"
)

type fakeProber struct {
	status agent.Status
	err    error
}

func (f *fakeProber) Probe(context.Context, string) (agent.Status, error) { return f.status, f.err }

var _ = Describe("RexSession Controller", func() {
	const ns = "default"
	ctx := context.Background()

	var (
		seq    int
		name   string
		key    types.NamespacedName
		now    time.Time
		prober *fakeProber
		r      *RexSessionReconciler
	)

	reconcileOnce := func() {
		_, err := r.Reconcile(ctx, reconcile.Request{NamespacedName: key})
		ExpectWithOffset(1, err).NotTo(HaveOccurred())
	}
	getSession := func() *rexv1alpha1.RexSession {
		rs := &rexv1alpha1.RexSession{}
		ExpectWithOffset(1, k8sClient.Get(ctx, key, rs)).To(Succeed())
		return rs
	}
	getPod := func() (*corev1.Pod, error) {
		pod := &corev1.Pod{}
		return pod, k8sClient.Get(ctx, key, pod)
	}
	markReady := func(readySince time.Time) {
		pod, err := getPod()
		ExpectWithOffset(1, err).NotTo(HaveOccurred())
		pod.Spec.NodeName = ""
		pod.Status.Phase = corev1.PodRunning
		pod.Status.PodIP = "10.0.0.1"
		pod.Status.Conditions = []corev1.PodCondition{{
			Type: corev1.PodReady, Status: corev1.ConditionTrue, LastTransitionTime: metav1.NewTime(readySince),
		}}
		ExpectWithOffset(1, k8sClient.Status().Update(ctx, pod)).To(Succeed())
	}
	// envtest has no kubelet, so a deleted Pod stays terminating until forced.
	forceDeletePod := func() {
		pod, err := getPod()
		ExpectWithOffset(1, err).NotTo(HaveOccurred())
		ExpectWithOffset(1, k8sClient.Delete(ctx, pod, client.GracePeriodSeconds(0))).To(Succeed())
		EventuallyWithOffset(1, func() bool { _, err := getPod(); return apierrors.IsNotFound(err) }).Should(BeTrue())
	}

	BeforeEach(func() {
		seq++
		name = fmt.Sprintf("session-%d", seq)
		key = types.NamespacedName{Namespace: ns, Name: name}
		now = time.Now().Truncate(time.Second)
		prober = &fakeProber{}
		r = &RexSessionReconciler{
			Client:       k8sClient,
			Scheme:       k8sClient.Scheme(),
			Images:       Images{Session: "session:test", Agent: "agent:test", Tailscale: "tailscale:test"},
			BlockedEnv:   []string{"ANTHROPIC_API_KEY"},
			Prober:       prober,
			PollInterval: 30 * time.Second,
			Now:          func() time.Time { return now },
		}
		rs := &rexv1alpha1.RexSession{
			ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: ns},
			Spec: rexv1alpha1.RexSessionSpec{
				Env: []corev1.EnvVar{{Name: "AGENT_TOKEN", ValueFrom: &corev1.EnvVarSource{
					SecretKeyRef: &corev1.SecretKeySelector{
						LocalObjectReference: corev1.LocalObjectReference{Name: "agent-credentials"}, Key: "token",
					},
				}}},
				Idle: rexv1alpha1.IdleSpec{
					Timeout:        &metav1.Duration{Duration: 30 * time.Minute},
					WaitingTimeout: &metav1.Duration{Duration: 5 * time.Minute},
				},
			},
		}
		Expect(k8sClient.Create(ctx, rs)).To(Succeed())
	})

	It("creates a PVC and a Pod with the session layout", func() {
		reconcileOnce()

		pvc := &corev1.PersistentVolumeClaim{}
		Expect(k8sClient.Get(ctx, types.NamespacedName{Namespace: ns, Name: name + "-data"}, pvc)).To(Succeed())
		Expect(metav1.IsControlledBy(pvc, getSession())).To(BeTrue())

		pod, err := getPod()
		Expect(err).NotTo(HaveOccurred())
		rex := pod.Spec.Containers[0]
		Expect(rex.Image).To(Equal("session:test"))
		Expect(rex.Command[2]).To(ContainSubstring("--extra-listen http://127.0.0.1:7296"))
		Expect(rex.Command[2]).To(ContainSubstring("--max-sessions 1"))
		Expect(rex.Env).To(ContainElement(HaveField("Name", "AGENT_TOKEN")))
		Expect(rex.Env[len(rex.Env)-1]).To(Equal(corev1.EnvVar{Name: "ANTHROPIC_API_KEY", Value: ""}))
		Expect(rex.VolumeMounts).To(ContainElements(
			corev1.VolumeMount{Name: volData, SubPath: "home", MountPath: "/home/rex"},
			corev1.VolumeMount{Name: volData, SubPath: "workspace", MountPath: "/workspace"},
		))
		Expect(pod.Spec.InitContainers).To(HaveLen(2))
		Expect(pod.Spec.InitContainers[1].Name).To(Equal("agent"))
		Expect(pod.Spec.InitContainers[1].Args).To(ContainElements("--session-label", name, "--session-cwd", "/workspace"))

		rs := getSession()
		Expect(rs.Status.ClaimName).To(Equal(name + "-data"))
		Expect(rs.Status.Phase).To(Equal(rexv1alpha1.PhasePending))
	})

	It("adds a Tailscale sidecar that starts before the Rex server", func() {
		rs := getSession()
		rs.Spec.Tailscale = &rexv1alpha1.TailscaleSpec{AuthKeySecretRef: corev1.SecretKeySelector{
			LocalObjectReference: corev1.LocalObjectReference{Name: "ts"}, Key: "authkey",
		}}
		Expect(k8sClient.Update(ctx, rs)).To(Succeed())
		reconcileOnce()

		pod, err := getPod()
		Expect(err).NotTo(HaveOccurred())
		Expect(pod.Spec.InitContainers).To(HaveLen(3))
		ts := pod.Spec.InitContainers[1]
		Expect(ts.Name).To(Equal("tailscale"))
		Expect(*ts.RestartPolicy).To(Equal(corev1.ContainerRestartPolicyAlways))
		Expect(ts.Env).To(ContainElement(corev1.EnvVar{Name: "TS_HOSTNAME", Value: name}))
		Expect(ts.VolumeMounts).To(ContainElement(corev1.VolumeMount{Name: volData, SubPath: "tailscale", MountPath: "/var/lib/tailscale"}))
		script := pod.Spec.Containers[0].Command[2]
		Expect(script).To(HavePrefix("while [ ! -S /run/tailscale/tailscaled.sock ]"))
		Expect(script).To(ContainSubstring("--extra-listen tailnet://:7297"))
		Expect(pod.Spec.InitContainers[2].Args).To(ContainElement("--tailscaled-socket"))
	})

	It("rejects names too long for a Pod hostname", func() {
		rs := &rexv1alpha1.RexSession{ObjectMeta: metav1.ObjectMeta{Name: strings.Repeat("a", 59), Namespace: ns}}
		Expect(k8sClient.Create(ctx, rs)).To(MatchError(ContainSubstring("at most 58 characters")))
	})

	It("refuses to start with a blocked variable in env", func() {
		rs := getSession()
		rs.Spec.Env = []corev1.EnvVar{{Name: "ANTHROPIC_API_KEY", Value: "sk-ant-x"}}
		Expect(k8sClient.Update(ctx, rs)).To(Succeed())
		reconcileOnce()

		_, err := getPod()
		Expect(apierrors.IsNotFound(err)).To(BeTrue())
		rs = getSession()
		Expect(rs.Status.Phase).To(Equal(rexv1alpha1.PhaseFailed))
		Expect(rs.Status.Conditions).To(ContainElement(And(
			HaveField("Type", rexv1alpha1.ConditionSpecValid), HaveField("Status", metav1.ConditionFalse),
		)))
	})

	It("reports the Rex session once the agent sees it", func() {
		reconcileOnce()
		markReady(now)
		prober.status = agent.Status{ServerUp: true, LastActivityTime: now, AgentState: agent.StateNone, Sessions: []string{name}}
		reconcileOnce()
		Expect(getSession().Status.Session).To(Equal(name))
	})

	It("suspends by deleting the Pod and resumes on the same PVC", func() {
		reconcileOnce()
		markReady(now)
		reconcileOnce()
		Expect(getSession().Status.Phase).To(Equal(rexv1alpha1.PhaseRunning))

		rs := getSession()
		rs.Spec.Suspend = true
		Expect(k8sClient.Update(ctx, rs)).To(Succeed())
		reconcileOnce()
		Expect(getSession().Status.Phase).To(Equal(rexv1alpha1.PhaseSuspending))
		// The API server deletes an unscheduled Pod at once; otherwise it is terminating.
		if pod, err := getPod(); err == nil {
			Expect(pod.DeletionTimestamp).NotTo(BeNil())
			forceDeletePod()
		}
		reconcileOnce()
		rs = getSession()
		Expect(rs.Status.Phase).To(Equal(rexv1alpha1.PhaseSuspended))
		Expect(rs.Status.SuspendReason).To(Equal(rexv1alpha1.SuspendReasonManual))
		Expect(rs.Status.SuspendedAt).NotTo(BeNil())
		pvc := &corev1.PersistentVolumeClaim{}
		Expect(k8sClient.Get(ctx, types.NamespacedName{Namespace: ns, Name: name + "-data"}, pvc)).To(Succeed())

		rs.Spec.Suspend = false
		Expect(k8sClient.Update(ctx, rs)).To(Succeed())
		reconcileOnce()
		pod, err := getPod()
		Expect(err).NotTo(HaveOccurred())
		Expect(pod.Spec.Volumes[0].PersistentVolumeClaim.ClaimName).To(Equal(name + "-data"))
		rs = getSession()
		Expect(rs.Status.ResumedAt).NotTo(BeNil())
		Expect(rs.Status.SuspendReason).To(BeEmpty())
	})

	It("suspends itself after the idle timeout", func() {
		reconcileOnce()
		started := now.Add(-time.Hour)
		markReady(started)
		prober.status = agent.Status{ServerUp: true, LastActivityTime: now.Add(-10 * time.Minute), AgentState: agent.StateNone}
		reconcileOnce()
		rs := getSession()
		Expect(rs.Spec.Suspend).To(BeFalse())
		Expect(rs.Status.Activity.IdleDeadline.Time).To(BeTemporally("==", now.Add(20*time.Minute)))

		now = now.Add(21 * time.Minute)
		reconcileOnce()
		rs = getSession()
		Expect(rs.Spec.Suspend).To(BeTrue())
		Expect(rs.Status.SuspendReason).To(Equal(rexv1alpha1.SuspendReasonIdle))

		By("a reconcile that still sees the old status keeps the reason")
		rs = getSession()
		rs.Status.SuspendReason = ""
		Expect(k8sClient.Status().Update(ctx, rs)).To(Succeed())
		reconcileOnce()
		Expect(getSession().Status.SuspendReason).To(Equal(rexv1alpha1.SuspendReasonIdle))

		By("resuming clears the reason")
		rs = getSession()
		rs.Spec.Suspend = false
		Expect(k8sClient.Update(ctx, rs)).To(Succeed())
		reconcileOnce()
		rs = getSession()
		Expect(rs.Annotations).NotTo(HaveKey(annotationSuspendReason))
		Expect(rs.Status.SuspendReason).To(BeEmpty())
	})

	It("suspends sooner when the agent waits for the user and nobody is attached", func() {
		reconcileOnce()
		markReady(now.Add(-time.Hour))
		prober.status = agent.Status{
			ServerUp: true, LastActivityTime: now, AgentState: agent.StateWaiting, WaitingSince: now.Add(-6 * time.Minute),
			Programs: []agent.Program{{App: "coding-agent", State: "blocked", Kind: "permission", UpdatedAt: now.Add(-6 * time.Minute)}},
		}
		reconcileOnce()
		rs := getSession()
		Expect(rs.Spec.Suspend).To(BeTrue())
		Expect(rs.Status.Programs).To(HaveLen(1))
	})

	It("keeps running while an attached client watches a waiting agent", func() {
		reconcileOnce()
		markReady(now.Add(-time.Hour))
		prober.status = agent.Status{
			ServerUp: true, LastActivityTime: now, AgentState: agent.StateWaiting, AttachedClients: 1, WaitingSince: now.Add(-6 * time.Minute),
		}
		reconcileOnce()
		Expect(getSession().Spec.Suspend).To(BeFalse())
	})
})
