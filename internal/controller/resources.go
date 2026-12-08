package controller

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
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
	// rexPort serves the tailnet, where a bare host name falls back to 7297.
	rexPort = 7297
	// loopbackPort serves kubectl port-forward; the tailnet listener holds 127.0.0.1:rexPort itself.
	loopbackPort = 7296
	agentPort    = 7298

	uid = 1000

	rexBinary    = "rex"
	rexContainer = "rex"
	rexUser      = "rex"

	homeDir      = "/home/rex"
	workspaceDir = "/workspace"
	rexRunDir    = "/run/rex"
	rexSocket    = "unix:///run/rex/server.sock"
	tsRunDir     = "/run/tailscale"
	tsSocket     = "/run/tailscale/tailscaled.sock"
	setupDir     = "/etc/rex-operator/setup"

	volData      = "data"
	volRexRun    = "rex-run"
	volTailscale = "tailscale-run"
	volTmp       = "tmp"
	volSetup     = "setup"

	labelSession   = "rex.rnakamine.github.io/session"
	annotationHash = "rex.rnakamine.github.io/pod-spec-hash"

	annotationSuspendReason = "rex.rnakamine.github.io/suspend-reason"
)

// Images are the operator-wide defaults, set by flags.
type Images struct {
	Session   string
	Agent     string
	Tailscale string
}

// sessionCwd is where the session's first shell starts: the clone, if there is one.
func sessionCwd(rs *rexv1alpha1.RexSession) string {
	if rs.Spec.Repo != nil {
		return path.Join(workspaceDir, repoDir(rs.Spec.Repo))
	}
	return workspaceDir
}

func claimName(rs *rexv1alpha1.RexSession) string { return rs.Name + "-data" }
func podName(rs *rexv1alpha1.RexSession) string   { return rs.Name }

func labels(rs *rexv1alpha1.RexSession) map[string]string {
	return map[string]string{
		"app.kubernetes.io/name":       "rex-session",
		"app.kubernetes.io/managed-by": "rex-operator",
		labelSession:                   rs.Name,
	}
}

func desiredPVC(rs *rexv1alpha1.RexSession) *corev1.PersistentVolumeClaim {
	size := rs.Spec.Storage.Size
	if size.IsZero() {
		size = resource.MustParse("10Gi")
	}
	return &corev1.PersistentVolumeClaim{
		ObjectMeta: metav1.ObjectMeta{Name: claimName(rs), Namespace: rs.Namespace, Labels: labels(rs)},
		Spec: corev1.PersistentVolumeClaimSpec{
			AccessModes:      []corev1.PersistentVolumeAccessMode{corev1.ReadWriteOnce},
			StorageClassName: rs.Spec.Storage.StorageClassName,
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

func rexServerScript(rs *rexv1alpha1.RexSession) string {
	args := []string{
		rexBinary, "server", "run",
		"--listen", rexSocket,
		// Loopback only: reachable through kubectl port-forward, not from the Pod network.
		"--extra-listen", fmt.Sprintf("http://127.0.0.1:%d", loopbackPort), "--allow-anonymous",
		// Info logs every API call, including the readiness probe and the agent's polls.
		"--log-format", "text", "--log-level", "warn",
		// One RexSession is one Rex session; the agent creates it.
		"--max-sessions", "1",
	}
	var wait string
	if rs.Spec.Tailscale != nil {
		args = append(args, "--extra-listen", fmt.Sprintf("tailnet://:%d", rexPort), "--tailscaled-socket", tsSocket)
		if rs.Spec.Tailscale.AllowTailnetMembers {
			args = append(args, "--tailscale-allow-tailnet-members")
		}
		wait = fmt.Sprintf("while [ ! -S %s ]; do sleep 1; done\n", tsSocket)
	}
	return wait + "exec " + strings.Join(args, " ") + "\n"
}

func sessionEnv(rs *rexv1alpha1.RexSession, blocked []string) []corev1.EnvVar {
	env := []corev1.EnvVar{
		{Name: "HOME", Value: homeDir},
		{Name: "USER", Value: rexUser},
		{Name: "REX_RUNTIME_DIR", Value: rexRunDir},
	}
	if repo := rs.Spec.Repo; repo != nil {
		env = append(env,
			corev1.EnvVar{Name: "REPO_URL", Value: repo.URL},
			corev1.EnvVar{Name: "REPO_REF", Value: repo.Ref},
			corev1.EnvVar{Name: "REPO_DIR", Value: repoDir(repo)},
		)
	}
	env = append(env, rs.Spec.Env...)
	// env wins over envFrom, so a blocked key inside a referenced Secret or ConfigMap stays empty.
	for _, name := range blocked {
		env = append(env, corev1.EnvVar{Name: name, Value: ""})
	}
	return env
}

// blockedEnvInSpec returns the blocked variables that spec.env sets.
func blockedEnvInSpec(rs *rexv1alpha1.RexSession, blocked []string) []string {
	var found []string
	for _, e := range rs.Spec.Env {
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

func desiredPod(rs *rexv1alpha1.RexSession, img Images, blockedEnv []string) *corev1.Pod {
	image := rs.Spec.Image
	if image == "" {
		image = img.Session
	}
	dataMount := func(sub, at string) corev1.VolumeMount {
		return corev1.VolumeMount{Name: volData, SubPath: sub, MountPath: at}
	}
	sessionMounts := []corev1.VolumeMount{
		dataMount("home", homeDir),
		dataMount("workspace", workspaceDir),
		{Name: volRexRun, MountPath: rexRunDir},
	}

	volumes := []corev1.Volume{
		{Name: volData, VolumeSource: corev1.VolumeSource{
			PersistentVolumeClaim: &corev1.PersistentVolumeClaimVolumeSource{ClaimName: claimName(rs)},
		}},
		{Name: volRexRun, VolumeSource: corev1.VolumeSource{EmptyDir: &corev1.EmptyDirVolumeSource{}}},
	}

	prepareMounts := append([]corev1.VolumeMount{}, sessionMounts...)
	if s := rs.Spec.SetupScript; s != nil {
		volumes = append(volumes, corev1.Volume{Name: volSetup, VolumeSource: corev1.VolumeSource{
			ConfigMap: &corev1.ConfigMapVolumeSource{
				LocalObjectReference: s.LocalObjectReference,
				Items:                []corev1.KeyToPath{{Key: s.Key, Path: "setup", Mode: ptr.To[int32](0o555)}},
				Optional:             s.Optional,
			},
		}})
		prepareMounts = append(prepareMounts, corev1.VolumeMount{Name: volSetup, MountPath: setupDir, ReadOnly: true})
	}

	env := sessionEnv(rs, blockedEnv)
	initContainers := []corev1.Container{{
		Name:            "prepare",
		Image:           image,
		ImagePullPolicy: rs.Spec.ImagePullPolicy,
		Command:         []string{"/bin/sh", "-c", prepareScript},
		Env:             env,
		EnvFrom:         rs.Spec.EnvFrom,
		WorkingDir:      workspaceDir,
		VolumeMounts:    prepareMounts,
		SecurityContext: restrictedSecurityContext(),
	}}

	agentArgs := []string{
		"--rex-server", rexSocket, fmt.Sprintf("--listen=:%d", agentPort),
		"--session-label", rs.Name, "--session-cwd", sessionCwd(rs),
	}
	agentMounts := []corev1.VolumeMount{{Name: volRexRun, MountPath: rexRunDir}}

	if ts := rs.Spec.Tailscale; ts != nil {
		hostname := ts.Hostname
		if hostname == "" {
			hostname = rs.Name
		}
		volumes = append(volumes,
			corev1.Volume{Name: volTailscale, VolumeSource: corev1.VolumeSource{EmptyDir: &corev1.EmptyDirVolumeSource{}}},
			corev1.Volume{Name: volTmp, VolumeSource: corev1.VolumeSource{EmptyDir: &corev1.EmptyDirVolumeSource{}}},
		)
		tsMount := corev1.VolumeMount{Name: volTailscale, MountPath: tsRunDir}
		sessionMounts = append(sessionMounts, tsMount)
		agentMounts = append(agentMounts, tsMount)
		agentArgs = append(agentArgs, "--tailscaled-socket", tsSocket)
		sc := restrictedSecurityContext()
		sc.ReadOnlyRootFilesystem = new(true)
		initContainers = append(initContainers, corev1.Container{
			Name:          "tailscale",
			Image:         img.Tailscale,
			RestartPolicy: ptr.To(corev1.ContainerRestartPolicyAlways),
			Env: []corev1.EnvVar{
				{Name: "TS_USERSPACE", Value: "true"},
				{Name: "TS_SOCKET", Value: tsSocket},
				// State on the PVC keeps the same node across suspend, so the auth key is used once.
				{Name: "TS_STATE_DIR", Value: "/var/lib/tailscale"},
				{Name: "TS_KUBE_SECRET", Value: ""},
				{Name: "TS_AUTH_ONCE", Value: "true"},
				{Name: "TS_HOSTNAME", Value: hostname},
				{Name: "TS_AUTHKEY", ValueFrom: &corev1.EnvVarSource{SecretKeyRef: &ts.AuthKeySecretRef}},
			},
			VolumeMounts: []corev1.VolumeMount{
				dataMount("tailscale", "/var/lib/tailscale"),
				tsMount,
				{Name: volTmp, MountPath: "/tmp"},
			},
			SecurityContext: sc,
		})
	}

	initContainers = append(initContainers, corev1.Container{
		Name:          "agent",
		Image:         img.Agent,
		RestartPolicy: ptr.To(corev1.ContainerRestartPolicyAlways),
		Args:          agentArgs,
		Ports:         []corev1.ContainerPort{{Name: "agent", ContainerPort: agentPort}},
		VolumeMounts:  agentMounts,
		Resources: corev1.ResourceRequirements{
			Requests: corev1.ResourceList{
				corev1.ResourceCPU:    resource.MustParse("10m"),
				corev1.ResourceMemory: resource.MustParse("32Mi"),
			},
			Limits: corev1.ResourceList{corev1.ResourceMemory: resource.MustParse("128Mi")},
		},
		SecurityContext: restrictedSecurityContext(),
	})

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
			// Rex saves its sessions on SIGTERM before exiting.
			TerminationGracePeriodSeconds: ptr.To[int64](30),
			InitContainers:                initContainers,
			Containers: []corev1.Container{{
				Name:            rexContainer,
				Image:           image,
				ImagePullPolicy: rs.Spec.ImagePullPolicy,
				Command:         []string{"/bin/sh", "-c", rexServerScript(rs)},
				Env:             env,
				EnvFrom:         rs.Spec.EnvFrom,
				WorkingDir:      workspaceDir,
				Resources:       rs.Spec.Resources,
				Ports:           []corev1.ContainerPort{{Name: "rex-loopback", ContainerPort: loopbackPort}},
				ReadinessProbe: &corev1.Probe{
					ProbeHandler: corev1.ProbeHandler{Exec: &corev1.ExecAction{
						Command: []string{rexBinary, "-S", rexSocket, "--autostart=false", "server", "status"},
					}},
					PeriodSeconds:  10,
					TimeoutSeconds: 5,
				},
				VolumeMounts:    sessionMounts,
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
