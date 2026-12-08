package bootstrap

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"testing"

	"github.com/google/cel-go/cel"
	"gopkg.in/yaml.v3"
)

func renderUniversalTenant(t *testing.T, extraValues map[string]any) ([]map[string]any, string, error) {
	t.Helper()
	root := filepath.Join("..", "..", "..")
	chart := filepath.Join(root, "manifests", "tenants", "charts", "universal-tenant")
	valFile := filepath.Join(t.TempDir(), "values.yaml")
	raw, err := yaml.Marshal(extraValues)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(valFile, raw, 0o600); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command("helm", "template", "test-release", chart,
		"-f", valFile,
		"--set", "tenantId=acme",
		"--set", "appId=shop",
		"--set", "clusterName=spoke-01",
		"--set", "hubDomain=box.example.test",
		"--set", "oidcIssuer=https://id.example.test",
	)
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	err = cmd.Run()
	if err != nil {
		return nil, stderr.String(), err
	}
	var docs []map[string]any
	dec := yaml.NewDecoder(&stdout)
	for {
		var doc map[string]any
		dErr := dec.Decode(&doc)
		if dErr == io.EOF {
			break
		}
		if dErr != nil {
			t.Fatalf("decoding rendered YAML: %v", dErr)
		}
		if len(doc) > 0 {
			docs = append(docs, doc)
		}
	}
	return docs, stderr.String(), nil
}

func TestChartRenderZeroOneTwoDatabasesAndRejectOldFields(t *testing.T) {
	if _, err := exec.LookPath("helm"); err != nil {
		t.Skip("helm binary not found")
	}

	// 1. Zero databases: renders AINativeSaaS without databases, 0 AppDatabases.
	docs0, stderr0, err := renderUniversalTenant(t, map[string]any{
		"deployXR":  true,
		"databases": []any{},
	})
	if err != nil {
		t.Fatalf("0 databases render failed: %v (%s)", err, stderr0)
	}
	var appDBs0 int
	for _, d := range docs0 {
		if d["kind"] == "AppDatabase" {
			appDBs0++
		}
		if d["kind"] == "AINativeSaaS" {
			spec := d["spec"].(map[string]any)
			if _, ok := spec["database"]; ok {
				t.Fatal("AINativeSaaS must not emit removed spec.database")
			}
			if _, ok := spec["pooler"]; ok {
				t.Fatal("AINativeSaaS must not emit removed spec.pooler")
			}
			if _, ok := spec["dbRoleName"]; ok {
				t.Fatal("AINativeSaaS must not emit removed spec.dbRoleName")
			}
			if _, ok := spec["dbOwnerRoleName"]; ok {
				t.Fatal("AINativeSaaS must not emit removed spec.dbOwnerRoleName")
			}
			if _, ok := spec["databases"]; ok {
				t.Fatal("0 databases should omit spec.databases on AINativeSaaS")
			}
		}
	}
	if appDBs0 != 0 {
		t.Fatalf("0 databases rendered %d AppDatabase objects; want 0", appDBs0)
	}

	// 2. One database: renders 1 AppDatabase with all derived fields and NO pooler default.
	docs1, stderr1, err := renderUniversalTenant(t, map[string]any{
		"deployXR": true,
		"databases": []map[string]any{
			{"key": "main"},
		},
	})
	if err != nil {
		t.Fatalf("1 database render failed: %v (%s)", err, stderr1)
	}
	var appDBs1 []map[string]any
	for _, d := range docs1 {
		if d["kind"] == "AppDatabase" {
			appDBs1 = append(appDBs1, d)
		}
	}
	if len(appDBs1) != 1 {
		t.Fatalf("1 database rendered %d AppDatabase objects; want 1", len(appDBs1))
	}
	s1 := appDBs1[0]["spec"].(map[string]any)
	want1 := map[string]string{
		"tenantId":              "acme",
		"appId":                 "shop",
		"scopeId":               "acme-shop",
		"clusterName":           "spoke-01",
		"dbKey":                 "main",
		"databaseName":          "acme-shop-main-db",
		"dbRoleName":            "tenant_acme_shop_main_user",
		"poolerName":            "acme-shop-main-pooler",
		"credentialsSecretName": "tenant-shop-main-db-credentials",
		"passwordKey":           "main-db-password",
	}
	for k, want := range want1 {
		if s1[k] != want {
			t.Errorf("1-db AppDatabase spec.%s = %v; want %q", k, s1[k], want)
		}
	}
	if _, hasPoolerSecret := s1["poolerSecretName"]; hasPoolerSecret {
		t.Fatal("AppDatabase must not emit removed spec.poolerSecretName")
	}
	if _, hasPooler := s1["pooler"]; hasPooler {
		t.Fatal("chart must not set default pooler.maxConnections (single default belongs in hub XRD)")
	}

	// 3. Two databases: [main, authz(maxConnections=10)].
	docs2, stderr2, err := renderUniversalTenant(t, map[string]any{
		"deployXR": true,
		"databases": []map[string]any{
			{"key": "main"},
			{"key": "authz", "pooler": map[string]any{"maxConnections": 10}},
		},
	})
	if err != nil {
		t.Fatalf("2 databases render failed: %v (%s)", err, stderr2)
	}
	byKey := map[string]map[string]any{}
	for _, d := range docs2 {
		if d["kind"] == "AppDatabase" {
			sp := d["spec"].(map[string]any)
			byKey[sp["dbKey"].(string)] = sp
		}
	}
	if len(byKey) != 2 || byKey["main"] == nil || byKey["authz"] == nil {
		t.Fatalf("2 databases rendered %v; want main and authz", byKey)
	}
	if byKey["authz"]["databaseName"] != "acme-shop-authz-db" ||
		byKey["authz"]["dbRoleName"] != "tenant_acme_shop_authz_user" ||
		byKey["authz"]["poolerName"] != "acme-shop-authz-pooler" ||
		byKey["authz"]["credentialsSecretName"] != "tenant-shop-authz-db-credentials" ||
		byKey["authz"]["passwordKey"] != "authz-db-password" {
		t.Fatalf("unexpected authz derived names: %v", byKey["authz"])
	}
	poolerAuthz, _ := byKey["authz"]["pooler"].(map[string]any)
	if poolerAuthz["maxConnections"] != 10 {
		t.Fatalf("authz pooler.maxConnections = %v; want 10", poolerAuthz["maxConnections"])
	}

	// 4. Shared data grant + network policy for reader in workload path.
	docsSD, stderrSD, err := renderUniversalTenant(t, map[string]any{
		"deployXR":  false,
		"databases": []any{},
		"sharedData": []map[string]any{{
			"name":        "user-directory",
			"owner":       "waypoint",
			"databaseKey": "main",
			"readers":     []map[string]any{{"app": "oranger", "databaseKey": "main"}},
		}},
	})
	if err != nil {
		t.Fatalf("sharedData render failed: %v (%s)", err, stderrSD)
	}
	var sawGrant, sawCNP bool
	for _, d := range docsSD {
		if d["kind"] == "Grant" {
			sawGrant = true
			fp := d["spec"].(map[string]any)["forProvider"].(map[string]any)
			if fp["database"] != "acme-waypoint-main-db" || fp["role"] != "tenant_acme_oranger_main_user" {
				t.Fatalf("unexpected sharedData Grant forProvider: %v", fp)
			}
		}
		if d["kind"] == "CiliumNetworkPolicy" && d["metadata"].(map[string]any)["name"] == "shared-data-user-directory-waypoint-main" {
			sawCNP = true
		}
	}
	if !sawGrant || !sawCNP {
		t.Fatalf("sharedData expected Grant (%v) and CiliumNetworkPolicy (%v)", sawGrant, sawCNP)
	}

	// 5. Hard failures for removed fields, duplicate keys, invalid capacity, budget overflow.
	badCases := []struct {
		name     string
		values   map[string]any
		wantText string
	}{
		{"old database field", map[string]any{"database": map[string]any{"enabled": false}}, "databases[]"},
		{"old database.name pin", map[string]any{"database": map[string]any{"name": "legacy-db"}}, "databases[]"},
		{"old top-level pooler", map[string]any{"pooler": map[string]any{"maxConnections": 25}}, "databases[].pooler.maxConnections"},
		{"old poolMode", map[string]any{"databases": []map[string]any{{"key": "main", "pooler": map[string]any{"poolMode": "transaction"}}}}, "poolMode"},
		{"duplicate key", map[string]any{"databases": []map[string]any{{"key": "main"}, {"key": "main"}}}, "duplicate"},
		{"maxConnections below 1", map[string]any{"databases": []map[string]any{{"key": "main", "pooler": map[string]any{"maxConnections": 0}}}}, "at least 1"},
		{"role budget over 49", map[string]any{"databases": []map[string]any{{"key": strings.Repeat("a", 43)}}}, "49"},
	}
	for _, tc := range badCases {
		t.Run(tc.name, func(t *testing.T) {
			tc.values["deployXR"] = true
			_, stderr, err := renderUniversalTenant(t, tc.values)
			if err == nil {
				t.Fatalf("%s unexpectedly succeeded", tc.name)
			}
			if !strings.Contains(stderr, tc.wantText) {
				t.Fatalf("%s error %q did not mention %q", tc.name, stderr, tc.wantText)
			}
		})
	}
}

func TestXRDRulesAndSingleDefaultCapacity(t *testing.T) {
	root := filepath.Join("..", "..", "..")
	xrdFiles := []struct {
		name         string
		path         string
		wantDefault  bool
		removedProps []string
	}{
		{"AINativeSaaS", filepath.Join(root, "manifests", "hub-core-services", "crossplane", "tenant-platform", "xrds", "ainativesaas-v1.yaml"), false, []string{"dbOwnerRoleName", "dbRoleName", "database", "pooler"}},
		{"AppDatabase", filepath.Join(root, "manifests", "hub-core-services", "crossplane", "tenant-platform", "xrds", "appdatabase-v1.yaml"), true, []string{"dbOwnerRoleName", "poolerSecretName"}},
		{"TenantDatabase", filepath.Join(root, "manifests", "spoke", "spoke-catalog", "infra", "tenant-db", "xrd.yaml"), false, []string{"dbOwnerRoleName", "poolerSecretName"}},
	}

	env, err := cel.NewEnv(cel.Variable("self", cel.DynType))
	if err != nil {
		t.Fatal(err)
	}

	validDBSpec := map[string]any{
		"tenantId":              "acme",
		"appId":                 "shop",
		"scopeId":               "acme-shop",
		"clusterName":           "spoke-01",
		"dbKey":                 "main",
		"databaseName":          "acme-shop-main-db",
		"dbRoleName":            "tenant_acme_shop_main_user",
		"poolerName":            "acme-shop-main-pooler",
		"credentialsSecretName": "tenant-shop-main-db-credentials",
		"passwordKey":           "main-db-password",
		"pooler":                map[string]any{"maxConnections": int64(25)},
	}

	evalCEL := func(t *testing.T, rules []struct {
		Rule    string `yaml:"rule"`
		Message string `yaml:"message"`
	}, obj map[string]any) (bool, string) {
		t.Helper()
		for _, r := range rules {
			ast, iss := env.Compile(r.Rule)
			if iss != nil && iss.Err() != nil {
				t.Fatalf("compiling CEL rule %q: %v", r.Rule, iss.Err())
			}
			prg, err := env.Program(ast)
			if err != nil {
				t.Fatalf("program CEL rule %q: %v", r.Rule, err)
			}
			out, _, err := prg.Eval(map[string]any{"self": obj})
			if err != nil {
				t.Fatalf("eval CEL rule %q: %v", r.Rule, err)
			}
			b, ok := out.Value().(bool)
			if !ok {
				t.Fatalf("CEL rule %q returned non-bool %T", r.Rule, out.Value())
			}
			if !b {
				return false, r.Message
			}
		}
		return true, ""
	}

	defaultCount := 0
	for _, xf := range xrdFiles {
		raw, err := os.ReadFile(xf.path)
		if err != nil {
			t.Fatal(err)
		}
		var doc struct {
			Spec struct {
				Versions []struct {
					Schema struct {
						OpenAPIV3Schema struct {
							Properties struct {
								Spec struct {
									Properties  map[string]map[string]any `yaml:"properties"`
									Validations []struct {
										Rule    string `yaml:"rule"`
										Message string `yaml:"message"`
									} `yaml:"x-kubernetes-validations"`
								} `yaml:"spec"`
							} `yaml:"properties"`
						} `yaml:"openAPIV3Schema"`
					} `yaml:"schema"`
				} `yaml:"versions"`
			} `yaml:"spec"`
		}
		if err := yaml.Unmarshal(raw, &doc); err != nil {
			t.Fatal(err)
		}
		sp := doc.Spec.Versions[0].Schema.OpenAPIV3Schema.Properties.Spec
		for _, rem := range xf.removedProps {
			if _, ok := sp.Properties[rem]; ok {
				t.Fatalf("%s XRD still declares removed property %q", xf.name, rem)
			}
		}
		if p, ok := sp.Properties["pooler"]; ok {
			if props, ok := p["properties"].(map[string]any); ok {
				if mc, ok := props["maxConnections"].(map[string]any); ok {
					if _, hasDef := mc["default"]; hasDef {
						defaultCount++
						if !xf.wantDefault {
							t.Fatalf("%s XRD sets pooler.maxConnections default, which belongs in AppDatabase XRD only", xf.name)
						}
					}
				}
			}
		}

		if xf.name == "AINativeSaaS" {
			validApp := map[string]any{
				"tenantId": "acme", "appId": "shop", "scopeId": "acme-shop",
				"databases": []any{map[string]any{"key": "main"}, map[string]any{"key": "authz"}},
			}
			if ok, msg := evalCEL(t, sp.Validations, validApp); !ok {
				t.Fatalf("AINativeSaaS rejected valid app: %s", msg)
			}
			// Key uniqueness is the API server's list-map semantics, not CEL: a
			// uniqueness rule written in CEL is quadratic and, unbounded, made
			// the CRD exceed the cost budget so the XRD never established.
			dbs := sp.Properties["databases"]
			keys, _ := dbs["x-kubernetes-list-map-keys"].([]any)
			if dbs["x-kubernetes-list-type"] != "map" || len(keys) != 1 || keys[0] != "key" {
				t.Fatal("AINativeSaaS databases must be a list-map keyed on `key`, so duplicate keys are refused by the API server")
			}
			if maxItems, _ := dbs["maxItems"].(int); maxItems <= 0 {
				t.Fatal("AINativeSaaS databases must declare maxItems, or the per-entry CEL rules exceed the cost budget")
			}
			continue
		}

		if ok, msg := evalCEL(t, sp.Validations, validDBSpec); !ok {
			t.Fatalf("%s rejected valid derived names: %s", xf.name, msg)
		}
		for k, prop := range sp.Properties {
			pat, _ := prop["pattern"].(string)
			val, ok := validDBSpec[k].(string)
			if pat == "" || !ok {
				continue
			}
			re := regexp.MustCompile(pat)
			if !re.MatchString(val) {
				t.Errorf("%s property %s pattern %q failed to match %q", xf.name, k, pat, val)
			}
		}
		for _, driftField := range []string{"databaseName", "dbRoleName", "poolerName", "credentialsSecretName", "passwordKey", "scopeId"} {
			drifted := map[string]any{}
			for k, v := range validDBSpec {
				drifted[k] = v
			}
			drifted[driftField] = "wrong-name"
			if ok, _ := evalCEL(t, sp.Validations, drifted); ok {
				t.Fatalf("%s CEL failed to reject drifted %s", xf.name, driftField)
			}
		}
		overflow := map[string]any{}
		for k, v := range validDBSpec {
			overflow[k] = v
		}
		overflow["dbKey"] = strings.Repeat("x", 43) // 4 + 4 + 43 = 51 > 49
		if ok, _ := evalCEL(t, sp.Validations, overflow); ok {
			t.Fatalf("%s CEL failed to reject role length > 49", xf.name)
		}
	}
	if defaultCount != 1 {
		t.Fatalf("expected pooler.maxConnections default in exactly 1 XRD, found %d", defaultCount)
	}
}

func TestCompositionRenderDiffsForTwoDatabases(t *testing.T) {
	root := filepath.Join("..", "..", "..")

	// 1. Verify AINativeSaaS composition no longer contains tenant-database-remote or pooler.
	appCompRaw, err := os.ReadFile(filepath.Join(root, "manifests", "hub-core-services", "crossplane", "tenant-platform", "compositions", "ainativesaas-starter-hetzner.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	var appComp struct {
		Spec struct {
			Pipeline []struct {
				Input struct {
					Resources []struct {
						Name string `yaml:"name"`
					} `yaml:"resources"`
				} `yaml:"input"`
			} `yaml:"pipeline"`
		} `yaml:"spec"`
	}
	if err := yaml.Unmarshal(appCompRaw, &appComp); err != nil {
		t.Fatal(err)
	}
	for _, r := range appComp.Spec.Pipeline[0].Input.Resources {
		if r.Name == "tenant-database-remote" || r.Name == "pooler" {
			t.Fatalf("AINativeSaaS composition still defines removed resource %q", r.Name)
		}
	}

	// 2. Render hub AppDatabase composition (appdatabase-spoke.yaml) and verify every derived field is passed through verbatim.
	hubDBCompRaw, err := os.ReadFile(filepath.Join(root, "manifests", "hub-core-services", "crossplane", "tenant-platform", "compositions", "appdatabase-spoke.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	var hubDBComp ptComposition
	if err := yaml.Unmarshal(hubDBCompRaw, &hubDBComp); err != nil {
		t.Fatal(err)
	}
	xrFor := func(key string, maxConn int) map[string]any {
		return map[string]any{
			"spec": map[string]any{
				"tenantId":              "acme",
				"appId":                 "shop",
				"scopeId":               "acme-shop",
				"clusterName":           "spoke-01",
				"dbKey":                 key,
				"databaseName":          "acme-shop-" + key + "-db",
				"dbRoleName":            "tenant_acme_shop_" + key + "_user",
				"poolerName":            "acme-shop-" + key + "-pooler",
				"credentialsSecretName": "tenant-shop-" + key + "-db-credentials",
				"passwordKey":           key + "-db-password",
				"pooler":                map[string]any{"maxConnections": maxConn},
			},
		}
	}
	hubMain := renderPTComposition(t, hubDBComp, xrFor("main", 25))
	hubAuthz := renderPTComposition(t, hubDBComp, xrFor("authz", 10))
	for _, k := range []string{"main", "authz"} {
		objs := hubMain
		wantMax := 25
		if k == "authz" {
			objs = hubAuthz
			wantMax = 10
		}
		remote := objs["tenant-database-remote"]
		if remote["metadata"].(map[string]any)["name"] != "acme-shop-"+k+"-tenant-database" {
			t.Fatalf("hub remote object name = %v", remote["metadata"])
		}
		td := remote["spec"].(map[string]any)["forProvider"].(map[string]any)["manifest"].(map[string]any)
		tdSpec := td["spec"].(map[string]any)
		if td["metadata"].(map[string]any)["name"] != "acme-shop-"+k ||
			tdSpec["poolerName"] != "acme-shop-"+k+"-pooler" ||
			tdSpec["pooler"].(map[string]any)["maxConnections"] != wantMax {
			t.Fatalf("hub->spoke TenantDatabase mismatch for %s: %v", k, td)
		}
	}

	// 3. Render TenantDatabase spoke composition for two keys [main, authz] using patch rules.
	tdCompRaw, err := os.ReadFile(filepath.Join(root, "manifests", "spoke", "spoke-catalog", "infra", "tenant-db", "composition.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	var tdComp ptComposition
	if err := yaml.Unmarshal(tdCompRaw, &tdComp); err != nil {
		t.Fatal(err)
	}

	mainObjs := renderPTComposition(t, tdComp, xrFor("main", 25))
	authzObjs := renderPTComposition(t, tdComp, xrFor("authz", 10))

	// Zero colliding Crossplane/Kubernetes resource names across [main, authz] in the same app/cluster.
	seenComposed := map[string]string{}
	seenInner := map[string]string{}
	for dbKey, objs := range map[string]map[string]map[string]any{"main": mainObjs, "authz": authzObjs} {
		for resName, obj := range objs {
			kind := obj["kind"].(string)
			meta := obj["metadata"].(map[string]any)
			k := kind + "/" + fmt.Sprint(meta["name"])
			if prev, dup := seenComposed[k]; dup {
				t.Fatalf("colliding composed resource %s across %s and %s", k, prev, dbKey+"/"+resName)
			}
			seenComposed[k] = dbKey + "/" + resName

			if kind == "Object" {
				inner := obj["spec"].(map[string]any)["forProvider"].(map[string]any)["manifest"].(map[string]any)
				ik := fmt.Sprint(inner["kind"])
				im := inner["metadata"].(map[string]any)
				ins := fmt.Sprint(im["namespace"])
				keyStr := ik + "/" + ins + "/" + fmt.Sprint(im["name"])
				if prev, dup := seenInner[keyStr]; dup {
					t.Fatalf("colliding spoke manifest %s across %s and %s", keyStr, prev, dbKey+"/"+resName)
				}
				seenInner[keyStr] = dbKey + "/" + resName
			}
		}
	}

	// Verify Pooler, CONNECT isolation Grant, and ExternalSecrets diff cleanly for authz (maxConnections=10).
	pooler := authzObjs["pooler"]["spec"].(map[string]any)["forProvider"].(map[string]any)["manifest"].(map[string]any)
	if pooler["metadata"].(map[string]any)["name"] != "acme-shop-authz-pooler" {
		t.Fatalf("authz pooler name = %v", pooler["metadata"])
	}
	pgb := pooler["spec"].(map[string]any)["pgbouncer"].(map[string]any)
	if pgb["poolMode"] != "transaction" || pgb["parameters"].(map[string]any)["default_pool_size"] != "10" {
		t.Fatalf("authz pooler pgbouncer mismatch: %v", pgb)
	}
	connectGrant := authzObjs["db-connect-isolation"]["spec"].(map[string]any)["forProvider"].(map[string]any)
	if connectGrant["database"] != "acme-shop-authz-db" ||
		connectGrant["role"] != "tenant_acme_shop_authz_user" ||
		connectGrant["revokePublicOnDb"] != true {
		t.Fatalf("authz connect isolation grant mismatch: %v", connectGrant)
	}
	if _, hasOldPoolerSecret := authzObjs["pooler-app-secret"]; hasOldPoolerSecret {
		t.Fatal("TenantDatabase composition must not emit removed pooler-app-secret")
	}
	credSecret := authzObjs["db-credentials-restore"]["spec"].(map[string]any)["forProvider"].(map[string]any)["manifest"].(map[string]any)["spec"].(map[string]any)
	credTpl := credSecret["target"].(map[string]any)["template"].(map[string]any)
	credData := credTpl["data"].(map[string]any)
	wantURL := "postgresql://tenant_acme_shop_authz_user:{{ .password | urlquery }}@acme-shop-authz-pooler.platform-data.svc.cluster.local:5432/acme-shop-authz-db?sslmode=require"
	if credSecret["target"].(map[string]any)["name"] != "tenant-shop-authz-db-credentials" ||
		credTpl["engineVersion"] != "v2" ||
		credData["host"] != "shared-cnpg-rw.platform-data.svc.cluster.local" ||
		credData["url"] != wantURL ||
		credSecret["data"].([]any)[0].(map[string]any)["remoteRef"].(map[string]any)["property"] != "authz-db-password" {
		t.Fatalf("authz merged credential secret mismatch: %v", credSecret)
	}
}

type ptComposition struct {
	Spec struct {
		Pipeline []struct {
			Input struct {
				Resources []struct {
					Name    string         `yaml:"name"`
					Base    map[string]any `yaml:"base"`
					Patches []struct {
						Type          string `yaml:"type"`
						FromFieldPath string `yaml:"fromFieldPath"`
						ToFieldPath   string `yaml:"toFieldPath"`
						Combine       *struct {
							Variables []struct {
								FromFieldPath string `yaml:"fromFieldPath"`
							} `yaml:"variables"`
							String *struct {
								Fmt string `yaml:"fmt"`
							} `yaml:"string"`
						} `yaml:"combine"`
						Transforms []struct {
							Type   string `yaml:"type"`
							String *struct {
								Type string `yaml:"type"`
								Fmt  string `yaml:"fmt"`
							} `yaml:"string"`
							Convert *struct {
								ToType string `yaml:"toType"`
							} `yaml:"convert"`
						} `yaml:"transforms"`
					} `yaml:"patches"`
				} `yaml:"resources"`
			} `yaml:"input"`
		} `yaml:"pipeline"`
	} `yaml:"spec"`
}

func renderPTComposition(t *testing.T, comp ptComposition, xr map[string]any) map[string]map[string]any {
	t.Helper()
	out := map[string]map[string]any{}
	for _, res := range comp.Spec.Pipeline[0].Input.Resources {
		raw, _ := json.Marshal(res.Base)
		var base map[string]any
		_ = json.Unmarshal(raw, &base)
		for _, p := range res.Patches {
			switch p.Type {
			case "ToCompositeFieldPath", "":
				continue
			case "FromCompositeFieldPath":
				val, ok := getPath(xr, p.FromFieldPath)
				if !ok {
					t.Fatalf("resource %s: missing XR field %s", res.Name, p.FromFieldPath)
				}
				for _, tr := range p.Transforms {
					if tr.Type == "string" && tr.String != nil && tr.String.Type == "Format" {
						val = fmt.Sprintf(tr.String.Fmt, val)
					}
					if tr.Type == "convert" && tr.Convert != nil && tr.Convert.ToType == "string" {
						switch v := val.(type) {
						case int:
							val = strconv.Itoa(v)
						default:
							val = fmt.Sprint(v)
						}
					}
				}
				setPath(base, p.ToFieldPath, val)
			case "CombineFromComposite":
				var args []any
				for _, v := range p.Combine.Variables {
					val, ok := getPath(xr, v.FromFieldPath)
					if !ok {
						t.Fatalf("resource %s: missing combine var %s", res.Name, v.FromFieldPath)
					}
					args = append(args, val)
				}
				setPath(base, p.ToFieldPath, fmt.Sprintf(p.Combine.String.Fmt, args...))
			}
		}
		out[res.Name] = base
	}
	return out
}

func getPath(obj map[string]any, dotted string) (any, bool) {
	var cur any = obj
	for _, seg := range parsePathSegments(dotted) {
		switch m := cur.(type) {
		case map[string]any:
			v, ok := m[seg.key]
			if !ok {
				return nil, false
			}
			cur = v
			if seg.idx >= 0 {
				sl, ok := cur.([]any)
				if !ok || seg.idx >= len(sl) {
					return nil, false
				}
				cur = sl[seg.idx]
			}
		default:
			return nil, false
		}
	}
	return cur, true
}

func setPath(obj map[string]any, dotted string, val any) {
	segs := parsePathSegments(dotted)
	var cur any = obj
	for i, seg := range segs {
		last := i == len(segs)-1
		m := cur.(map[string]any)
		if seg.idx >= 0 {
			sl := m[seg.key].([]any)
			if last {
				sl[seg.idx] = val
				return
			}
			cur = sl[seg.idx]
			continue
		}
		if last {
			m[seg.key] = val
			return
		}
		next, ok := m[seg.key]
		if !ok || next == nil {
			nm := map[string]any{}
			m[seg.key] = nm
			next = nm
		}
		cur = next
	}
}

type pathSeg struct {
	key string
	idx int
}

var idxSegRe = regexp.MustCompile(`^([^\[]+)\[(\d+|'[^']+')\]$`)

func parsePathSegments(dotted string) []pathSeg {
	var out []pathSeg
	for _, raw := range strings.Split(dotted, ".") {
		if m := idxSegRe.FindStringSubmatch(raw); len(m) == 3 {
			if strings.HasPrefix(m[2], "'") {
				out = append(out, pathSeg{key: m[1], idx: -1}, pathSeg{key: strings.Trim(m[2], "'"), idx: -1})
			} else {
				idx, _ := strconv.Atoi(m[2])
				out = append(out, pathSeg{key: m[1], idx: idx})
			}
			continue
		}
		out = append(out, pathSeg{key: raw, idx: -1})
	}
	return out
}
