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

package v1alpha1

import (
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
)

// RexSessionSpec defines the desired state of RexSession.
type RexSessionSpec struct {
	// suspend deletes the Pod and keeps the PVC when true.
	// The operator sets it to true itself when the session goes idle;
	// set it back to false to resume.
	// +optional
	Suspend bool `json:"suspend,omitempty"`

	// image runs the Rex server. Defaults to the operator's default session image.
	// It must contain rex, git and /bin/sh, and run as uid 1000.
	// +optional
	Image string `json:"image,omitempty"`

	// +optional
	ImagePullPolicy corev1.PullPolicy `json:"imagePullPolicy,omitempty"`

	// resources for the Rex server container, which also runs every program in the session.
	// +optional
	Resources corev1.ResourceRequirements `json:"resources,omitempty"`

	// storage for the PVC that holds /home/rex (including ~/.claude) and /workspace.
	// +optional
	Storage StorageSpec `json:"storage,omitempty"`

	// repo is cloned into /workspace once, when the directory does not exist yet.
	// +optional
	Repo *RepoSpec `json:"repo,omitempty"`

	// setupScript runs once, after the clone, before the Rex server first starts.
	// +optional
	SetupScript *corev1.ConfigMapKeySelector `json:"setupScript,omitempty"`

	// claudeCode configures Claude Code subscription auth.
	// +optional
	ClaudeCode ClaudeCodeSpec `json:"claudeCode,omitempty"`

	// env for the Rex server and every program it runs.
	// ANTHROPIC_API_KEY is rejected: sessions use subscription auth only.
	// +optional
	// +kubebuilder:validation:XValidation:rule="self.all(e, e.name != 'ANTHROPIC_API_KEY')",message="ANTHROPIC_API_KEY is not allowed; use claudeCode.oauthTokenSecretRef"
	Env []corev1.EnvVar `json:"env,omitempty"`

	// envFrom for the Rex server. The operator still forces ANTHROPIC_API_KEY to empty.
	// +optional
	EnvFrom []corev1.EnvFromSource `json:"envFrom,omitempty"`

	// idle controls automatic suspend.
	// +optional
	Idle IdleSpec `json:"idle,omitempty"`

	// tailscale puts the Pod on a tailnet through a Tailscale sidecar.
	// +optional
	Tailscale *TailscaleSpec `json:"tailscale,omitempty"`
}

type StorageSpec struct {
	// +optional
	// +kubebuilder:default="10Gi"
	Size resource.Quantity `json:"size,omitempty"`

	// +optional
	StorageClassName *string `json:"storageClassName,omitempty"`
}

type RepoSpec struct {
	// +required
	// +kubebuilder:validation:MinLength=1
	URL string `json:"url"`

	// ref is a branch or tag to check out. Defaults to the remote's default branch.
	// +optional
	Ref string `json:"ref,omitempty"`

	// dir is the directory under /workspace. Defaults to the repository name.
	// +optional
	// +kubebuilder:validation:Pattern=`^[A-Za-z0-9._-]+$`
	Dir string `json:"dir,omitempty"`
}

type ClaudeCodeSpec struct {
	// oauthTokenSecretRef points to the token from `claude setup-token`,
	// injected as CLAUDE_CODE_OAUTH_TOKEN.
	// +optional
	OAuthTokenSecretRef *corev1.SecretKeySelector `json:"oauthTokenSecretRef,omitempty"`
}

type IdleSpec struct {
	// timeout suspends the session after this long without activity.
	// Activity is terminal output, a program reporting working, or a client connecting.
	// 0 disables automatic suspend.
	// +optional
	// +kubebuilder:default="30m"
	Timeout *metav1.Duration `json:"timeout,omitempty"`

	// waitingTimeout is the shorter timeout used when every program that reports
	// status (OSC 7501) is waiting for the user and no client is attached.
	// 0 disables it.
	// +optional
	// +kubebuilder:default="10m"
	WaitingTimeout *metav1.Duration `json:"waitingTimeout,omitempty"`
}

type TailscaleSpec struct {
	// authKeySecretRef points to a Tailscale auth key. It is needed only for the first
	// login; the node state is kept on the PVC.
	// +required
	AuthKeySecretRef corev1.SecretKeySelector `json:"authKeySecretRef"`

	// hostname on the tailnet. Defaults to the RexSession name.
	// +optional
	Hostname string `json:"hostname,omitempty"`

	// allowTailnetMembers lets every tailnet member allowed by ACLs connect,
	// not only the node owner. Needed when the auth key is tagged.
	// +optional
	AllowTailnetMembers bool `json:"allowTailnetMembers,omitempty"`
}

// RexSessionPhase is a summary of the session's lifecycle for clients.
// +kubebuilder:validation:Enum=Pending;Starting;Running;Suspending;Suspended;Failed
type RexSessionPhase string

const (
	PhasePending    RexSessionPhase = "Pending"
	PhaseStarting   RexSessionPhase = "Starting"
	PhaseRunning    RexSessionPhase = "Running"
	PhaseSuspending RexSessionPhase = "Suspending"
	PhaseSuspended  RexSessionPhase = "Suspended"
	PhaseFailed     RexSessionPhase = "Failed"
)

// AgentState summarizes the OSC 7501 program status of every block.
type AgentState string

const (
	// AgentWorking means at least one program reports working.
	AgentWorking AgentState = "Working"
	// AgentWaiting means programs report status and all of them wait for the user.
	AgentWaiting AgentState = "Waiting"
	// AgentNone means no program reports status.
	AgentNone AgentState = "None"
)

const (
	SuspendReasonManual = "Manual"
	SuspendReasonIdle   = "Idle"
)

const (
	// ConditionReady is true when the Rex server accepts connections.
	ConditionReady = "Ready"
	// ConditionSuspended is true while the Pod is gone and only the PVC is kept.
	ConditionSuspended = "Suspended"
	// ConditionPodOutdated is true when the spec changed after the Pod was created.
	// The change applies on the next resume, so running programs are not killed.
	ConditionPodOutdated = "PodOutdated"
	// ConditionActivityKnown is false when the operator cannot read activity from the Pod.
	ConditionActivityKnown = "ActivityKnown"
)

// RexSessionStatus defines the observed state of RexSession.
// Clients read it to show the session and to decide when to resume and connect.
type RexSessionStatus struct {
	// +optional
	Phase RexSessionPhase `json:"phase,omitempty"`

	// +listType=map
	// +listMapKey=type
	// +optional
	Conditions []metav1.Condition `json:"conditions,omitempty"`

	// +optional
	ObservedGeneration int64 `json:"observedGeneration,omitempty"`

	// +optional
	PodName string `json:"podName,omitempty"`

	// +optional
	ClaimName string `json:"claimName,omitempty"`

	// endpoints lists where a Rex client can connect.
	// +optional
	Endpoints *Endpoints `json:"endpoints,omitempty"`

	// +optional
	Activity *Activity `json:"activity,omitempty"`

	// programs reported with OSC 7501, such as Claude Code waiting for permission.
	// +optional
	// +listType=atomic
	Programs []ProgramStatus `json:"programs,omitempty"`

	// +optional
	SuspendReason string `json:"suspendReason,omitempty"`

	// +optional
	SuspendedAt *metav1.Time `json:"suspendedAt,omitempty"`

	// +optional
	ResumedAt *metav1.Time `json:"resumedAt,omitempty"`
}

type Endpoints struct {
	// portForward is the Pod port that serves Rex on the Pod's loopback,
	// reachable with kubectl port-forward.
	// +optional
	PortForward int32 `json:"portForward,omitempty"`

	// tailnet is the Rex address on the tailnet, such as http://name.tailnet.ts.net:7297.
	// +optional
	Tailnet string `json:"tailnet,omitempty"`
}

type Activity struct {
	// +optional
	LastActivityTime *metav1.Time `json:"lastActivityTime,omitempty"`

	// attachedClients counts Rex clients attached to a session in the server.
	// +optional
	AttachedClients int32 `json:"attachedClients"`

	// +optional
	AgentState AgentState `json:"agentState,omitempty"`

	// waitingSince is when the programs started waiting for the user, or when the
	// last client left, whichever is later.
	// +optional
	WaitingSince *metav1.Time `json:"waitingSince,omitempty"`

	// idleDeadline is when the operator will suspend the session if nothing happens.
	// +optional
	IdleDeadline *metav1.Time `json:"idleDeadline,omitempty"`

	// +optional
	ObservedTime *metav1.Time `json:"observedTime,omitempty"`
}

type ProgramStatus struct {
	// +optional
	Session string `json:"session,omitempty"`
	// +optional
	Block string `json:"block,omitempty"`
	// +optional
	App string `json:"app,omitempty"`
	// state is idle, working, done, blocked or error.
	State string `json:"state"`
	// kind refines blocked: permission, question or auth.
	// +optional
	Kind string `json:"kind,omitempty"`
	// +optional
	Title string `json:"title,omitempty"`
	// +optional
	Message string `json:"message,omitempty"`
	// +optional
	UpdatedAt *metav1.Time `json:"updatedAt,omitempty"`
}

// +kubebuilder:object:root=true
// +kubebuilder:subresource:status
// +kubebuilder:resource:shortName=rexs;rs
// +kubebuilder:validation:XValidation:rule="self.metadata.name.size() <= 58",message="name must be at most 58 characters: it is the Pod hostname and the PVC name adds -data"
// +kubebuilder:printcolumn:name="Phase",type=string,JSONPath=`.status.phase`
// +kubebuilder:printcolumn:name="Agent",type=string,JSONPath=`.status.activity.agentState`
// +kubebuilder:printcolumn:name="Clients",type=integer,JSONPath=`.status.activity.attachedClients`
// +kubebuilder:printcolumn:name="Last-Activity",type=date,JSONPath=`.status.activity.lastActivityTime`
// +kubebuilder:printcolumn:name="Idle-Deadline",type=string,JSONPath=`.status.activity.idleDeadline`
// +kubebuilder:printcolumn:name="Tailnet",type=string,JSONPath=`.status.endpoints.tailnet`,priority=1
// +kubebuilder:printcolumn:name="Age",type=date,JSONPath=`.metadata.creationTimestamp`

// RexSession is a Rex server in a Pod with persistent storage that suspends when idle.
type RexSession struct {
	metav1.TypeMeta `json:",inline"`

	// +optional
	metav1.ObjectMeta `json:"metadata,omitzero"`

	// +optional
	Spec RexSessionSpec `json:"spec"`

	// +optional
	Status RexSessionStatus `json:"status,omitzero"`
}

// +kubebuilder:object:root=true

// RexSessionList contains a list of RexSession
type RexSessionList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitzero"`
	Items           []RexSession `json:"items"`
}

func init() {
	SchemeBuilder.Register(func(s *runtime.Scheme) error {
		s.AddKnownTypes(SchemeGroupVersion, &RexSession{}, &RexSessionList{})
		return nil
	})
}
