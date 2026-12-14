package v1alpha1

import (
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
)

// PromotionSpec records the approved pair of artifacts and rollback point.
// +kubebuilder:validation:XValidation:rule="self == oldSelf",message="Promotion specifications are immutable"
type PromotionSpec struct {
	Target               string          `json:"target"`
	TargetUID            types.UID       `json:"targetUID"`
	PolicyGeneration     int64           `json:"policyGeneration"`
	Revision             string          `json:"revision"`
	SourceDigest         string          `json:"sourceDigest"`
	Digest               string          `json:"digest"`
	PreviousDigest       string          `json:"previousDigest"`
	HealthyFor           metav1.Duration `json:"healthyFor"`
	Timeout              metav1.Duration `json:"timeout"`
	TargetKustomizations []string        `json:"targetKustomizations"`
}

type PromotionStatus struct {
	Phase        string       `json:"phase,omitempty"`
	Message      string       `json:"message,omitempty"`
	StartedAt    *metav1.Time `json:"startedAt,omitempty"`
	HealthySince *metav1.Time `json:"healthySince,omitempty"`
	LastCheck    *metav1.Time `json:"lastCheck,omitempty"`
}

// +kubebuilder:object:root=true
// +kubebuilder:subresource:status
// +kubebuilder:resource:shortName=promos
// +kubebuilder:printcolumn:name="Target",type=string,JSONPath=".spec.target"
// +kubebuilder:printcolumn:name="Phase",type=string,JSONPath=".status.phase"
// +kubebuilder:printcolumn:name="Revision",type=string,JSONPath=".spec.revision"
// +kubebuilder:printcolumn:name="Age",type=date,JSONPath=".metadata.creationTimestamp"
type Promotion struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`
	Spec              PromotionSpec   `json:"spec"`
	Status            PromotionStatus `json:"status,omitempty"`
}

// +kubebuilder:object:root=true
type PromotionList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []Promotion `json:"items"`
}

func init() {
	SchemeBuilder.Register(func(s *runtime.Scheme) error {
		s.AddKnownTypes(SchemeGroupVersion, &Promotion{}, &PromotionList{})
		return nil
	})
}
