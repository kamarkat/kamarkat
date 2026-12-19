package v1alpha1

import (
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
)

// DeepCopyInto copies the receiver into out.
func (in *GitHubRepoToken) DeepCopyInto(out *GitHubRepoToken) {
	*out = *in
	out.TypeMeta = in.TypeMeta
	in.ObjectMeta.DeepCopyInto(&out.ObjectMeta)
	out.Spec = in.Spec
	in.Status.DeepCopyInto(&out.Status)
}

// DeepCopy creates a new GitHubRepoToken copy.
func (in *GitHubRepoToken) DeepCopy() *GitHubRepoToken {
	if in == nil {
		return nil
	}
	out := new(GitHubRepoToken)
	in.DeepCopyInto(out)
	return out
}

// DeepCopyObject implements runtime.Object.
func (in *GitHubRepoToken) DeepCopyObject() runtime.Object {
	if c := in.DeepCopy(); c != nil {
		return c
	}
	return nil
}

// DeepCopyInto copies GitHubRepoTokenSpec into out.
func (in *GitHubRepoTokenSpec) DeepCopyInto(out *GitHubRepoTokenSpec) {
	*out = *in
	if in.AgentSelector != nil {
		in, out := &in.AgentSelector, &out.AgentSelector
		*out = (*in).DeepCopy()
	}
}

// DeepCopy creates a new GitHubRepoTokenSpec copy.
func (in *GitHubRepoTokenSpec) DeepCopy() *GitHubRepoTokenSpec {
	if in == nil {
		return nil
	}
	out := new(GitHubRepoTokenSpec)
	in.DeepCopyInto(out)
	return out
}

// DeepCopyInto copies GitHubRepoTokenStatus into out.
func (in *GitHubRepoTokenStatus) DeepCopyInto(out *GitHubRepoTokenStatus) {
	*out = *in
	if in.ExpiresAt != nil {
		in, out := &in.ExpiresAt, &out.ExpiresAt
		*out = (*in).DeepCopy()
	}
	if in.LastRenewedAt != nil {
		in, out := &in.LastRenewedAt, &out.LastRenewedAt
		*out = (*in).DeepCopy()
	}
	if in.Conditions != nil {
		in, out := &in.Conditions, &out.Conditions
		*out = make([]metav1.Condition, len(*in))
		for i := range *in {
			(*in)[i].DeepCopyInto(&(*out)[i])
		}
	}
}

// DeepCopy creates a new GitHubRepoTokenStatus copy.
func (in *GitHubRepoTokenStatus) DeepCopy() *GitHubRepoTokenStatus {
	if in == nil {
		return nil
	}
	out := new(GitHubRepoTokenStatus)
	in.DeepCopyInto(out)
	return out
}

// DeepCopyInto copies GitHubRepoTokenList into out.
func (in *GitHubRepoTokenList) DeepCopyInto(out *GitHubRepoTokenList) {
	*out = *in
	out.TypeMeta = in.TypeMeta
	in.ListMeta.DeepCopyInto(&out.ListMeta)
	if in.Items != nil {
		in, out := &in.Items, &out.Items
		*out = make([]GitHubRepoToken, len(*in))
		for i := range *in {
			(*in)[i].DeepCopyInto(&(*out)[i])
		}
	}
}

// DeepCopy creates a new GitHubRepoTokenList copy.
func (in *GitHubRepoTokenList) DeepCopy() *GitHubRepoTokenList {
	if in == nil {
		return nil
	}
	out := new(GitHubRepoTokenList)
	in.DeepCopyInto(out)
	return out
}

// DeepCopyObject implements runtime.Object.
func (in *GitHubRepoTokenList) DeepCopyObject() runtime.Object {
	if c := in.DeepCopy(); c != nil {
		return c
	}
	return nil
}
