package analytics

import (
	"context"
	"encoding/json"
	"slices"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/dynamic"
)

// ModelSetGVR is AnalyticsModelSet's resource.
var ModelSetGVR = schema.GroupVersionResource{Group: ModelSetGroup, Version: ModelSetVersion, Resource: ModelSetResource}

// ModelSetLoop drives the reconciler over the AnalyticsModelSets of one
// application's namespace: finalizers, the Building phase, status, and when
// each is next due. `kakt emu` and analytics-controller run the same loop.
type ModelSetLoop struct {
	Dyn  dynamic.Interface
	seen map[string]modelSetSeen
}

type modelSetSeen struct {
	generation int64
	next       time.Time
}

// Sync reconciles every model set in namespace that is due, and reports how
// many model sets the namespace holds.
func (l *ModelSetLoop) Sync(ctx context.Context, namespace string, app App, rec *Reconciler) int {
	if l.seen == nil {
		l.seen = map[string]modelSetSeen{}
	}
	api := l.Dyn.Resource(ModelSetGVR).Namespace(namespace)
	list, err := api.List(ctx, metav1.ListOptions{})
	if err != nil {
		return 0
	}
	for i := range list.Items {
		obj := &list.Items[i]
		uid := string(obj.GetUID())
		var spec ModelSetSpec
		var st ModelSetStatus
		if err := fromUnstructured(obj.Object["spec"], &spec); err != nil {
			continue
		}
		_ = fromUnstructured(obj.Object["status"], &st)

		if obj.GetDeletionTimestamp() != nil {
			if !slices.Contains(obj.GetFinalizers(), ModelSetFinalizer) {
				continue
			}
			if err := rec.Finalize(ctx, app, spec); err != nil {
				continue
			}
			obj.SetFinalizers(slices.DeleteFunc(obj.GetFinalizers(), func(f string) bool { return f == ModelSetFinalizer }))
			_, _ = api.Update(ctx, obj, metav1.UpdateOptions{})
			delete(l.seen, uid)
			continue
		}
		if !slices.Contains(obj.GetFinalizers(), ModelSetFinalizer) {
			obj.SetFinalizers(append(obj.GetFinalizers(), ModelSetFinalizer))
			_, _ = api.Update(ctx, obj, metav1.UpdateOptions{})
			continue
		}
		seen, known := l.seen[uid]
		due := !known || seen.generation != obj.GetGeneration() || spec.BuildRequest != st.ObservedBuildRequest || !time.Now().Before(seen.next)
		if !due {
			continue
		}
		if st.BuildID == "" && st.Phase != PhaseFailed {
			st.Phase = PhaseBuilding
			obj.Object["status"] = toUnstructured(st)
			if updated, err := api.UpdateStatus(ctx, obj, metav1.UpdateOptions{}); err == nil {
				obj = updated
			}
		}
		newSt, after := rec.Reconcile(ctx, app, obj.GetGeneration(), spec, st)
		obj.Object["status"] = toUnstructured(newSt)
		if _, err := api.UpdateStatus(ctx, obj, metav1.UpdateOptions{}); err != nil {
			// A conflicting edit is reconciled again on the next pass.
			delete(l.seen, uid)
			continue
		}
		next := time.Now().Add(after)
		if after <= 0 {
			// A failure that only a spec change can fix.
			next = time.Now().Add(100 * 365 * 24 * time.Hour)
		}
		l.seen[uid] = modelSetSeen{generation: obj.GetGeneration(), next: next}
	}
	return len(list.Items)
}

func fromUnstructured(v any, out any) error {
	if v == nil {
		return nil
	}
	b, err := json.Marshal(v)
	if err != nil {
		return err
	}
	return json.Unmarshal(b, out)
}

func toUnstructured(v any) map[string]any {
	b, _ := json.Marshal(v)
	var m map[string]any
	_ = json.Unmarshal(b, &m)
	return m
}
