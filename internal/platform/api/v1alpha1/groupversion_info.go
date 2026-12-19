package v1alpha1

import (
	"embed"
	"io/fs"

	"k8s.io/apimachinery/pkg/runtime/schema"
	"sigs.k8s.io/controller-runtime/pkg/scheme"
)

var (
	// GroupVersion is group version used to register platform CRDs.
	GroupVersion = schema.GroupVersion{Group: "compute.nutgraf.in", Version: "v1alpha1"}

	// SchemeBuilder is used to add go types to the GroupVersionKind scheme.
	SchemeBuilder = &scheme.Builder{GroupVersion: GroupVersion}

	// AddToScheme adds the types in this group-version to the given scheme.
	AddToScheme = SchemeBuilder.AddToScheme
)

//go:embed crds/*.yaml
var crdFS embed.FS

// CRDManifests returns the embedded CRD YAML manifests for platform CRDs.
func CRDManifests() (map[string][]byte, error) {
	out := map[string][]byte{}
	err := fs.WalkDir(crdFS, "crds", func(path string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		b, err := crdFS.ReadFile(path)
		if err != nil {
			return err
		}
		out[d.Name()] = b
		return nil
	})
	return out, err
}
