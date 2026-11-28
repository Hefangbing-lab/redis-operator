package controller

import (
	"context"
	"fmt"
	"strings"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/record"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	"sigs.k8s.io/controller-runtime/pkg/log"

	cachev1alpha1 "github.com/example/redis-operator/api/v1alpha1"
	redisclient "github.com/example/redis-operator/pkg/redis"
)

const (
	// redisUnreachableRequeue is used when the master cannot be reached.
	redisUnreachableRequeue = 10 * time.Second
	// degradedRequeue is used when the cluster exists but is not healthy.
	degradedRequeue = 30 * time.Second
	// healthyRequeue refreshes the status even when nothing changed.
	healthyRequeue = 30 * time.Second
	// probeDeadline is the hard deadline of a single probe of the master.
	probeDeadline = 45 * time.Second
)

// Prober reads the INFO sections of a Redis server.
type Prober interface {
	Info(ctx context.Context, addr string) (map[string]string, error)
}

// tcpProber is the default Prober, it talks RESP over TCP.
type tcpProber struct {
	timeout time.Duration
}

func (p tcpProber) Info(ctx context.Context, addr string) (map[string]string, error) {
	c, err := redisclient.Dial(ctx, addr, p.timeout)
	if err != nil {
		return nil, err
	}
	defer func() {
		_ = c.Close()
	}()

	return c.Info("replication")
}

// RedisClusterReconciler reconciles a RedisCluster object.
type RedisClusterReconciler struct {
	client.Client
	Scheme   *runtime.Scheme
	Recorder record.EventRecorder

	// Prober talks to Redis. It is a field so that tests can replace it.
	Prober Prober
	// ExecProber is the fallback for an operator that runs outside of the
	// cluster: it reads the replication state through the API server, because
	// the cluster DNS names do not resolve there.
	ExecProber *ExecProber
	// ProbeTimeout is the timeout of a single probe of the master.
	ProbeTimeout time.Duration
}

// +kubebuilder:rbac:groups=cache.example.com,resources=redisclusters,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups=cache.example.com,resources=redisclusters/status,verbs=get;update;patch
// +kubebuilder:rbac:groups=cache.example.com,resources=redisclusters/finalizers,verbs=update
// +kubebuilder:rbac:groups=apps,resources=statefulsets,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups="",resources=services,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups="",resources=pods,verbs=get;list;watch
// +kubebuilder:rbac:groups="",resources=pods/exec,verbs=create
// +kubebuilder:rbac:groups="",resources=events,verbs=create;patch

// Reconcile drives one RedisCluster to its desired state.
//
// The loop is idempotent: every resource is created or updated with
// controllerutil.CreateOrUpdate and the mutate function only writes the desired
// state, never reads the state of the cluster.
func (r *RedisClusterReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	logger := log.FromContext(ctx)

	cr := &cachev1alpha1.RedisCluster{}
	if err := r.Get(ctx, req.NamespacedName, cr); err != nil {
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}

	if !cr.DeletionTimestamp.IsZero() {
		// No finalizer on purpose: the StatefulSet and the Services are removed
		// by the garbage collector through their owner references.
		return ctrl.Result{}, nil
	}

	names := buildNames(cr)

	// Guard 1: every derived name has to fit into a DNS-1123 label.
	if len(names.HeadlessService) > 63 {
		msg := fmt.Sprintf("the derived Service name %q is longer than 63 characters, the RedisCluster name must be at most %d characters",
			names.HeadlessService, cachev1alpha1.MaxNameLength)
		r.event(cr, corev1.EventTypeWarning, "ResourceNameTooLong", msg)
		return r.setStatus(ctx, cr, metav1.ConditionUnknown, "ResourceNameTooLong", msg, degradedRequeue)
	}

	// Guard 2: the headless Service has to stay headless. spec.clusterIP is
	// immutable, so a Service that was replaced by a regular ClusterIP Service
	// cannot be repaired in place. Report it instead of deleting a Service that
	// running Pods depend on.
	drift, err := r.headlessServiceDrift(ctx, cr, names)
	if err != nil {
		return ctrl.Result{}, fmt.Errorf("inspect headless service: %w", err)
	}
	if drift != "" {
		msg := fmt.Sprintf("Service %q is not a headless Service (%s): spec.clusterIP is immutable, recreate it as a headless Service",
			names.HeadlessService, drift)
		r.event(cr, corev1.EventTypeWarning, "HeadlessServiceDrift", msg)
		return r.setStatus(ctx, cr, metav1.ConditionUnknown, "HeadlessServiceDrift", msg, degradedRequeue)
	}

	// 1) headless Service: stable DNS for every Pod of the cluster.
	if err := r.ensureHeadlessService(ctx, cr, names); err != nil {
		return ctrl.Result{}, err
	}

	// 2) client Service: a ClusterIP Service that only points at the master.
	if err := r.ensureClientService(ctx, cr, names); err != nil {
		return ctrl.Result{}, err
	}

	// 3) StatefulSet with the Pod template.
	sts, err := r.ensureStatefulSet(ctx, cr, names)
	if err != nil {
		return ctrl.Result{}, err
	}

	// The volume mode of an existing StatefulSet cannot be changed, the claim
	// templates are immutable. Tell the user what has to be done.
	if wanted, actual := cr.Spec.Storage != nil, len(sts.Spec.VolumeClaimTemplates) > 0; wanted != actual {
		r.event(cr, corev1.EventTypeWarning, "StorageModeMismatch",
			"the storage mode of an existing StatefulSet cannot be changed, delete the StatefulSet to switch between emptyDir and PersistentVolumeClaims")
	}

	// 4) status: ask the master how many replicas are really attached to it.
	base := cr.DeepCopy()
	cr.Status.ObservedGeneration = cr.Generation
	cr.Status.MasterPod = names.MasterPod
	cr.Status.StsReadyReplicas = sts.Status.ReadyReplicas
	cr.Status.LastProbeTime = &metav1.Time{Time: time.Now()}

	state, addr, err := r.probeMaster(ctx, cr, names)
	if err != nil {
		// Not being able to reach Redis is not a reconcile error: the cluster
		// may simply not be up yet. Record the situation and try again later.
		cr.Status.ConnectedReplicas = 0
		cr.Status.Phase = cachev1alpha1.PhaseUnknown
		setReadyCondition(cr, metav1.ConditionUnknown, "RedisUnreachable", err.Error())
		if perr := r.patchStatus(ctx, cr, base); perr != nil {
			return ctrl.Result{}, perr
		}
		logger.Info("the master is not reachable yet", "error", err.Error())
		return ctrl.Result{RequeueAfter: redisUnreachableRequeue}, nil
	}

	connected := state.ReplicaCount()
	cr.Status.ConnectedReplicas = connected
	cr.Status.Phase = clusterPhase(cr, sts, connected)

	if connected == cr.Spec.Replicas-1 {
		setReadyCondition(cr, metav1.ConditionTrue, "ClusterHealthy",
			fmt.Sprintf("%d/%d replicas are connected to the master", connected, cr.Spec.Replicas-1))
	} else {
		setReadyCondition(cr, metav1.ConditionFalse, "PartialCluster",
			fmt.Sprintf("%d/%d replicas are connected to the master", connected, cr.Spec.Replicas-1))
	}

	if err := r.patchStatus(ctx, cr, base); err != nil {
		return ctrl.Result{}, err
	}

	logger.Info("cluster state", "endpoint", addr, "connectedReplicas", connected, "phase", cr.Status.Phase)
	return ctrl.Result{RequeueAfter: healthyRequeue}, nil
}

// ensureHeadlessService creates or updates the headless Service of the cluster.
func (r *RedisClusterReconciler) ensureHeadlessService(ctx context.Context, cr *cachev1alpha1.RedisCluster, names resourceNames) error {
	svc := &corev1.Service{
		ObjectMeta: metav1.ObjectMeta{
			Name:      names.HeadlessService,
			Namespace: cr.Namespace,
		},
	}

	if _, err := controllerutil.CreateOrUpdate(ctx, r.Client, svc, func() error {
		svc.Labels = mergeLabels(svc.Labels, clusterLabels(cr))
		svc.Spec.Type = corev1.ServiceTypeClusterIP
		// A headless Service has no cluster IP. The field is immutable, but the
		// drift guard in Reconcile makes sure that it is already "None" here.
		svc.Spec.ClusterIP = corev1.ClusterIPNone
		// Publish the addresses of Pods that are not ready yet: a replica has to
		// be able to find the master before the master becomes ready.
		svc.Spec.PublishNotReadyAddresses = true
		svc.Spec.Selector = selectorLabels(cr)
		svc.Spec.Ports = redisServicePorts()
		return controllerutil.SetControllerReference(cr, svc, r.Scheme)
	}); err != nil {
		return fmt.Errorf("ensure headless service %s: %w", names.HeadlessService, err)
	}

	return nil
}

// ensureClientService creates or updates the ClusterIP Service that points at
// the master.
func (r *RedisClusterReconciler) ensureClientService(ctx context.Context, cr *cachev1alpha1.RedisCluster, names resourceNames) error {
	svc := &corev1.Service{
		ObjectMeta: metav1.ObjectMeta{
			Name:      names.ClientService,
			Namespace: cr.Namespace,
		},
	}

	if _, err := controllerutil.CreateOrUpdate(ctx, r.Client, svc, func() error {
		svc.Labels = mergeLabels(svc.Labels, clusterLabels(cr))
		svc.Spec.Type = corev1.ServiceTypeClusterIP
		// spec.clusterIP is immutable and holds the address allocated by the API
		// server, so it is deliberately never written here.
		svc.Spec.PublishNotReadyAddresses = false
		// Only the master is selected, so every client of this Service talks to
		// pod-0, never to a replica.
		svc.Spec.Selector = clientSelectorLabels(cr, names)
		svc.Spec.Ports = redisServicePorts()
		return controllerutil.SetControllerReference(cr, svc, r.Scheme)
	}); err != nil {
		return fmt.Errorf("ensure client service %s: %w", names.ClientService, err)
	}

	return nil
}

// ensureStatefulSet creates or updates the StatefulSet of the cluster.
func (r *RedisClusterReconciler) ensureStatefulSet(ctx context.Context, cr *cachev1alpha1.RedisCluster, names resourceNames) (*appsv1.StatefulSet, error) {
	desired, err := desiredStatefulSet(cr, names)
	if err != nil {
		return nil, fmt.Errorf("build desired statefulset: %w", err)
	}

	sts := &appsv1.StatefulSet{
		ObjectMeta: metav1.ObjectMeta{
			Name:      names.StatefulSet,
			Namespace: cr.Namespace,
		},
	}

	if _, err := controllerutil.CreateOrUpdate(ctx, r.Client, sts, func() error {
		sts.Labels = mergeLabels(sts.Labels, clusterLabels(cr))

		if sts.CreationTimestamp.IsZero() {
			// The StatefulSet is created right now, the immutable fields can
			// still be chosen freely.
			sts.Spec.ServiceName = desired.Spec.ServiceName
			sts.Spec.PodManagementPolicy = desired.Spec.PodManagementPolicy
			sts.Spec.Selector = desired.Spec.Selector
			sts.Spec.VolumeClaimTemplates = desired.Spec.VolumeClaimTemplates
		}

		// Replicas and the Pod template are the only fields that may change on
		// an existing StatefulSet.
		sts.Spec.Replicas = desired.Spec.Replicas
		sts.Spec.Template = desired.Spec.Template

		if len(sts.Spec.VolumeClaimTemplates) == 0 {
			// No persistent volume: the data lives in an emptyDir.
			sts.Spec.Template.Spec.Volumes = emptyDirVolumes()
		} else {
			// The claim template already provides the "data" volume.
			sts.Spec.Template.Spec.Volumes = nil
		}

		return controllerutil.SetControllerReference(cr, sts, r.Scheme)
	}); err != nil {
		return nil, fmt.Errorf("ensure statefulset %s: %w", names.StatefulSet, err)
	}

	return sts, nil
}

// headlessServiceDrift describes how the headless Service deviates from the
// expected shape. An empty result means that the Service is fine.
func (r *RedisClusterReconciler) headlessServiceDrift(ctx context.Context, cr *cachev1alpha1.RedisCluster, names resourceNames) (string, error) {
	svc := &corev1.Service{}
	key := types.NamespacedName{Name: names.HeadlessService, Namespace: cr.Namespace}

	if err := r.Get(ctx, key, svc); err != nil {
		if apierrors.IsNotFound(err) {
			return "", nil
		}
		return "", err
	}

	if svc.Spec.Type != corev1.ServiceTypeClusterIP {
		return fmt.Sprintf("type=%s", svc.Spec.Type), nil
	}
	if svc.Spec.ClusterIP != corev1.ClusterIPNone {
		return fmt.Sprintf("clusterIP=%q", svc.Spec.ClusterIP), nil
	}

	return "", nil
}

// probeMaster connects to the master and reads its replication state.
//
// Three strategies are tried in order:
//
//  1. the ClusterIP Service, it is pinned to pod-0
//  2. the DNS name of the master
//  3. the IP of the master Pod, for a routable network
//
// If none of them works -- that is the normal case for an operator that runs
// outside of the cluster, where the cluster DNS names do not resolve -- the
// probe falls back to running the command inside the master Pod through the
// API server.
func (r *RedisClusterReconciler) probeMaster(ctx context.Context, cr *cachev1alpha1.RedisCluster, names resourceNames) (replicationState, string, error) {
	var attempts []string

	// Hard deadline for the whole probe. The controller runs with a single
	// worker, a probe that blocks forever would stop the controller from
	// reconciling anything at all.
	ctx, cancel := context.WithTimeout(ctx, probeDeadline)
	defer cancel()

	for _, addr := range r.probeAddresses(ctx, cr, names) {
		info, err := r.prober().Info(ctx, addr)
		if err != nil {
			attempts = append(attempts, fmt.Sprintf("%s: %v", addr, err))
			continue
		}

		state := parseReplication(info)
		if state.Role != "master" {
			attempts = append(attempts, fmt.Sprintf("%s: reports role %q, expected master", addr, state.Role))
			continue
		}

		return state, addr, nil
	}

	// Fallback: talk to the master through the API server.
	if r.ExecProber != nil {
		info, err := r.ExecProber.Replication(ctx, cr.Namespace, names.MasterPod)
		if err != nil {
			attempts = append(attempts, fmt.Sprintf("exec:%s: %v", names.MasterPod, err))
		} else {
			state := parseReplication(info)
			if state.Role == "master" {
				return state, "exec:" + names.MasterPod, nil
			}
			attempts = append(attempts, fmt.Sprintf("exec:%s: reports role %q, expected master", names.MasterPod, state.Role))
		}
	}

	if len(attempts) == 0 {
		return replicationState{}, "", fmt.Errorf("no address of the master is known")
	}

	return replicationState{}, "", fmt.Errorf("every probe strategy failed: %s", strings.Join(attempts, " | "))
}

// probeAddresses returns the addresses of the master the operator tries to
// reach, the cluster DNS names first and the Pod IP last.
func (r *RedisClusterReconciler) probeAddresses(ctx context.Context, cr *cachev1alpha1.RedisCluster, names resourceNames) []string {
	addresses := []string{
		fmt.Sprintf("%s.%s.svc.cluster.local:%d", names.ClientService, cr.Namespace, cachev1alpha1.RedisPort),
		fmt.Sprintf("%s:%d", names.MasterHost, cachev1alpha1.RedisPort),
	}

	// The Pod IP is not resolvable from the outside of the cluster, but on a
	// routable network it is the fastest way to the master.
	if ip, err := r.masterPodIP(ctx, cr, names); err == nil && ip != "" {
		addresses = append(addresses, fmt.Sprintf("%s:%d", ip, cachev1alpha1.RedisPort))
	}

	return addresses
}

// masterPodIP returns the IP of the Pod that runs as the master.
func (r *RedisClusterReconciler) masterPodIP(ctx context.Context, cr *cachev1alpha1.RedisCluster, names resourceNames) (string, error) {
	pods := &corev1.PodList{}
	if err := r.List(ctx, pods,
		client.InNamespace(cr.Namespace),
		client.MatchingLabels{"statefulset.kubernetes.io/pod-name": names.MasterPod}); err != nil {
		return "", err
	}

	for i := range pods.Items {
		if pods.Items[i].Status.PodIP != "" {
			return pods.Items[i].Status.PodIP, nil
		}
	}

	return "", nil
}

// prober returns the configured Prober or the default TCP based one.
func (r *RedisClusterReconciler) prober() Prober {
	if r.Prober != nil {
		return r.Prober
	}

	timeout := r.ProbeTimeout
	if timeout <= 0 {
		timeout = redisclient.DefaultTimeout
	}

	return tcpProber{timeout: timeout}
}

// event records an event for the RedisCluster, if a recorder is configured.
func (r *RedisClusterReconciler) event(cr *cachev1alpha1.RedisCluster, eventType, reason, message string) {
	if r.Recorder == nil {
		return
	}
	r.Recorder.Event(cr, eventType, reason, message)
}

// setStatus records a condition and writes the status back to the API server.
func (r *RedisClusterReconciler) setStatus(ctx context.Context, cr *cachev1alpha1.RedisCluster, status metav1.ConditionStatus, reason, message string, requeue time.Duration) (ctrl.Result, error) {
	base := cr.DeepCopy()
	setReadyCondition(cr, status, reason, message)
	if err := r.patchStatus(ctx, cr, base); err != nil {
		return ctrl.Result{}, err
	}
	return ctrl.Result{RequeueAfter: requeue}, nil
}

// patchStatus writes the status of the RedisCluster back to the API server.
//
// A merge patch is used instead of an update: it does not conflict with a
// concurrent change of the spec.
func (r *RedisClusterReconciler) patchStatus(ctx context.Context, cr *cachev1alpha1.RedisCluster, base *cachev1alpha1.RedisCluster) error {
	if err := r.Status().Patch(ctx, cr, client.MergeFrom(base)); err != nil {
		if apierrors.IsNotFound(err) {
			return nil
		}
		return fmt.Errorf("patch status: %w", err)
	}
	return nil
}

// setReadyCondition records the condition of the cluster.
//
// meta.SetStatusCondition only moves the LastTransitionTime when the status of
// the condition actually changes.
func setReadyCondition(cr *cachev1alpha1.RedisCluster, status metav1.ConditionStatus, reason, message string) {
	meta.SetStatusCondition(&cr.Status.Conditions, metav1.Condition{
		Type:               cachev1alpha1.ConditionReady,
		Status:             status,
		Reason:             reason,
		Message:            message,
		ObservedGeneration: cr.Generation,
	})
}

// clusterPhase summarises the state of the cluster.
func clusterPhase(cr *cachev1alpha1.RedisCluster, sts *appsv1.StatefulSet, connected int32) cachev1alpha1.RedisClusterPhase {
	if sts.Status.ReadyReplicas < cr.Spec.Replicas {
		return cachev1alpha1.PhasePending
	}
	if connected == cr.Spec.Replicas-1 {
		return cachev1alpha1.PhaseRunning
	}
	return cachev1alpha1.PhaseDegraded
}

// SetupWithManager wires the controller into the manager.
//
// The Owned resources are watched as well, so that somebody who changes the
// StatefulSet or a Service by hand triggers an immediate reconcile that repairs
// the deviation.
func (r *RedisClusterReconciler) SetupWithManager(mgr ctrl.Manager) error {
	return ctrl.NewControllerManagedBy(mgr).
		For(&cachev1alpha1.RedisCluster{}).
		Owns(&appsv1.StatefulSet{}).
		Owns(&corev1.Service{}).
		Complete(r)
}
