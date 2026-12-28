package v1alpha1

import (
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
)

// DeepCopyInto copies the receiver into out.
func (in *RepositoryToken) DeepCopyInto(out *RepositoryToken) {
	*out = *in
	out.TypeMeta = in.TypeMeta
	in.ObjectMeta.DeepCopyInto(&out.ObjectMeta)
	out.Spec = in.Spec
	in.Status.DeepCopyInto(&out.Status)
}

// DeepCopy creates a new RepositoryToken copy.
func (in *RepositoryToken) DeepCopy() *RepositoryToken {
	if in == nil {
		return nil
	}
	out := new(RepositoryToken)
	in.DeepCopyInto(out)
	return out
}

// DeepCopyObject implements runtime.Object.
func (in *RepositoryToken) DeepCopyObject() runtime.Object {
	if c := in.DeepCopy(); c != nil {
		return c
	}
	return nil
}

// DeepCopyInto copies RepositoryTokenSpec into out.
func (in *RepositoryTokenSpec) DeepCopyInto(out *RepositoryTokenSpec) {
	*out = *in
}

// DeepCopy creates a new RepositoryTokenSpec copy.
func (in *RepositoryTokenSpec) DeepCopy() *RepositoryTokenSpec {
	if in == nil {
		return nil
	}
	out := new(RepositoryTokenSpec)
	in.DeepCopyInto(out)
	return out
}

// DeepCopyInto copies RepositoryTokenStatus into out.
func (in *RepositoryTokenStatus) DeepCopyInto(out *RepositoryTokenStatus) {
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

// DeepCopy creates a new RepositoryTokenStatus copy.
func (in *RepositoryTokenStatus) DeepCopy() *RepositoryTokenStatus {
	if in == nil {
		return nil
	}
	out := new(RepositoryTokenStatus)
	in.DeepCopyInto(out)
	return out
}

// DeepCopyInto copies RepositoryTokenList into out.
func (in *RepositoryTokenList) DeepCopyInto(out *RepositoryTokenList) {
	*out = *in
	out.TypeMeta = in.TypeMeta
	in.ListMeta.DeepCopyInto(&out.ListMeta)
	if in.Items != nil {
		in, out := &in.Items, &out.Items
		*out = make([]RepositoryToken, len(*in))
		for i := range *in {
			(*in)[i].DeepCopyInto(&(*out)[i])
		}
	}
}

// DeepCopy creates a new RepositoryTokenList copy.
func (in *RepositoryTokenList) DeepCopy() *RepositoryTokenList {
	if in == nil {
		return nil
	}
	out := new(RepositoryTokenList)
	in.DeepCopyInto(out)
	return out
}

// DeepCopyObject implements runtime.Object.
func (in *RepositoryTokenList) DeepCopyObject() runtime.Object {
	if c := in.DeepCopy(); c != nil {
		return c
	}
	return nil
}
