package controller

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"path"
	"slices"
	"strings"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/utils/ptr"

	rexv1alpha1 "github.com/rnakamine/rex-operator/api/v1alpha1"
)

const (
	uid = 1000

	homeDir      = "/home/rex"
	workspaceDir = "/workspace"
	setupDir     = "/etc/rex-operator/setup"

	// WorkerContainer is the container rexsession-shell execs into.
	WorkerContainer = "worker"
	workerUser      = "rex"

	volData  = "data"
	volSetup = "setup"

	labelSession   = "rex.rnakamine.github.io/session"
	annotationHash = "rex.rnakamine.github.io/pod-spec-hash"

	annotationSuspendReason = "rex.rnakamine.github.io/suspend-reason"
)

// SessionCwd is where panes start: the clone, if there is one.
func SessionCwd(spec *rexv1alpha1.RexSessionSpec) string {
	if spec.Repo != nil {
		return path.Join(workspaceDir, repoDir(spec.Repo))
	}
	return workspaceDir
}

// workerName names both the worker Pod and its PVC; the hostname stays the session's name.
func workerName(rs *rexv1alpha1.RexSession) string { return "rex-worker-" + rs.Name }
func claimName(rs *rexv1alpha1.RexSession) string  { return workerName(rs) }
func podName(rs *rexv1alpha1.RexSession) string    { return workerName(rs) }

func labels(rs *rexv1alpha1.RexSession) map[string]string {
	return map[string]string{
		"app.kubernetes.io/name":       "rex-worker",
		"app.kubernetes.io/managed-by": "rex-operator",
		labelSession:                   rs.Name,
	}
}

func desiredPVC(rs *rexv1alpha1.RexSession, spec *rexv1alpha1.RexSessionSpec) *corev1.PersistentVolumeClaim {
	size := spec.Storage.Size
	if size.IsZero() {
		size = resource.MustParse("10Gi")
	}
	return &corev1.PersistentVolumeClaim{
		ObjectMeta: metav1.ObjectMeta{Name: claimName(rs), Namespace: rs.Namespace, Labels: labels(rs)},
		Spec: corev1.PersistentVolumeClaimSpec{
			AccessModes:      []corev1.PersistentVolumeAccessMode{corev1.ReadWriteOnce},
			StorageClassName: spec.Storage.StorageClassName,
			Resources: corev1.VolumeResourceRequirements{
				Requests: corev1.ResourceList{corev1.ResourceStorage: size},
			},
		},
	}
}

func repoDir(repo *rexv1alpha1.RepoSpec) string {
	if repo.Dir != "" {
		return repo.Dir
	}
	base := path.Base(strings.TrimSuffix(strings.TrimSuffix(repo.URL, "/"), ".git"))
	// scp-style URLs such as git@github.com:org/repo.git have no slash before the owner.
	if i := strings.LastIndex(base, ":"); i >= 0 {
		base = base[i+1:]
	}
	if base == "" || base == "." || base == "/" {
		return "repo"
	}
	return base
}

// prepareScript seeds the home directory, clones the repo and runs the setup script.
// Each step leaves a trace on the PVC, so a resumed session skips it.
const prepareScript = `set -eu
mkdir -p "$HOME/.local/state/rex-operator"
if [ -d /etc/rex-home-skel ]; then cp -a -n /etc/rex-home-skel/. "$HOME"/ 2>/dev/null || true; fi
if [ -n "${REPO_URL:-}" ] && [ ! -e "/workspace/$REPO_DIR" ]; then
  rm -rf "/workspace/.$REPO_DIR.clone"
  if [ -n "${GIT_TOKEN:-}" ]; then
    set -- -c 'credential.helper=!f() { echo username=x-access-token; echo "password=$GIT_TOKEN"; }; f'
  else
    set --
  fi
  git "$@" clone ${REPO_REF:+--branch "$REPO_REF"} "$REPO_URL" "/workspace/.$REPO_DIR.clone"
  mv "/workspace/.$REPO_DIR.clone" "/workspace/$REPO_DIR"
fi
marker="$HOME/.local/state/rex-operator/setup.done"
if [ -f /etc/rex-operator/setup/setup ] && [ ! -e "$marker" ]; then
  cd "/workspace/${REPO_DIR:-}"
  /etc/rex-operator/setup/setup
  date -u +%Y-%m-%dT%H:%M:%SZ > "$marker"
fi
`

// keepAliveScript holds the worker open; panes are separate exec sessions.
// tini, where the image has it, reaps the dtach processes that panes leave behind.
const keepAliveScript = `if command -v tini >/dev/null 2>&1; then exec tini -- sleep infinity; fi
exec sleep infinity
`

func workerEnv(spec *rexv1alpha1.RexSessionSpec, blocked []string) []corev1.EnvVar {
	env := []corev1.EnvVar{
		{Name: "HOME", Value: homeDir},
		{Name: "USER", Value: workerUser},
	}
	if repo := spec.Repo; repo != nil {
		env = append(env,
			corev1.EnvVar{Name: "REPO_URL", Value: repo.URL},
			corev1.EnvVar{Name: "REPO_REF", Value: repo.Ref},
			corev1.EnvVar{Name: "REPO_DIR", Value: repoDir(repo)},
		)
	}
	env = append(env, spec.Env...)
	// env wins over envFrom, so a blocked key inside a referenced Secret or ConfigMap stays empty.
	for _, name := range blocked {
		env = append(env, corev1.EnvVar{Name: name, Value: ""})
	}
	return env
}

// blockedEnvInSpec returns the blocked variables that the effective spec's env sets.
func blockedEnvInSpec(spec *rexv1alpha1.RexSessionSpec, blocked []string) []string {
	var found []string
	for _, e := range spec.Env {
		if slices.Contains(blocked, e.Name) {
			found = append(found, e.Name)
		}
	}
	return found
}

func restrictedSecurityContext() *corev1.SecurityContext {
	return &corev1.SecurityContext{
		AllowPrivilegeEscalation: new(false),
		Capabilities:             &corev1.Capabilities{Drop: []corev1.Capability{"ALL"}},
	}
}

// desiredPod builds the worker Pod from the effective spec (the RexSession's spec with defaults filled in).
func desiredPod(rs *rexv1alpha1.RexSession, spec *rexv1alpha1.RexSessionSpec, blockedEnv []string) *corev1.Pod {
	dataMount := func(sub, at string) corev1.VolumeMount {
		return corev1.VolumeMount{Name: volData, SubPath: sub, MountPath: at}
	}
	mounts := []corev1.VolumeMount{dataMount("home", homeDir), dataMount("workspace", workspaceDir)}
	volumes := []corev1.Volume{{Name: volData, VolumeSource: corev1.VolumeSource{
		PersistentVolumeClaim: &corev1.PersistentVolumeClaimVolumeSource{ClaimName: claimName(rs)},
	}}}

	prepareMounts := append([]corev1.VolumeMount{}, mounts...)
	if s := spec.SetupScript; s != nil {
		volumes = append(volumes, corev1.Volume{Name: volSetup, VolumeSource: corev1.VolumeSource{
			ConfigMap: &corev1.ConfigMapVolumeSource{
				LocalObjectReference: s.LocalObjectReference,
				Items:                []corev1.KeyToPath{{Key: s.Key, Path: "setup", Mode: ptr.To[int32](0o555)}},
				Optional:             s.Optional,
			},
		}})
		prepareMounts = append(prepareMounts, corev1.VolumeMount{Name: volSetup, MountPath: setupDir, ReadOnly: true})
	}

	env := workerEnv(spec, blockedEnv)
	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: podName(rs), Namespace: rs.Namespace, Labels: labels(rs)},
		Spec: corev1.PodSpec{
			AutomountServiceAccountToken: new(false),
			EnableServiceLinks:           new(false),
			Hostname:                     rs.Name,
			SecurityContext: &corev1.PodSecurityContext{
				RunAsUser:           ptr.To[int64](uid),
				RunAsGroup:          ptr.To[int64](uid),
				FSGroup:             ptr.To[int64](uid),
				RunAsNonRoot:        new(true),
				FSGroupChangePolicy: ptr.To(corev1.FSGroupChangeOnRootMismatch),
				SeccompProfile:      &corev1.SeccompProfile{Type: corev1.SeccompProfileTypeRuntimeDefault},
			},
			// Nothing in the worker saves state on SIGTERM; programs are killed either way.
			TerminationGracePeriodSeconds: ptr.To[int64](10),
			InitContainers: []corev1.Container{{
				Name:            "prepare",
				Image:           spec.Image,
				ImagePullPolicy: spec.ImagePullPolicy,
				Command:         []string{"/bin/sh", "-c", prepareScript},
				Env:             env,
				EnvFrom:         spec.EnvFrom,
				WorkingDir:      workspaceDir,
				VolumeMounts:    prepareMounts,
				SecurityContext: restrictedSecurityContext(),
			}},
			Containers: []corev1.Container{{
				Name:            WorkerContainer,
				Image:           spec.Image,
				ImagePullPolicy: spec.ImagePullPolicy,
				Command:         []string{"/bin/sh", "-c", keepAliveScript},
				Env:             env,
				EnvFrom:         spec.EnvFrom,
				WorkingDir:      SessionCwd(spec),
				Resources:       spec.Resources,
				VolumeMounts:    mounts,
				SecurityContext: restrictedSecurityContext(),
			}},
			Volumes: volumes,
		},
	}
	pod.Annotations = map[string]string{annotationHash: podSpecHash(pod)}
	return pod
}

func podSpecHash(pod *corev1.Pod) string {
	b, _ := json.Marshal(pod.Spec)
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:8])
}
