package controller

import (
	"fmt"
	"strconv"
	"strings"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/intstr"

	cachev1alpha1 "github.com/example/redis-operator/api/v1alpha1"
)

const (
	// redisContainerName is the name of the Redis container in every Pod.
	redisContainerName = "redis"
	// dataVolumeName is the name of the volume holding the Redis data directory.
	dataVolumeName = "data"
	// dataMountPath is where the data volume is mounted inside the container.
	dataMountPath = "/data"
	// redisUserID is the uid/gid the official redis images use for the "redis" user.
	redisUserID int64 = 999
)

// resourceNames holds every name the operator derives from a RedisCluster.
type resourceNames struct {
	// StatefulSet is the name of the StatefulSet.
	StatefulSet string
	// HeadlessService is the name of the headless Service backing the Pod DNS.
	HeadlessService string
	// ClientService is the name of the ClusterIP Service that points at the master.
	ClientService string
	// MasterPod is the name of the Pod that always runs as the master.
	MasterPod string
	// MasterHost is the FQDN of the master inside the cluster DNS.
	MasterHost string
}

// buildNames derives the names of every resource from the RedisCluster.
//
// The master is always pod-0 of the StatefulSet, so its FQDN is
// "<statefulset>-0.<headless-service>.<namespace>.svc.cluster.local".
func buildNames(cr *cachev1alpha1.RedisCluster) resourceNames {
	statefulSet := cr.Name
	headless := statefulSet + "-headless"

	return resourceNames{
		StatefulSet:     statefulSet,
		HeadlessService: headless,
		ClientService:   statefulSet + "-client",
		MasterPod:       statefulSet + "-0",
		MasterHost: fmt.Sprintf("%s-0.%s.%s.svc.cluster.local",
			statefulSet, headless, cr.Namespace),
	}
}

// clusterLabels are the labels put on every object the operator owns.
func clusterLabels(cr *cachev1alpha1.RedisCluster) map[string]string {
	return map[string]string{
		"app.kubernetes.io/name":       "redis",
		"app.kubernetes.io/instance":   cr.Name,
		"app.kubernetes.io/managed-by": "redis-operator",
	}
}

// selectorLabels are the labels used to select the Pods of this cluster. They
// are a subset of the Pod template labels.
func selectorLabels(cr *cachev1alpha1.RedisCluster) map[string]string {
	return map[string]string{
		"app.kubernetes.io/name":     "redis",
		"app.kubernetes.io/instance": cr.Name,
	}
}

// clientSelectorLabels select the master only.
//
// The label statefulset.kubernetes.io/pod-name is set by the StatefulSet
// controller on every Pod, so pinning the selector to "<statefulset>-0" routes
// every client of the ClusterIP Service to the master.
func clientSelectorLabels(cr *cachev1alpha1.RedisCluster, names resourceNames) map[string]string {
	labels := selectorLabels(cr)
	labels["statefulset.kubernetes.io/pod-name"] = names.MasterPod
	return labels
}

// mergeLabels adds the desired labels to the existing ones.
func mergeLabels(existing, desired map[string]string) map[string]string {
	if existing == nil {
		existing = map[string]string{}
	}
	for k, v := range desired {
		existing[k] = v
	}
	return existing
}

// redisServicePorts is the port definition used by both Services.
func redisServicePorts() []corev1.ServicePort {
	return []corev1.ServicePort{
		{
			Name:       "redis",
			Port:       cachev1alpha1.RedisPort,
			TargetPort: intstr.FromInt32(cachev1alpha1.RedisPort),
			Protocol:   corev1.ProtocolTCP,
		},
	}
}

// podSecurityContext runs the Redis container as the unprivileged "redis" user
// of the official image and makes the data volume group writable.
func podSecurityContext() *corev1.PodSecurityContext {
	return &corev1.PodSecurityContext{
		RunAsUser:    ptr(redisUserID),
		RunAsGroup:   ptr(redisUserID),
		FSGroup:      ptr(redisUserID),
		RunAsNonRoot: ptr(true),
	}
}

// redisContainer builds the container that runs Redis.
//
// The command is a shell script that turns the Pod into the master (ordinal 0)
// or into a replica (ordinal >= 1).
func redisContainer(cr *cachev1alpha1.RedisCluster, names resourceNames) corev1.Container {
	image := cr.Spec.Image
	if image == "" {
		image = cachev1alpha1.DefaultRedisImage
	}

	pullPolicy := cr.Spec.ImagePullPolicy
	if pullPolicy == "" {
		pullPolicy = corev1.PullIfNotPresent
	}

	return corev1.Container{
		Name:            redisContainerName,
		Image:           image,
		ImagePullPolicy: pullPolicy,
		Command:         []string{"/bin/sh", "-c"},
		Args:            []string{normalizedStartupScript()},
		Env: []corev1.EnvVar{
			{
				// POD_IP is injected through the downward API and handed to
				// redis-server via --replica-announce-ip, so that the master
				// learns the routable address of every replica.
				Name: "POD_IP",
				ValueFrom: &corev1.EnvVarSource{
					FieldRef: &corev1.ObjectFieldSelector{FieldPath: "status.podIP"},
				},
			},
			{
				// MASTER_HOST always points at pod-0, never at the Pod itself.
				Name:  "MASTER_HOST",
				Value: names.MasterHost,
			},
			{
				Name:  "REDIS_PORT",
				Value: strconv.Itoa(int(cachev1alpha1.RedisPort)),
			},
		},
		Ports: []corev1.ContainerPort{
			{
				Name:          "redis",
				ContainerPort: cachev1alpha1.RedisPort,
				Protocol:      corev1.ProtocolTCP,
			},
		},
		Resources: cr.Spec.Resources,
		VolumeMounts: []corev1.VolumeMount{
			{Name: dataVolumeName, MountPath: dataMountPath},
		},
		// The startup probe shields the container from the liveness probe while
		// Redis is still loading its AOF/RDB files.
		StartupProbe:   redisProbe(3, 5, 3, 30),
		ReadinessProbe: redisProbe(3, 5, 2, 3),
		LivenessProbe:  redisProbe(10, 10, 3, 5),
		SecurityContext: &corev1.SecurityContext{
			AllowPrivilegeEscalation: ptr(false),
			RunAsNonRoot:             ptr(true),
			Capabilities: &corev1.Capabilities{
				Drop: []corev1.Capability{"ALL"},
			},
		},
	}
}

// redisProbe builds an exec probe that pings Redis.
func redisProbe(initialDelay, period, timeout, failureThreshold int32) *corev1.Probe {
	return &corev1.Probe{
		ProbeHandler: corev1.ProbeHandler{
			Exec: &corev1.ExecAction{
				Command: []string{"/bin/sh", "-c", `redis-cli -t 2 -p "${REDIS_PORT:-6379}" ping | grep -q '^PONG'`},
			},
		},
		InitialDelaySeconds: initialDelay,
		PeriodSeconds:       period,
		TimeoutSeconds:      timeout,
		FailureThreshold:    failureThreshold,
	}
}

// emptyDirVolumes is the ephemeral volume used when no storage is requested.
func emptyDirVolumes() []corev1.Volume {
	return []corev1.Volume{
		{
			Name: dataVolumeName,
			VolumeSource: corev1.VolumeSource{
				EmptyDir: &corev1.EmptyDirVolumeSource{},
			},
		},
	}
}

// volumeClaimTemplates builds the PersistentVolumeClaim template of the
// StatefulSet. It is only used when the RedisCluster asks for storage and the
// StatefulSet is created, because volumeClaimTemplates are immutable.
func volumeClaimTemplates(cr *cachev1alpha1.RedisCluster) ([]corev1.PersistentVolumeClaim, error) {
	if cr.Spec.Storage == nil {
		return nil, nil
	}

	size, err := resource.ParseQuantity(cr.Spec.Storage.Size)
	if err != nil {
		return nil, fmt.Errorf("invalid storage size %q: %w", cr.Spec.Storage.Size, err)
	}

	return []corev1.PersistentVolumeClaim{
		{
			ObjectMeta: metav1.ObjectMeta{Name: dataVolumeName},
			Spec: corev1.PersistentVolumeClaimSpec{
				AccessModes: []corev1.PersistentVolumeAccessMode{corev1.ReadWriteOnce},
				Resources: corev1.VolumeResourceRequirements{
					Requests: corev1.ResourceList{
						corev1.ResourceStorage: size,
					},
				},
			},
		},
	}, nil
}

// ptr returns a pointer to the given value.
func ptr[T any](v T) *T {
	return &v
}

// startupScript is the entrypoint of the Redis container.
//
// The ordinal is taken from the hostname, which the StatefulSet controller sets
// to "<statefulset>-<ordinal>". Ordinal 0 always becomes the master, every other
// ordinal becomes a replica of pod-0.
//
// NOTE: this script runs without any authentication, so Redis is started with
// --protected-mode no to accept connections from the other Pods of the cluster.
// A production setup has to add requirepass/masterauth (or a NetworkPolicy).
const startupScript = `set -e

ORDINAL="${HOSTNAME##*-}"
PORT="${REDIS_PORT:-6379}"

if [ "${ORDINAL}" = "0" ]; then
  # pod-0 is always the master of the cluster.
  exec redis-server \
    --port "${PORT}" \
    --bind 0.0.0.0 \
    --dir /data \
    --appendonly yes \
    --protected-mode no
fi

# pod-1 .. pod-N are replicas. Wait for the master to answer before starting,
# but never block forever: once redis-server is running it retries the
# replication handshake on its own (once per second).
attempt=0
while [ "${attempt}" -lt 30 ]; do
  if redis-cli -t 2 -h "${MASTER_HOST}" -p "${PORT}" ping 2>/dev/null | grep -q '^PONG'; then
    break
  fi
  attempt=$((attempt + 1))
  sleep 2
done

exec redis-server \
  --port "${PORT}" \
  --bind 0.0.0.0 \
  --dir /data \
  --appendonly yes \
  --protected-mode no \
  --replica-announce-ip "${POD_IP}" \
  --replica-announce-port "${PORT}" \
  --replicaof "${MASTER_HOST}" "${PORT}"
`

// normalizedStartupScript returns the entrypoint script with LF line endings.
//
// The script lives in a Go raw string, so a checkout with CRLF line endings
// (the default on Windows) would hand /bin/sh a script whose first line reads
// "set -e\r" -- the shell would reject it and the container would die at once.
func normalizedStartupScript() string {
	return normalizeScript(startupScript)
}

// normalizeScript turns CRLF line endings into LF ones.
func normalizeScript(script string) string {
	return strings.ReplaceAll(script, "\r\n", "\n")
}
