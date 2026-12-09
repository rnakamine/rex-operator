package controller

import (
	"context"
	"fmt"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/yaml"

	rexv1alpha1 "github.com/rnakamine/rex-operator/api/v1alpha1"
)

// DefaultsConfigMap is the ConfigMap, in each RexSession's namespace, whose "spec" key holds
// a RexSessionSpec. Its fields fill the ones a RexSession leaves empty, at every reconcile,
// so a change reaches existing sessions at their next resume.
const DefaultsConfigMap = "rex-session-defaults"

const defaultsKey = "spec"

// Defaults are the operator-wide fallbacks behind the per-namespace ConfigMap.
type Defaults struct {
	WorkerImage    string
	IdleTimeout    time.Duration
	WaitingTimeout time.Duration
	Retention      time.Duration
}

func (r *RexSessionReconciler) loadDefaults(ctx context.Context, namespace string) (*rexv1alpha1.RexSessionSpec, error) {
	cm := &corev1.ConfigMap{}
	err := r.Get(ctx, client.ObjectKey{Namespace: namespace, Name: DefaultsConfigMap}, cm)
	if apierrors.IsNotFound(err) {
		return &rexv1alpha1.RexSessionSpec{}, nil
	}
	if err != nil {
		return nil, err
	}
	spec := &rexv1alpha1.RexSessionSpec{}
	if err := yaml.UnmarshalStrict([]byte(cm.Data[defaultsKey]), spec); err != nil {
		return nil, fmt.Errorf("configmap %s/%s key %q: %w", namespace, DefaultsConfigMap, defaultsKey, err)
	}
	return spec, nil
}

// effectiveSpec fills the fields the RexSession leaves empty from the namespace defaults,
// then from the operator's flags. suspend is never defaulted.
func effectiveSpec(own, ns *rexv1alpha1.RexSessionSpec, d Defaults) *rexv1alpha1.RexSessionSpec {
	out := own.DeepCopy()
	if out.Image == "" {
		out.Image = ns.Image
	}
	if out.Image == "" {
		out.Image = d.WorkerImage
	}
	if out.ImagePullPolicy == "" {
		out.ImagePullPolicy = ns.ImagePullPolicy
	}
	if out.Resources.Requests == nil && out.Resources.Limits == nil {
		out.Resources = *ns.Resources.DeepCopy()
	}
	if out.Storage.Size.IsZero() {
		out.Storage.Size = ns.Storage.Size
	}
	if out.Storage.StorageClassName == nil {
		out.Storage.StorageClassName = ns.Storage.StorageClassName
	}
	if out.Repo == nil {
		out.Repo = ns.Repo.DeepCopy()
	}
	if out.SetupScript == nil {
		out.SetupScript = ns.SetupScript.DeepCopy()
	}
	if len(out.Env) == 0 {
		out.Env = append(out.Env, ns.Env...)
	}
	if len(out.EnvFrom) == 0 {
		out.EnvFrom = append(out.EnvFrom, ns.EnvFrom...)
	}
	out.Idle.Timeout = firstDuration(out.Idle.Timeout, ns.Idle.Timeout, d.IdleTimeout)
	out.Idle.WaitingTimeout = firstDuration(out.Idle.WaitingTimeout, ns.Idle.WaitingTimeout, d.WaitingTimeout)
	out.Retention = firstDuration(out.Retention, ns.Retention, d.Retention)
	return out
}

func firstDuration(a, b *metav1.Duration, def time.Duration) *metav1.Duration {
	switch {
	case a != nil:
		return a
	case b != nil:
		return b
	}
	return &metav1.Duration{Duration: def}
}
