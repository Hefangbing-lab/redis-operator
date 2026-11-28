package v1alpha1

import (
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

const (
	// RedisPort is the TCP port every Redis instance listens on.
	RedisPort int32 = 6379

	// MaxNameLength is the longest name a RedisCluster may have.
	//
	// The operator derives a headless Service named "<name>-headless", which has
	// to fit into a DNS-1123 label (63 characters). "-headless" is 9 characters
	// long, hence 63-9 = 54.
	MaxNameLength = 54

	// DefaultRedisImage is the image used when the spec does not name one.
	//
	// The alpine variant is used on purpose: it is small and it ships both
	// redis-server and redis-cli, which the entrypoint script needs.
	DefaultRedisImage = "redis:7-alpine"
)

// RedisClusterPhase describes where the cluster is in its lifecycle.
// +kubebuilder:validation:Enum=Pending;Running;Degraded;Unknown
type RedisClusterPhase string

const (
	// PhasePending means the StatefulSet has not rolled out all Pods yet.
	PhasePending RedisClusterPhase = "Pending"
	// PhaseRunning means every Pod is ready and every replica has joined the master.
	PhaseRunning RedisClusterPhase = "Running"
	// PhaseDegraded means the Pods exist but the replicas did not (yet) join the master.
	PhaseDegraded RedisClusterPhase = "Degraded"
	// PhaseUnknown means the operator could not determine the state of the cluster.
	PhaseUnknown RedisClusterPhase = "Unknown"
)

// Condition types used in RedisClusterStatus.Conditions.
const (
	// ConditionReady summarises the health of the whole cluster.
	ConditionReady = "Ready"
)

// RedisClusterSpec defines the desired state of a Redis cluster.
//
// The cluster always consists of one master and (replicas-1) replicas:
//
//    pod-0     -> master
//    pod-1..N  -> replicas of pod-0
type RedisClusterSpec struct {
	// Replicas is the total number of Redis instances in the cluster: one master
	// (pod-0) plus replicas-1 replicas (pod-1 .. pod-N).
	//
	// +kubebuilder:validation:Required
	// +kubebuilder:validation:Minimum=1
	// +kubebuilder:validation:Maximum=15
	Replicas int32 `json:"replicas"`

	// Image is the Redis container image used by every Pod of the cluster.
	//
	// +optional
	// +kubebuilder:default="redis:7-alpine"
	Image string `json:"image,omitempty"`

	// ImagePullPolicy is the image pull policy for the Redis container.
	//
	// +optional
	// +kubebuilder:default="IfNotPresent"
	ImagePullPolicy corev1.PullPolicy `json:"imagePullPolicy,omitempty"`

	// Resources are the compute resources of the Redis container.
	//
	// +optional
	Resources corev1.ResourceRequirements `json:"resources,omitempty"`

	// Storage configures a PersistentVolumeClaim for the Redis data directory.
	//
	// When it is nil the operator uses an emptyDir, which means the data is lost
	// whenever a Pod is recreated. Enabling storage on an existing cluster requires
	// deleting the StatefulSet, because volumeClaimTemplates are immutable.
	//
	// +optional
	Storage *StorageSpec `json:"storage,omitempty"`
}

// StorageSpec describes the persistent volume backing the Redis data directory.
type StorageSpec struct {
	// Size is the requested size of the PersistentVolumeClaim.
	//
	// +kubebuilder:validation:Required
	// +kubebuilder:default="1Gi"
	Size string `json:"size"`
}

// RedisClusterStatus defines the observed state of a Redis cluster.
type RedisClusterStatus struct {
	// ObservedGeneration is the generation of the spec this status was computed from.
	//
	// +optional
	ObservedGeneration int64 `json:"observedGeneration,omitempty"`

	// Phase is a one word summary of the cluster state.
	//
	// +optional
	Phase RedisClusterPhase `json:"phase,omitempty"`

	// MasterPod is the name of the Pod that always runs as the master.
	//
	// +optional
	MasterPod string `json:"masterPod,omitempty"`

	// StsReadyReplicas is the number of ready Pods as reported by the StatefulSet
	// controller. It is purely informational: it says nothing about whether the
	// replicas actually joined the master.
	//
	// +optional
	StsReadyReplicas int32 `json:"stsReadyReplicas,omitempty"`

	// ConnectedReplicas is the number of replicas that reported themselves as
	// connected to the master. It is read from "INFO replication" of the master,
	// never from the StatefulSet status.
	//
	// +optional
	ConnectedReplicas int32 `json:"connectedReplicas,omitempty"`

	// LastProbeTime is the time of the last successful or failed probe of the master.
	//
	// +optional
	LastProbeTime *metav1.Time `json:"lastProbeTime,omitempty"`

	// Conditions holds the observations of the cluster state.
	//
	// +optional
	// +patchMergeKey=type
	// +patchStrategy=merge
	// +listType=map
	// +listMapKey=type
	Conditions []metav1.Condition `json:"conditions,omitempty"`
}

// +kubebuilder:object:root=true
// +kubebuilder:subresource:status
// +kubebuilder:resource:shortName=rdb
// +kubebuilder:printcolumn:name="Replicas",type=integer,JSONPath=".spec.replicas",description="Total number of Redis instances"
// +kubebuilder:printcolumn:name="Connected",type=integer,JSONPath=".status.connectedReplicas",description="Replicas connected to the master"
// +kubebuilder:printcolumn:name="Phase",type=string,JSONPath=".status.phase",description="Cluster phase"
// +kubebuilder:printcolumn:name="Age",type=date,JSONPath=".metadata.creationTimestamp"
// +kubebuilder:validation:XValidation:rule="size(self.metadata.name) <= 54",message="metadata.name must be at most 54 characters, the derived '-headless' Service needs 9 more"

// RedisCluster is a simplified Redis cluster: one master plus a number of replicas.
type RedisCluster struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`

	Spec   RedisClusterSpec   `json:"spec,omitempty"`
	Status RedisClusterStatus `json:"status,omitempty"`
}

// +kubebuilder:object:root=true

// RedisClusterList contains a list of RedisCluster.
type RedisClusterList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []RedisCluster `json:"items"`
}

func init() {
	SchemeBuilder.Register(&RedisCluster{}, &RedisClusterList{})
}
