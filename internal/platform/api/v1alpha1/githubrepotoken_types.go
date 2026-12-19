package v1alpha1

import (
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// GitHubRepoToken declares a repository-scoped GitHub App installation token
// renewed into a Kubernetes Secret in the declaration's namespace.
//
// +kubebuilder:object:root=true
// +kubebuilder:subresource:status
// +kubebuilder:resource:shortName=ghrt
// +kubebuilder:printcolumn:name="Owner",type=string,JSONPath=`.spec.repository.owner`
// +kubebuilder:printcolumn:name="Repo",type=string,JSONPath=`.spec.repository.name`
// +kubebuilder:printcolumn:name="Contents",type=string,JSONPath=`.spec.permissions.contents`
// +kubebuilder:printcolumn:name="Secret",type=string,JSONPath=`.spec.secretName`
// +kubebuilder:printcolumn:name="Ready",type=string,JSONPath=`.status.conditions[?(@.type=="Ready")].status`
type GitHubRepoToken struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`

	Spec   GitHubRepoTokenSpec   `json:"spec,omitempty"`
	Status GitHubRepoTokenStatus `json:"status,omitempty"`
}

// GitHubRepoTokenSpec declares the target repository, permissions, and destination Secret.
type GitHubRepoTokenSpec struct {
	// Repository identifies the single GitHub repository this token may access.
	Repository GitHubRepoRef `json:"repository"`

	// Permissions restricts the GitHub App installation token. Only `contents`
	// (`read` or `write`) is granted; no other permission is requested.
	Permissions GitHubRepoTokenPermissions `json:"permissions"`

	// SecretName is the Kubernetes Secret in this namespace that receives
	// `token` and `basic` (`base64("x-access-token:" + token)`).
	// +kubebuilder:validation:MinLength=1
	SecretName string `json:"secretName"`

	// AgentSelector restricts which Agents may use this token through the git egress proxy.
	// When unset, no Agent is entitled to use this token.
	// +optional
	AgentSelector *metav1.LabelSelector `json:"agentSelector,omitempty"`
}

// GitHubRepoRef identifies a single GitHub repository by owner and name.
type GitHubRepoRef struct {
	// Owner is the GitHub organization or user owning the repository.
	// +kubebuilder:validation:MinLength=1
	Owner string `json:"owner"`

	// Name is the GitHub repository name (without owner).
	// +kubebuilder:validation:MinLength=1
	Name string `json:"name"`
}

// GitHubRepoTokenPermissions specifies the granted permissions.
type GitHubRepoTokenPermissions struct {
	// Contents grants `read` or `write` access to repository contents.
	// +kubebuilder:validation:Enum=read;write
	Contents string `json:"contents"`
}

// GitHubRepoTokenStatus reports whether the Secret is current and any failure reason.
type GitHubRepoTokenStatus struct {
	// ObservedGeneration is the metadata.generation last processed.
	// +optional
	ObservedGeneration int64 `json:"observedGeneration,omitempty"`

	// InstallationID is the GitHub App installation ID used for this repository.
	// +optional
	InstallationID int64 `json:"installationId,omitempty"`

	// ExpiresAt is when the currently issued installation token expires.
	// +optional
	ExpiresAt *metav1.Time `json:"expiresAt,omitempty"`

	// LastRenewedAt is when the Secret was last written or renewed.
	// +optional
	LastRenewedAt *metav1.Time `json:"lastRenewedAt,omitempty"`

	// Conditions holds the Ready condition (`True` when the Secret is current,
	// `False` with Reason and Message when unavailable).
	// +optional
	// +listType=map
	// +listMapKey=type
	Conditions []metav1.Condition `json:"conditions,omitempty"`
}

// GitHubRepoTokenList is a list of GitHubRepoToken.
//
// +kubebuilder:object:root=true
type GitHubRepoTokenList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []GitHubRepoToken `json:"items"`
}

func init() {
	SchemeBuilder.Register(&GitHubRepoToken{}, &GitHubRepoTokenList{})
}
