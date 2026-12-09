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

const (
	blockedVar   = "ANTHROPIC_API_KEY"
	sessionLabel = "work"
)

var _ = Describe("RexSession Controller", func() {
	const ns = "default"
	ctx := context.Background()

	var (
		seq       int
		name, sid string
		key       types.NamespacedName
		now       time.Time
		prober    *fakeProber
		r         *RexSessionReconciler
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
		return pod, k8sClient.Get(ctx, types.NamespacedName{Namespace: ns, Name: "rex-worker-" + name}, pod)
	}
	markReady := func(readySince time.Time) {
		pod, err := getPod()
		ExpectWithOffset(1, err).NotTo(HaveOccurred())
		pod.Status.Phase = corev1.PodRunning
		pod.Status.Conditions = []corev1.PodCondition{{
			Type: corev1.PodReady, Status: corev1.ConditionTrue, LastTransitionTime: metav1.NewTime(readySince),
		}}
		ExpectWithOffset(1, k8sClient.Status().Update(ctx, pod)).To(Succeed())
	}
	// envtest has no kubelet: an unscheduled Pod goes at once, others stay terminating until forced.
	dropPod := func() {
		if pod, err := getPod(); err == nil {
			ExpectWithOffset(1, k8sClient.Delete(ctx, pod, client.GracePeriodSeconds(0))).To(Succeed())
			EventuallyWithOffset(1, func() bool { _, err := getPod(); return apierrors.IsNotFound(err) }).Should(BeTrue())
		}
	}
	session := func(s agent.Session) {
		s.ID = sid
		prober.status = agent.Status{ServerUp: true, Sessions: []agent.Session{s}}
	}
	setSpec := func(f func(*rexv1alpha1.RexSessionSpec)) {
		rs := getSession()
		f(&rs.Spec)
		ExpectWithOffset(1, k8sClient.Update(ctx, rs)).To(Succeed())
	}

	BeforeEach(func() {
		seq++
		name = fmt.Sprintf("session-%d", seq)
		sid = fmt.Sprintf("01a25a25-b9db-7960-89f8-%012d", seq)
		key = types.NamespacedName{Namespace: ns, Name: name}
		now = time.Now().Truncate(time.Second)
		prober = &fakeProber{}
		r = &RexSessionReconciler{
			Client:       k8sClient,
			Scheme:       k8sClient.Scheme(),
			Defaults:     Defaults{WorkerImage: "worker:test", IdleTimeout: 30 * time.Minute, WaitingTimeout: 5 * time.Minute, Retention: 24 * time.Hour},
			BlockedEnv:   []string{blockedVar},
			Prober:       prober,
			PollInterval: 30 * time.Second,
			CloseGrace:   2 * time.Minute,
			Now:          func() time.Time { return now },
		}
		rs := &rexv1alpha1.RexSession{ObjectMeta: metav1.ObjectMeta{
			Name: name, Namespace: ns, Labels: map[string]string{rexv1alpha1.LabelSessionID: sid},
		}}
		Expect(k8sClient.Create(ctx, rs)).To(Succeed())
	})

	It("creates a PVC and a worker from an empty spec", func() {
		reconcileOnce()

		pvc := &corev1.PersistentVolumeClaim{}
		Expect(k8sClient.Get(ctx, types.NamespacedName{Namespace: ns, Name: "rex-worker-" + name}, pvc)).To(Succeed())
		Expect(metav1.IsControlledBy(pvc, getSession())).To(BeTrue())

		pod, err := getPod()
		Expect(err).NotTo(HaveOccurred())
		Expect(pod.Spec.InitContainers).To(HaveLen(1))
		Expect(pod.Spec.Containers).To(HaveLen(1))
		w := pod.Spec.Containers[0]
		Expect(w.Name).To(Equal(WorkerContainer))
		Expect(w.Image).To(Equal("worker:test"))
		Expect(w.WorkingDir).To(Equal("/workspace"))
		Expect(w.Env[len(w.Env)-1]).To(Equal(corev1.EnvVar{Name: blockedVar, Value: ""}))
		Expect(w.VolumeMounts).To(ContainElements(
			corev1.VolumeMount{Name: volData, SubPath: "home", MountPath: "/home/rex"},
			corev1.VolumeMount{Name: volData, SubPath: "workspace", MountPath: "/workspace"},
		))
		Expect(*pod.Spec.AutomountServiceAccountToken).To(BeFalse())
		Expect(getSession().Status.Phase).To(Equal(rexv1alpha1.PhasePending))
	})

	It("fills an empty spec from the namespace defaults and flags a worker built from old defaults", func() {
		cm := &corev1.ConfigMap{
			ObjectMeta: metav1.ObjectMeta{Name: DefaultsConfigMap, Namespace: ns},
			Data: map[string]string{"spec": `
image: worker:ns
repo: {url: https://example.com/org/app.git}
envFrom: [{secretRef: {name: agent-credentials}}]
`},
		}
		Expect(k8sClient.Create(ctx, cm)).To(Succeed())
		DeferCleanup(func() { Expect(k8sClient.Delete(ctx, cm)).To(Succeed()) })

		reconcileOnce()
		pod, err := getPod()
		Expect(err).NotTo(HaveOccurred())
		w := pod.Spec.Containers[0]
		Expect(w.Image).To(Equal("worker:ns"))
		Expect(w.WorkingDir).To(Equal("/workspace/app"))
		Expect(w.EnvFrom).To(HaveLen(1))

		markReady(now)
		cm.Data["spec"] = "image: worker:new"
		Expect(k8sClient.Update(ctx, cm)).To(Succeed())
		reconcileOnce()
		Expect(getSession().Status.Conditions).To(ContainElement(And(
			HaveField("Type", rexv1alpha1.ConditionPodOutdated), HaveField("Status", metav1.ConditionTrue),
		)))
	})

	It("refuses to start with a blocked variable in env", func() {
		setSpec(func(s *rexv1alpha1.RexSessionSpec) { s.Env = []corev1.EnvVar{{Name: blockedVar, Value: "sk-ant-x"}} })
		reconcileOnce()

		_, err := getPod()
		Expect(apierrors.IsNotFound(err)).To(BeTrue())
		rs := getSession()
		Expect(rs.Status.Phase).To(Equal(rexv1alpha1.PhaseFailed))
		Expect(rs.Status.Conditions).To(ContainElement(And(
			HaveField("Type", rexv1alpha1.ConditionSpecValid), HaveField("Status", metav1.ConditionFalse),
		)))
	})

	It("rejects names too long for a worker hostname", func() {
		rs := &rexv1alpha1.RexSession{ObjectMeta: metav1.ObjectMeta{Name: strings.Repeat("a", 59), Namespace: ns}}
		Expect(k8sClient.Create(ctx, rs)).To(MatchError(ContainSubstring("at most 58 characters")))
	})

	It("suspends by deleting the worker and resumes on the same PVC", func() {
		session(agent.Session{Label: sessionLabel, LastActivityTime: now})
		reconcileOnce()
		markReady(now)
		reconcileOnce()
		rs := getSession()
		Expect(rs.Status.Phase).To(Equal(rexv1alpha1.PhaseRunning))
		Expect(rs.Status.Session).To(Equal(sessionLabel))

		setSpec(func(s *rexv1alpha1.RexSessionSpec) { s.Suspend = true })
		reconcileOnce()
		Expect(getSession().Status.Phase).To(Equal(rexv1alpha1.PhaseSuspending))
		dropPod()
		reconcileOnce()
		rs = getSession()
		Expect(rs.Status.Phase).To(Equal(rexv1alpha1.PhaseSuspended))
		Expect(rs.Status.SuspendReason).To(Equal(rexv1alpha1.SuspendReasonManual))

		setSpec(func(s *rexv1alpha1.RexSessionSpec) { s.Suspend = false })
		reconcileOnce()
		pod, err := getPod()
		Expect(err).NotTo(HaveOccurred())
		Expect(pod.Spec.Volumes[0].PersistentVolumeClaim.ClaimName).To(Equal("rex-worker-" + name))
		Expect(getSession().Status.ResumedAt).NotTo(BeNil())
	})

	It("suspends itself after the idle timeout", func() {
		reconcileOnce()
		markReady(now.Add(-time.Hour))
		session(agent.Session{LastActivityTime: now.Add(-10 * time.Minute), AgentState: agent.StateNone})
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
		rs.Status.SuspendReason = ""
		Expect(k8sClient.Status().Update(ctx, rs)).To(Succeed())
		reconcileOnce()
		Expect(getSession().Status.SuspendReason).To(Equal(rexv1alpha1.SuspendReasonIdle))
	})

	It("suspends sooner when the agents wait for the user and nobody is attached", func() {
		reconcileOnce()
		markReady(now.Add(-time.Hour))
		session(agent.Session{
			LastActivityTime: now, AgentState: agent.StateWaiting, WaitingSince: now.Add(-6 * time.Minute),
			Programs: []agent.Program{{App: "coding-agent", State: "blocked", Kind: "permission", UpdatedAt: now.Add(-6 * time.Minute)}},
		})
		reconcileOnce()
		rs := getSession()
		Expect(rs.Spec.Suspend).To(BeTrue())
		Expect(rs.Status.Programs).To(HaveLen(1))
	})

	It("keeps running while an attached client watches a waiting agent", func() {
		reconcileOnce()
		markReady(now.Add(-time.Hour))
		session(agent.Session{LastActivityTime: now, AgentState: agent.StateWaiting, AttachedClients: 1, WaitingSince: now.Add(-6 * time.Minute)})
		reconcileOnce()
		Expect(getSession().Spec.Suspend).To(BeFalse())
	})

	It("suspends a closed session and deletes it after its retention", func() {
		session(agent.Session{Label: sessionLabel, LastActivityTime: now})
		reconcileOnce()
		markReady(now)
		reconcileOnce()

		By("a short absence, such as a rex-server restart, is not a close")
		prober.status = agent.Status{ServerUp: true}
		reconcileOnce()
		rs := getSession()
		Expect(rs.Status.ClosedAt).To(BeNil())
		Expect(rs.Spec.Suspend).To(BeFalse())

		By("an absence past the grace period is")
		now = now.Add(3 * time.Minute)
		reconcileOnce()
		rs = getSession()
		Expect(rs.Status.ClosedAt).NotTo(BeNil())
		Expect(rs.Spec.Suspend).To(BeTrue())
		Expect(rs.Status.SuspendReason).To(Equal(rexv1alpha1.SuspendReasonClosed))
		Expect(rs.Status.DeleteAt.Time).To(BeTemporally("==", rs.Status.ClosedAt.Add(24*time.Hour)))

		reconcileOnce()
		dropPod()
		reconcileOnce()
		Expect(getSession().Status.Phase).To(Equal(rexv1alpha1.PhaseSuspended))

		now = now.Add(25 * time.Hour)
		reconcileOnce()
		Eventually(func() bool { return apierrors.IsNotFound(k8sClient.Get(ctx, key, &rexv1alpha1.RexSession{})) }).Should(BeTrue())
	})

	It("forgets the close when the session is bound again", func() {
		reconcileOnce()
		prober.status = agent.Status{ServerUp: true}
		reconcileOnce()
		now = now.Add(3 * time.Minute)
		reconcileOnce()
		Expect(getSession().Status.ClosedAt).NotTo(BeNil())

		session(agent.Session{Label: sessionLabel, LastActivityTime: now})
		reconcileOnce()
		rs := getSession()
		Expect(rs.Status.ClosedAt).To(BeNil())
		Expect(rs.Status.DeleteAt).To(BeNil())
	})

	It("keeps a closed session when retention is 0", func() {
		setSpec(func(s *rexv1alpha1.RexSessionSpec) { s.Retention = &metav1.Duration{} })
		reconcileOnce()
		prober.status = agent.Status{ServerUp: true}
		reconcileOnce()
		now = now.Add(400 * 24 * time.Hour)
		reconcileOnce()
		rs := getSession()
		Expect(rs.Status.ClosedAt).NotTo(BeNil())
		Expect(rs.Status.DeleteAt).To(BeNil())
	})
})
