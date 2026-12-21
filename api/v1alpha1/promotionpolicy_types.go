package v1alpha1

import (
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
)

type PromotionPolicySpec struct {
	// Backup OCIRepository in the policy namespace on the source cluster.
	// +kubebuilder:validation:MinLength=1
	Source string `json:"source"`
	// Unconsumed local OCIRepository tracking the primary tag.
	// +kubebuilder:validation:MinLength=1
	Candidate string `json:"candidate"`
	// Required Kustomizations consuming the backup source.
	// +kubebuilder:validation:MinItems=1
	// +listType=set
	SourceKustomizations []string `json:"sourceKustomizations"`
	// Required Kustomizations consuming the live source, named after this policy.
	// +kubebuilder:validation:MinItems=1
	// +listType=set
	TargetKustomizations []string `json:"targetKustomizations"`
	// +kubebuilder:validation:Enum=Observe;Automatic;Manual
	// +kubebuilder:default=Observe
	Mode string `json:"mode,omitempty"`
	// Manual mode requires this exact candidate digest.
	// +kubebuilder:validation:Pattern="^sha256:[0-9a-f]{64}$"
	ApprovedDigest string `json:"approvedDigest,omitempty"`
	// +kubebuilder:default="30m"
	Soak metav1.Duration `json:"soak"`
	// +kubebuilder:default="5m"
	HealthyFor metav1.Duration `json:"healthyFor"`
	// Maximum time for each of rollout and rollback verification.
	// +kubebuilder:default="15m"
	Timeout metav1.Duration `json:"timeout"`
}

type PromotionPolicyStatus struct {
	Phase           string       `json:"phase,omitempty"`
	Message         string       `json:"message,omitempty"`
	Revision        string       `json:"revision,omitempty"`
	SourceDigest    string       `json:"sourceDigest,omitempty"`
	CandidateDigest string       `json:"candidateDigest,omitempty"`
	CurrentDigest   string       `json:"currentDigest,omitempty"`
	ActivePromotion string       `json:"activePromotion,omitempty"`
	SoakKey         string       `json:"soakKey,omitempty"`
	HealthySince    *metav1.Time `json:"healthySince,omitempty"`
	LastCheck       *metav1.Time `json:"lastCheck,omitempty"`
	// +listType=map
	// +listMapKey=type
	Conditions []metav1.Condition `json:"conditions,omitempty"`
}

// +kubebuilder:object:root=true
// +kubebuilder:subresource:status
// +kubebuilder:resource:shortName=ppol
// +kubebuilder:printcolumn:name="Mode",type=string,JSONPath=".spec.mode"
// +kubebuilder:printcolumn:name="Phase",type=string,JSONPath=".status.phase"
// +kubebuilder:printcolumn:name="Message",type=string,JSONPath=".status.message"
type PromotionPolicy struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`
	Spec              PromotionPolicySpec   `json:"spec"`
	Status            PromotionPolicyStatus `json:"status,omitempty"`
}

// +kubebuilder:object:root=true
type PromotionPolicyList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []PromotionPolicy `json:"items"`
}

// Keep the original Go API names available for clients.
type PolicySpec = PromotionPolicySpec
type PolicyStatus = PromotionPolicyStatus

func init() {
	SchemeBuilder.Register(func(s *runtime.Scheme) error {
		s.AddKnownTypes(SchemeGroupVersion, &PromotionPolicy{}, &PromotionPolicyList{})
		return nil
	})
}
