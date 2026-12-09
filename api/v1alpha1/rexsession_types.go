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

const (
	// LabelSessionID binds a RexSession to a session on the rex-server: the Rex session ID
	// without its "session:" prefix. It survives renames and server restarts.
	LabelSessionID = "rex.rnakamine.github.io/session-id"
)

// RexSessionSpec defines the desired state of RexSession.
type RexSessionSpec struct {
	// suspend deletes the worker Pod and keeps the PVC when true.
	// The operator sets it to true itself when the session goes idle or is closed;
	// the rex-server sets it back to false when someone uses the session again.
	// +optional
	Suspend bool `json:"suspend,omitempty"`

	// image of the worker. Defaults to the operator's default worker image.
	// It must contain dtach, bash and git, and run as uid 1000.
	// +optional
	Image string `json:"image,omitempty"`

	// +optional
	ImagePullPolicy corev1.PullPolicy `json:"imagePullPolicy,omitempty"`

	// resources for the worker container, which runs every program in the session.
	// +optional
	Resources corev1.ResourceRequirements `json:"resources,omitempty"`

	// storage for the PVC that holds /home/rex (agent settings and credentials) and /workspace.
	// +optional
	Storage StorageSpec `json:"storage,omitempty"`

	// repo is cloned into /workspace once, when the directory does not exist yet.
	// Panes start in the clone.
	// +optional
	Repo *RepoSpec `json:"repo,omitempty"`

	// setupScript runs once, after the clone, before the worker first starts.
	// +optional
	SetupScript *corev1.ConfigMapKeySelector `json:"setupScript,omitempty"`

	// env for every program in the worker, such as coding agent credentials from a
	// Secret. Variables the operator blocks (--blocked-env) are rejected.
	// +optional
	Env []corev1.EnvVar `json:"env,omitempty"`

	// envFrom for the worker. Blocked variables are forced to empty.
	// +optional
	EnvFrom []corev1.EnvFromSource `json:"envFrom,omitempty"`

	// idle controls automatic suspend.
	// +optional
	Idle IdleSpec `json:"idle,omitempty"`

	// retention is how long a RexSession is kept after its Rex session was closed;
	// then the RexSession and its PVC are deleted. Defaults to the operator's
	// --default-retention. 0 keeps it forever.
	// +optional
	Retention *metav1.Duration `json:"retention,omitempty"`
}

type StorageSpec struct {
	// size defaults to 10Gi.
	// +optional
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

type IdleSpec struct {
	// timeout suspends the session after this long without activity.
	// Activity is terminal output, a program reporting working, or a client connecting.
	// 0 disables automatic suspend. Defaults to 30m.
	// +optional
	Timeout *metav1.Duration `json:"timeout,omitempty"`

	// waitingTimeout is the shorter timeout used when every program that reports
	// status (OSC 7501) is waiting for the user and no client is attached.
	// 0 disables it. Defaults to 10m.
	// +optional
	WaitingTimeout *metav1.Duration `json:"waitingTimeout,omitempty"`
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

// AgentState summarizes the OSC 7501 program status of the session's panes.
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
	SuspendReasonClosed = "Closed"
)

const (
	// ConditionReady is true when the worker accepts panes.
	ConditionReady = "Ready"
	// ConditionSuspended is true while the worker is gone and only the PVC is kept.
	ConditionSuspended = "Suspended"
	// ConditionPodOutdated is true when the spec changed after the worker was created.
	// The change applies on the next resume, so running programs are not killed.
	ConditionPodOutdated = "PodOutdated"
	// ConditionActivityKnown is false when the operator cannot read activity from the rex-server.
	ConditionActivityKnown = "ActivityKnown"
	// ConditionSessionOpen is false when the bound Rex session no longer exists on the rex-server.
	ConditionSessionOpen = "SessionOpen"
	// ConditionSpecValid is false when the spec sets a blocked environment variable.
	ConditionSpecValid = "SpecValid"
)

// RexSessionStatus defines the observed state of RexSession.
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

	// session is the current label of the bound Rex session on the rex-server.
	// +optional
	Session string `json:"session,omitempty"`

	// +optional
	Activity *Activity `json:"activity,omitempty"`

	// programs reported with OSC 7501, such as a coding agent waiting for permission.
	// +optional
	// +listType=atomic
	Programs []ProgramStatus `json:"programs,omitempty"`

	// +optional
	SuspendReason string `json:"suspendReason,omitempty"`

	// +optional
	SuspendedAt *metav1.Time `json:"suspendedAt,omitempty"`

	// +optional
	ResumedAt *metav1.Time `json:"resumedAt,omitempty"`

	// closedAt is when the bound Rex session was found closed. The retention period
	// counts from here.
	// +optional
	ClosedAt *metav1.Time `json:"closedAt,omitempty"`

	// deleteAt is when the operator will delete the RexSession and its PVC.
	// +optional
	DeleteAt *metav1.Time `json:"deleteAt,omitempty"`
}

type Activity struct {
	// +optional
	LastActivityTime *metav1.Time `json:"lastActivityTime,omitempty"`

	// attachedClients counts Rex clients attached to the session.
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
// +kubebuilder:validation:XValidation:rule="self.metadata.name.size() <= 58",message="name must be at most 58 characters: it is the worker hostname and the PVC name adds -data"
// +kubebuilder:printcolumn:name="Session",type=string,JSONPath=`.status.session`
// +kubebuilder:printcolumn:name="Phase",type=string,JSONPath=`.status.phase`
// +kubebuilder:printcolumn:name="Agent",type=string,JSONPath=`.status.activity.agentState`
// +kubebuilder:printcolumn:name="Clients",type=integer,JSONPath=`.status.activity.attachedClients`
// +kubebuilder:printcolumn:name="Last-Activity",type=date,JSONPath=`.status.activity.lastActivityTime`
// +kubebuilder:printcolumn:name="Idle-Deadline",type=string,JSONPath=`.status.activity.idleDeadline`,priority=1
// +kubebuilder:printcolumn:name="Delete-At",type=string,JSONPath=`.status.deleteAt`,priority=1
// +kubebuilder:printcolumn:name="Age",type=date,JSONPath=`.metadata.creationTimestamp`

// RexSession is the worker of one Rex session on the rex-server: a Pod with
// persistent storage where the session's programs run. It suspends when idle.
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
