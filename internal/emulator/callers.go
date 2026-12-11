package emulator

import (
	"fmt"
	"sort"
	"strings"
)

// CallerGraph holds the resolved OIDC projects, caller credentials, and target
// allowlists (OIDC_ALLOWED_AZP) computed from apps[].backendDependencies and callers[].
type CallerGraph struct {
	Apps       map[string]AppIdentitySpec
	Callers    map[string]CallerIdentitySpec
	OIDCRecord map[string]OIDCClientRecord
}

// AppIdentitySpec mirrors universal-tenant's platform-identity + consumer-callers
// values for one declared application.
type AppIdentitySpec struct {
	Name                string
	AppID               string
	ProjectID           string
	OrgID               string
	ClientID            string
	ExchangeClientID    string
	AllowedAzp          string
	ServiceClientID     string
	ServiceClientSecret string
	UserClientID        string
	UserClientSecret    string
	AudienceScopes      string
	BackendProjectIDs   map[string]string
	HasCallers          bool
	HasDependencies     bool
}

// CallerIdentitySpec describes any declared caller (app or standalone callers[] entry).
type CallerIdentitySpec struct {
	Name                string
	AppID               string
	OrgID               string
	ServiceClientID     string
	ServiceClientSecret string
	UserClientID        string
	UserClientSecret    string
	AudienceScopes      string
	TargetProjects      []string
	Targets             map[string]string // targetAppName -> targetProjectID
}

// AppIdentityDescriptor is the non-secret public view exported in InstanceDescriptor.
type AppIdentityDescriptor struct {
	AppID           string `json:"appId"`
	ProjectID       string `json:"projectId"`
	OrgID           string `json:"orgId"`
	ClientID        string `json:"clientId"`
	AllowedAzp      string `json:"allowedAzp,omitempty"`
	ServiceClientID string `json:"serviceClientId,omitempty"`
	UserClientID    string `json:"userClientId,omitempty"`
}

// CallerDescriptor is the non-secret public view of a standalone callers[] entry.
type CallerDescriptor struct {
	AppID               string   `json:"appId"`
	ServiceClientID     string   `json:"serviceClientId"`
	UserClientID        string   `json:"userClientId"`
	BackendDependencies []string `json:"backendDependencies"`
}

// AppProjectID returns the deterministic identity project id for a declared app.
func AppProjectID(appName string) string {
	return "proj-" + strings.TrimSpace(appName)
}

func appServiceClientID(name string) string { return "svc-" + strings.TrimSpace(name) }
func appServiceSecret(name string) string   { return "emu-svc-secret-" + strings.TrimSpace(name) }
func appUserClientID(name string) string    { return "user-" + strings.TrimSpace(name) }
func appUserSecret(name string) string      { return "emu-user-secret-" + strings.TrimSpace(name) }

func audienceScopeForProject(projectID string) string {
	return "urn:zitadel:iam:org:project:id:" + projectID + ":aud"
}

func envKeyFragment(name string) string {
	return strings.ToUpper(strings.ReplaceAll(strings.TrimSpace(name), "-", "_"))
}

// BuildCallerGraph computes the cross-app identity graph from cfg without mutating it.
func BuildCallerGraph(cfg Config) *CallerGraph {
	orgID := strings.TrimSpace(cfg.TenantID)
	if orgID == "" {
		orgID = "local"
	}
	apps := make(map[string]AppIdentitySpec, len(cfg.Apps))
	callers := make(map[string]CallerIdentitySpec, len(cfg.Apps)+len(cfg.Callers))
	records := make(map[string]OIDCClientRecord, len(cfg.Apps)*3+len(cfg.Callers)*2)
	targetEntries := make(map[string][]string, len(cfg.Apps))

	for _, app := range cfg.Apps {
		name := strings.TrimSpace(app.Name)
		if name == "" {
			continue
		}
		proj := AppProjectID(name)
		clientID := "client-" + name
		spec := AppIdentitySpec{
			Name:             name,
			AppID:            app.EffectiveAppID(),
			ProjectID:        proj,
			OrgID:            orgID,
			ClientID:         clientID,
			ExchangeClientID: "exchange-" + name,
			BackendProjectIDs: map[string]string{},
		}
		records[clientID] = OIDCClientRecord{
			ClientID:  clientID,
			AppID:     spec.AppID,
			Kind:      "browser",
			ProjectID: proj,
			TenantID:  orgID,
		}
		if len(app.BackendDependencies) > 0 {
			spec.HasDependencies = true
			spec.ServiceClientID = appServiceClientID(name)
			spec.ServiceClientSecret = appServiceSecret(name)
			spec.UserClientID = appUserClientID(name)
			spec.UserClientSecret = appUserSecret(name)

			targetMap := make(map[string]string, len(app.BackendDependencies))
			targetProjects := make([]string, 0, len(app.BackendDependencies))
			scopes := make([]string, 0, len(app.BackendDependencies))
			for _, dep := range app.BackendDependencies {
				depName := strings.TrimSpace(dep)
				depProj := AppProjectID(depName)
				spec.BackendProjectIDs[depName] = depProj
				targetMap[depName] = depProj
				targetProjects = append(targetProjects, depProj)
				scopes = append(scopes, audienceScopeForProject(depProj))
				targetEntries[depName] = append(
					targetEntries[depName],
					spec.ServiceClientID+"="+spec.AppID+":service",
					spec.UserClientID+"="+spec.AppID+":user",
				)
			}
			sort.Strings(scopes)
			spec.AudienceScopes = strings.Join(scopes, " ")
			callers[name] = CallerIdentitySpec{
				Name:                name,
				AppID:               spec.AppID,
				OrgID:               orgID,
				ServiceClientID:     spec.ServiceClientID,
				ServiceClientSecret: spec.ServiceClientSecret,
				UserClientID:        spec.UserClientID,
				UserClientSecret:    spec.UserClientSecret,
				AudienceScopes:      spec.AudienceScopes,
				TargetProjects:      targetProjects,
				Targets:             targetMap,
			}
			records[spec.ServiceClientID] = OIDCClientRecord{
				ClientID:       spec.ServiceClientID,
				ClientSecret:   spec.ServiceClientSecret,
				AppID:          spec.AppID,
				Kind:           "service",
				ProjectID:      proj,
				TenantID:       orgID,
				AllowedTargets: targetProjects,
			}
			records[spec.UserClientID] = OIDCClientRecord{
				ClientID:       spec.UserClientID,
				ClientSecret:   spec.UserClientSecret,
				AppID:          spec.AppID,
				Kind:           "user",
				ProjectID:      proj,
				TenantID:       orgID,
				AllowedTargets: targetProjects,
			}
		}
		apps[name] = spec
	}

	for _, c := range cfg.Callers {
		name := strings.TrimSpace(c.Name)
		if name == "" {
			continue
		}
		appID := c.EffectiveAppID()
		svcID := appServiceClientID(name)
		svcSecret := appServiceSecret(name)
		usrID := appUserClientID(name)
		usrSecret := appUserSecret(name)
		targetMap := make(map[string]string, len(c.BackendDependencies))
		targetProjects := make([]string, 0, len(c.BackendDependencies))
		scopes := make([]string, 0, len(c.BackendDependencies))
		for _, dep := range c.BackendDependencies {
			depName := strings.TrimSpace(dep)
			depProj := AppProjectID(depName)
			targetMap[depName] = depProj
			targetProjects = append(targetProjects, depProj)
			scopes = append(scopes, audienceScopeForProject(depProj))
			targetEntries[depName] = append(
				targetEntries[depName],
				svcID+"="+appID+":service",
				usrID+"="+appID+":user",
			)
		}
		sort.Strings(scopes)
		audScopes := strings.Join(scopes, " ")
		callers[name] = CallerIdentitySpec{
			Name:                name,
			AppID:               appID,
			OrgID:               orgID,
			ServiceClientID:     svcID,
			ServiceClientSecret: svcSecret,
			UserClientID:        usrID,
			UserClientSecret:    usrSecret,
			AudienceScopes:      audScopes,
			TargetProjects:      targetProjects,
			Targets:             targetMap,
		}
		records[svcID] = OIDCClientRecord{
			ClientID:       svcID,
			ClientSecret:   svcSecret,
			AppID:          appID,
			Kind:           "service",
			TenantID:       orgID,
			AllowedTargets: targetProjects,
		}
		records[usrID] = OIDCClientRecord{
			ClientID:       usrID,
			ClientSecret:   usrSecret,
			AppID:          appID,
			Kind:           "user",
			TenantID:       orgID,
			AllowedTargets: targetProjects,
		}
	}

	for name, spec := range apps {
		entries := targetEntries[name]
		if len(entries) > 0 {
			sort.Strings(entries)
			dedup := make([]string, 0, len(entries))
			for _, e := range entries {
				if len(dedup) == 0 || dedup[len(dedup)-1] != e {
					dedup = append(dedup, e)
				}
			}
			spec.HasCallers = true
			spec.AllowedAzp = strings.Join(dedup, " ")
			apps[name] = spec
		}
	}

	return &CallerGraph{
		Apps:       apps,
		Callers:    callers,
		OIDCRecord: records,
	}
}

func injectAppIdentityEnv(env map[string]string, graph *CallerGraph, endpoints Endpoints, app AppSpec) {
	if graph == nil {
		return
	}
	spec, ok := graph.Apps[app.Name]
	if !ok {
		return
	}
	setIfAbsent := func(k, v string) {
		if v == "" {
			return
		}
		if _, exists := env[k]; !exists {
			env[k] = v
		}
	}
	setIfAbsent("OIDC_ISSUER_URL", endpoints.OIDCIssuer)
	setIfAbsent("OIDC_JWKS_URL", endpoints.JWKS)
	setIfAbsent("OIDC_ORG_ID", spec.OrgID)
	setIfAbsent("OIDC_PROJECT_ID", spec.ProjectID)
	setIfAbsent("OIDC_CLIENT_ID", spec.ClientID)
	setIfAbsent("OIDC_EXCHANGE_CLIENT_ID", spec.ExchangeClientID)
	if spec.HasCallers {
		setIfAbsent("OIDC_ALLOWED_AZP", spec.AllowedAzp)
	}
	if spec.HasDependencies {
		setIfAbsent("OIDC_SERVICE_CLIENT_ID", spec.ServiceClientID)
		setIfAbsent("OIDC_SERVICE_CLIENT_SECRET", spec.ServiceClientSecret)
		setIfAbsent("OIDC_BACKEND_AUDIENCE_SCOPES", spec.AudienceScopes)
		for dep, proj := range spec.BackendProjectIDs {
			setIfAbsent("OIDC_BACKEND_PROJECT_ID_"+envKeyFragment(dep), proj)
		}
	}
}

func (g *CallerGraph) Descriptors(cfg Config) (map[string]AppIdentityDescriptor, map[string]CallerDescriptor) {
	if g == nil {
		return nil, nil
	}
	var appDescs map[string]AppIdentityDescriptor
	if len(g.Apps) > 0 {
		appDescs = make(map[string]AppIdentityDescriptor, len(g.Apps))
		for k, v := range g.Apps {
			appDescs[k] = AppIdentityDescriptor{
				AppID:           v.AppID,
				ProjectID:       v.ProjectID,
				OrgID:           v.OrgID,
				ClientID:        v.ClientID,
				AllowedAzp:      v.AllowedAzp,
				ServiceClientID: v.ServiceClientID,
				UserClientID:    v.UserClientID,
			}
		}
	}
	var callerDescs map[string]CallerDescriptor
	if len(cfg.Callers) > 0 {
		callerDescs = make(map[string]CallerDescriptor, len(cfg.Callers))
		for _, c := range cfg.Callers {
			ci, ok := g.Callers[c.Name]
			if !ok {
				continue
			}
			callerDescs[c.Name] = CallerDescriptor{
				AppID:               ci.AppID,
				ServiceClientID:     ci.ServiceClientID,
				UserClientID:        ci.UserClientID,
				BackendDependencies: append([]string(nil), c.BackendDependencies...),
			}
		}
	}
	return appDescs, callerDescs
}

func validateBackendDependencies(cfg Config, appByName map[string]AppSpec) error {
	for _, app := range cfg.Apps {
		for _, dep := range app.BackendDependencies {
			d := strings.TrimSpace(dep)
			if d == "" {
				return fmt.Errorf("app %q backendDependencies contains empty target", app.Name)
			}
			if d == app.Name {
				return fmt.Errorf("app %q backendDependencies lists itself %q; a dependency names another application", app.Name, d)
			}
			if _, ok := appByName[d]; !ok {
				return fmt.Errorf("app %q backendDependencies names unknown app %q", app.Name, d)
			}
		}
	}
	seenCallers := make(map[string]bool, len(cfg.Callers))
	for i, c := range cfg.Callers {
		name := strings.TrimSpace(c.Name)
		if name == "" {
			return fmt.Errorf("callers[%d].name is required", i)
		}
		if seenCallers[name] {
			return fmt.Errorf("duplicate caller name %q", name)
		}
		if _, collides := appByName[name]; collides {
			return fmt.Errorf("caller name %q collides with declared app %q (declare backendDependencies directly on apps[%s])", name, name, name)
		}
		seenCallers[name] = true
		if len(c.BackendDependencies) == 0 {
			return fmt.Errorf("caller %q must declare at least one backendDependencies entry", name)
		}
		for _, dep := range c.BackendDependencies {
			d := strings.TrimSpace(dep)
			if d == "" {
				return fmt.Errorf("caller %q backendDependencies contains empty target", name)
			}
			if _, ok := appByName[d]; !ok {
				return fmt.Errorf("caller %q backendDependencies names unknown app %q", name, d)
			}
		}
	}
	return nil
}
