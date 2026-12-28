package analytics

import (
	"context"
	"github.com/kamarkat/kamarkat/internal/platform/artefacttrust"

	authenticationv1 "k8s.io/api/authentication/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
)

// KubeReviewer authenticates tokens with the Kubernetes TokenReview API.
type KubeReviewer struct {
	Client kubernetes.Interface
}

// Review returns the token's username, or artefacttrust.ErrUnauthenticated.
func (k KubeReviewer) Review(ctx context.Context, token, audience string) (string, error) {
	tr, err := k.Client.AuthenticationV1().TokenReviews().Create(ctx, &authenticationv1.TokenReview{
		Spec: authenticationv1.TokenReviewSpec{Token: token, Audiences: []string{audience}},
	}, metav1.CreateOptions{})
	if err != nil {
		return "", err
	}
	if !tr.Status.Authenticated {
		return "", artefacttrust.ErrUnauthenticated
	}
	return tr.Status.User.Username, nil
}
