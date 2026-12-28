package v1alpha1

import (
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// RepositoryToken declares one repository's credential for one permission, on the repository's host, renewed
// into a Kubernetes Secret in the declaration's namespace (ADR-126 §3): a GitHub App installation token on
// `github`, a deploy token on `gitea`.
//
// +kubebuilder:object:root=true
// +kubebuilder:subresource:status
// +kubebuilder:resource:shortName=rtok
// +kubebuilder:printcolumn:name="Owner",type=string,JSONPath=`.spec.repository.owner`
// +kubebuilder:printcolumn:name="Repo",type=string,JSONPath=`.spec.repository.name`
// +kubebuilder:printcolumn:name="Contents",type=string,JSONPath=`.spec.permissions.contents`
// +kubebuilder:printcolumn:name="Secret",type=string,JSONPath=`.spec.secretName`
// +kubebuilder:printcolumn:name="Ready",type=string,JSONPath=`.status.conditions[?(@.type=="Ready")].status`
type RepositoryToken struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`

	Spec   RepositoryTokenSpec   `json:"spec,omitempty"`
	Status RepositoryTokenStatus `json:"status,omitempty"`
}

// RepositoryTokenSpec declares the target repository, permissions, and destination Secret.
type RepositoryTokenSpec struct {
	// Host is the repository's host, recorded with the repository and never inferred (ADR-126 §1).
	// +kubebuilder:validation:Enum=gitea;github
	Host string `json:"host"`

	// Repository identifies the single repository this token may access, on Host.
	Repository RepositoryRef `json:"repository"`

	// Permissions restricts the GitHub App installation token. Only `contents`
	// (`read` or `write`) is granted; no other permission is requested.
	Permissions RepositoryTokenPermissions `json:"permissions"`

	// SecretName is the Kubernetes Secret in this namespace that receives
	// `token` and `basic` (`base64("x-access-token:" + token)`).
	// +kubebuilder:validation:MinLength=1
	SecretName string `json:"secretName"`

	// Authorizer names the application's authorizer store and pinned model the git proxy checks every request
	// against (ADR-126 §2, ADR-121). The token carries no entitlement of its own.
	Authorizer RepositoryTokenAuthorizer `json:"authorizer"`
}

// RepositoryTokenAuthorizer is where the git proxy asks who may use a repository.
type RepositoryTokenAuthorizer struct {
	// +kubebuilder:validation:MinLength=1
	StoreID string `json:"storeId"`
	// +kubebuilder:validation:MinLength=1
	ModelID string `json:"modelId"`
}

// RepositoryRef identifies a single GitHub repository by owner and name.
type RepositoryRef struct {
	// Owner is the GitHub organization or user owning the repository.
	// +kubebuilder:validation:MinLength=1
	Owner string `json:"owner"`

	// Name is the GitHub repository name (without owner).
	// +kubebuilder:validation:MinLength=1
	Name string `json:"name"`
}

// RepositoryTokenPermissions specifies the granted permissions.
type RepositoryTokenPermissions struct {
	// Contents grants `read` or `write` access to repository contents.
	// +kubebuilder:validation:Enum=read;write
	Contents string `json:"contents"`
}

// RepositoryTokenStatus reports whether the Secret is current and any failure reason.
type RepositoryTokenStatus struct {
	// ObservedGeneration is the metadata.generation last processed.
	// +optional
	ObservedGeneration int64 `json:"observedGeneration,omitempty"`

	// InstallationID is the GitHub App installation ID used for this repository (`github`).
	// +optional
	InstallationID int64 `json:"installationId,omitempty"`

	// DeployKeyID is the Gitea deploy token currently issued for this declaration (`gitea`).
	// +optional
	DeployKeyID int64 `json:"deployKeyId,omitempty"`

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

// RepositoryTokenList is a list of RepositoryToken.
//
// +kubebuilder:object:root=true
type RepositoryTokenList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []RepositoryToken `json:"items"`
}

func init() {
	SchemeBuilder.Register(&RepositoryToken{}, &RepositoryTokenList{})
}
