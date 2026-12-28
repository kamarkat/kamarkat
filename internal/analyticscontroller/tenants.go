package analyticscontroller

import (
	"context"
	"encoding/json"
	"fmt"
	"github.com/kamarkat/kamarkat/internal/platform/artefacttrust"
	"sort"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/dynamic"

	"github.com/kamarkat/kamarkat/internal/platform/analytics"
)

// TenantAnalyticsGVR is the spoke's per-application analytics resource,
// composed from the hub's AppAnalytics (ADR-123 §1).
var TenantAnalyticsGVR = schema.GroupVersionResource{Group: "nutgraf.in", Version: "v1alpha1", Resource: "tenantanalytics"}

// TenantAnalyticsSpec is what the hub sends for one declaring application.
type TenantAnalyticsSpec struct {
	TenantID    string                `json:"tenantId"`
	AppID       string                `json:"appId"`
	ClusterName string                `json:"clusterName"`
	Namespace   string                `json:"namespace"`
	Database    string                `json:"database"`
	Roles       TenantAnalyticsRoles  `json:"roles"`
	Declaration analytics.Declaration `json:"declaration"`
	// ServiceAccounts maps each declared workload to its ServiceAccount.
	ServiceAccounts map[string]string `json:"serviceAccounts"`
}

// TenantAnalyticsRoles are the role names universal-tenant derived.
type TenantAnalyticsRoles struct {
	Owner  string `json:"owner"`
	Ingest string `json:"ingest"`
	DBT    string `json:"dbt"`
	Cube   string `json:"cube"`
}

// Tenant is one declaring application, checked.
type Tenant struct {
	Spec  TenantAnalyticsSpec
	Names analytics.Names
}

// Builders are the application's declared builder identities.
func (t Tenant) Builders() map[string]bool {
	out := map[string]bool{}
	for _, b := range t.Spec.Declaration.Builders {
		out[artefacttrust.BuilderWorkloadIDScheme+t.Spec.Namespace+"/"+t.Spec.ServiceAccounts[b.Workload]] = true
	}
	return out
}

// Check refuses a spec whose names disagree with the platform's derivation,
// or whose declaration is incomplete: universal-tenant derives names in Helm,
// and this is where a drift between the two would surface.
func (s TenantAnalyticsSpec) Check(cluster string) (analytics.Names, error) {
	n, err := analytics.NewNames(s.TenantID, s.AppID)
	if err != nil {
		return analytics.Names{}, err
	}
	want := map[string][2]string{
		"database":     {s.Database, n.Database()},
		"roles.owner":  {s.Roles.Owner, n.RawOwnerRole()},
		"roles.ingest": {s.Roles.Ingest, n.IngestRole()},
		"roles.dbt":    {s.Roles.DBT, n.DBTRole()},
		"roles.cube":   {s.Roles.Cube, n.CubeRole()},
	}
	keys := make([]string, 0, len(want))
	for k := range want {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		if want[k][0] != want[k][1] {
			return analytics.Names{}, fmt.Errorf("%s is %q; the platform derives %q", k, want[k][0], want[k][1])
		}
	}
	if s.ClusterName != cluster {
		return analytics.Names{}, fmt.Errorf("clusterName is %q; this cluster is %q", s.ClusterName, cluster)
	}
	workloads := map[string]bool{}
	for w, sa := range s.ServiceAccounts {
		if sa == "" {
			return analytics.Names{}, fmt.Errorf("serviceAccounts.%s is empty", w)
		}
		workloads[w] = true
	}
	if err := s.Declaration.Validate(workloads); err != nil {
		return analytics.Names{}, err
	}
	return n, nil
}

// ListTenants reads every TenantAnalytics. A spec that fails Check is returned
// in refused, keyed by application, so it is reported rather than served.
func ListTenants(ctx context.Context, dyn dynamic.Interface, cluster string) (map[string]Tenant, map[string]error, error) {
	list, err := dyn.Resource(TenantAnalyticsGVR).List(ctx, metav1.ListOptions{})
	if err != nil {
		return nil, nil, err
	}
	ok, refused := map[string]Tenant{}, map[string]error{}
	for _, item := range list.Items {
		if item.GetDeletionTimestamp() != nil {
			continue
		}
		b, err := json.Marshal(item.Object["spec"])
		if err != nil {
			refused[item.GetName()] = err
			continue
		}
		var spec TenantAnalyticsSpec
		if err := json.Unmarshal(b, &spec); err != nil {
			refused[item.GetName()] = err
			continue
		}
		n, err := spec.Check(cluster)
		if err != nil {
			refused[spec.AppID] = err
			continue
		}
		ok[spec.AppID] = Tenant{Spec: spec, Names: n}
	}
	return ok, refused, nil
}
