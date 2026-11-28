package controller

import (
	"strings"
	"testing"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	cachev1alpha1 "github.com/example/redis-operator/api/v1alpha1"
)

func testCluster() *cachev1alpha1.RedisCluster {
	return &cachev1alpha1.RedisCluster{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "mycache",
			Namespace: "default",
		},
		Spec: cachev1alpha1.RedisClusterSpec{
			Replicas: 3,
		},
	}
}

func TestBuildNames(t *testing.T) {
	names := buildNames(testCluster())

	if names.StatefulSet != "mycache" {
		t.Errorf("statefulset = %q, want mycache", names.StatefulSet)
	}
	if names.HeadlessService != "mycache-headless" {
		t.Errorf("headless service = %q, want mycache-headless", names.HeadlessService)
	}
	if names.ClientService != "mycache-client" {
		t.Errorf("client service = %q, want mycache-client", names.ClientService)
	}
	if names.MasterPod != "mycache-0" {
		t.Errorf("master pod = %q, want mycache-0", names.MasterPod)
	}
	if want := "mycache-0.mycache-headless.default.svc.cluster.local"; names.MasterHost != want {
		t.Errorf("master host = %q, want %q", names.MasterHost, want)
	}
}

func TestClientSelectorPinsTheMaster(t *testing.T) {
	cr := testCluster()
	names := buildNames(cr)

	selector := clientSelectorLabels(cr, names)
	if got := selector["statefulset.kubernetes.io/pod-name"]; got != names.MasterPod {
		t.Errorf("pod name selector = %q, want %q", got, names.MasterPod)
	}
}

func TestRedisContainer(t *testing.T) {
	cr := testCluster()
	names := buildNames(cr)

	container := redisContainer(cr, names)

	// POD_IP comes from the downward API.
	var podIP *corev1.EnvVarSource
	var masterHost string
	for _, env := range container.Env {
		switch env.Name {
		case "POD_IP":
			podIP = env.ValueFrom
		case "MASTER_HOST":
			masterHost = env.Value
		}
	}
	if podIP == nil || podIP.FieldRef == nil || podIP.FieldRef.FieldPath != "status.podIP" {
		t.Errorf("POD_IP is not taken from status.podIP: %+v", podIP)
	}
	if masterHost != names.MasterHost {
		t.Errorf("MASTER_HOST = %q, want %q", masterHost, names.MasterHost)
	}

	// The script has to distinguish master and replica by the Pod ordinal.
	script := container.Args[0]
	for _, want := range []string{`${HOSTNAME##*-}`, "--replicaof", "--replica-announce-ip", "${MASTER_HOST}"} {
		if !strings.Contains(script, want) {
			t.Errorf("the startup script does not contain %q", want)
		}
	}

	if container.ReadinessProbe == nil || container.LivenessProbe == nil || container.StartupProbe == nil {
		t.Error("the container needs a startup, a readiness and a liveness probe")
	}
}

func TestDesiredStatefulSet(t *testing.T) {
	cr := testCluster()
	names := buildNames(cr)

	sts, err := desiredStatefulSet(cr, names)
	if err != nil {
		t.Fatalf("build desired statefulset: %v", err)
	}

	if sts.Spec.Replicas == nil || *sts.Spec.Replicas != 3 {
		t.Errorf("replicas = %v, want 3", sts.Spec.Replicas)
	}
	if sts.Spec.PodManagementPolicy != appsv1.ParallelPodManagement {
		t.Errorf("pod management policy = %q, want %q", sts.Spec.PodManagementPolicy, appsv1.ParallelPodManagement)
	}
	if sts.Spec.ServiceName != names.HeadlessService {
		t.Errorf("service name = %q, want %q", sts.Spec.ServiceName, names.HeadlessService)
	}
	if sts.Spec.Template.Spec.Subdomain != names.HeadlessService {
		t.Errorf("subdomain = %q, want %q", sts.Spec.Template.Spec.Subdomain, names.HeadlessService)
	}
	if len(sts.Spec.Template.Spec.Containers) != 1 {
		t.Errorf("got %d containers, want 1", len(sts.Spec.Template.Spec.Containers))
	}
	if len(sts.Spec.VolumeClaimTemplates) != 0 {
		t.Errorf("got %d claim templates, want 0", len(sts.Spec.VolumeClaimTemplates))
	}
	if len(sts.Spec.Template.Spec.Volumes) != 1 {
		t.Errorf("got %d volumes, want 1 (emptyDir)", len(sts.Spec.Template.Spec.Volumes))
	}
}

func TestDesiredStatefulSetWithStorage(t *testing.T) {
	cr := testCluster()
	cr.Spec.Storage = &cachev1alpha1.StorageSpec{Size: "2Gi"}
	names := buildNames(cr)

	sts, err := desiredStatefulSet(cr, names)
	if err != nil {
		t.Fatalf("build desired statefulset: %v", err)
	}

	if len(sts.Spec.VolumeClaimTemplates) != 1 {
		t.Fatalf("got %d claim templates, want 1", len(sts.Spec.VolumeClaimTemplates))
	}
	// The claim template provides the "data" volume, a second volume with the
	// same name would be rejected.
	if len(sts.Spec.Template.Spec.Volumes) != 0 {
		t.Errorf("got %d volumes, want 0", len(sts.Spec.Template.Spec.Volumes))
	}
}

func TestDerivedNamesFitIntoALabel(t *testing.T) {
	cr := testCluster()
	cr.Name = strings.Repeat("a", cachev1alpha1.MaxNameLength)
	names := buildNames(cr)

	if len(names.HeadlessService) > 63 {
		t.Fatalf("the headless service name %q does not fit into a DNS-1123 label", names.HeadlessService)
	}
}

func TestNormalizeScript(t *testing.T) {
	// A checkout with CRLF line endings must still produce a usable script,
	// otherwise /bin/sh would read "set -e\r" and the container would die.
	crlf := strings.ReplaceAll(startupScript, "\n", "\r\n")
	if !strings.Contains(crlf, "\r\n") {
		t.Fatal("the test input has to contain CRLF")
	}

	normalized := normalizeScript(crlf)
	if strings.Contains(normalized, "\r") {
		t.Error("the normalised script must not contain carriage returns")
	}
	if strings.Contains(normalized, "set -e\r") {
		t.Error("the first line of the script must not end with a carriage return")
	}
}
