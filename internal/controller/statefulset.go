package controller

import (
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	cachev1alpha1 "github.com/example/redis-operator/api/v1alpha1"
)

// desiredStatefulSet builds the complete desired state of the StatefulSet.
//
// The result is the source of truth of the reconcile loop. The mutate function
// of controllerutil.CreateOrUpdate only copies the fields it is allowed to
// touch (replicas and the Pod template); the immutable fields are only set
// while the StatefulSet is created.
func desiredStatefulSet(cr *cachev1alpha1.RedisCluster, names resourceNames) (*appsv1.StatefulSet, error) {
	replicas := cr.Spec.Replicas

	claims, err := volumeClaimTemplates(cr)
	if err != nil {
		return nil, err
	}

	volumes := emptyDirVolumes()
	if len(claims) > 0 {
		// The PersistentVolumeClaim template already provides the "data" volume.
		// A second volume with the same name would be rejected by the API server.
		volumes = nil
	}

	templateLabels := mergeLabels(clusterLabels(cr), selectorLabels(cr))

	return &appsv1.StatefulSet{
		ObjectMeta: metav1.ObjectMeta{
			Name:      names.StatefulSet,
			Namespace: cr.Namespace,
			Labels:    clusterLabels(cr),
		},
		Spec: appsv1.StatefulSetSpec{
			Replicas: &replicas,
			// The headless Service gives every Pod a stable DNS name.
			ServiceName: names.HeadlessService,
			// Parallel: all Pods are created at once. The replicas wait for the
			// master inside their entrypoint script, so there is no need to
			// serialise the rollout.
			PodManagementPolicy: appsv1.ParallelPodManagement,
			Selector: &metav1.LabelSelector{
				MatchLabels: selectorLabels(cr),
			},
			Template: corev1.PodTemplateSpec{
				ObjectMeta: metav1.ObjectMeta{
					Labels: templateLabels,
				},
				Spec: corev1.PodSpec{
					// The subdomain makes "<pod>.<headless-service>" resolvable.
					Subdomain:                     names.HeadlessService,
					SecurityContext:               podSecurityContext(),
					TerminationGracePeriodSeconds: ptr(int64(30)),
					Containers:                    []corev1.Container{redisContainer(cr, names)},
					Volumes:                       volumes,
				},
			},
			VolumeClaimTemplates: claims,
		},
	}, nil
}
