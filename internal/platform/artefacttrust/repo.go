package artefacttrust

import (
	"fmt"
	"net/url"
	"strings"
)

// RepositoryRule authorises a builder to build from any repository under one
// organisation of one Git host (ADR-123 §4a). Matching is by path segment, never
// by string prefix.
type RepositoryRule struct {
	Host         string `json:"host" yaml:"host"`
	Organisation string `json:"organisation,omitempty" yaml:"organisation,omitempty"`
	// AnyOrganisation admits any organisation on Host: for builders that
	// regenerate and verify artefacts themselves, so the builder alone is the
	// trust anchor. It must be declared explicitly and excludes Organisation.
	AnyOrganisation bool `json:"anyOrganisation,omitempty" yaml:"anyOrganisation,omitempty"`
}

// Validate refuses a rule that isn't already in canonical form.
func (r RepositoryRule) Validate() error {
	if r.Host == "" || r.Host != strings.ToLower(r.Host) || strings.ContainsAny(r.Host, "/:@ ") {
		return fmt.Errorf("sourceRepositories host %q must be a lowercase hostname without scheme, port or path", r.Host)
	}
	if r.AnyOrganisation {
		if r.Organisation != "" {
			return fmt.Errorf("sourceRepositories for %s declares both anyOrganisation and organisation %q; declare one", r.Host, r.Organisation)
		}
		return nil
	}
	if _, err := orgSegments(r.Organisation); err != nil {
		return err
	}
	return nil
}

func orgSegments(org string) ([]string, error) {
	if org == "" || strings.HasPrefix(org, "/") || strings.HasSuffix(org, "/") {
		return nil, fmt.Errorf("sourceRepositories organisation %q must be a path without leading or trailing slash", org)
	}
	segs := strings.Split(org, "/")
	for _, s := range segs {
		if err := checkSegment(s); err != nil {
			return nil, fmt.Errorf("sourceRepositories organisation %q: %w", org, err)
		}
	}
	return segs, nil
}

func checkSegment(s string) error {
	switch {
	case s == "", s == ".", s == "..":
		return fmt.Errorf("empty, '.' or '..' path segment")
	case strings.ContainsAny(s, "%\\?#"):
		return fmt.Errorf("segment %q contains a reserved character", s)
	}
	return nil
}

// CanonicalRepository normalises a provenance repository URI, refusing rather
// than repairing anything ambiguous: https only; host lowercased, without port
// or user information; no trailing slash or .git; no empty, '.' or '..' segment;
// no percent-encoding.
func CanonicalRepository(raw string) (host string, segments []string, err error) {
	if strings.Contains(raw, "%") {
		return "", nil, fmt.Errorf("repository %q: percent-encoding is refused", raw)
	}
	u, err := url.Parse(raw)
	if err != nil {
		return "", nil, fmt.Errorf("repository %q: %w", raw, err)
	}
	if u.Scheme != "https" {
		return "", nil, fmt.Errorf("repository %q: scheme must be https", raw)
	}
	if u.User != nil || u.Port() != "" || u.RawQuery != "" || u.Fragment != "" {
		return "", nil, fmt.Errorf("repository %q: user information, port, query and fragment are refused", raw)
	}
	path := u.Path
	if strings.HasSuffix(path, "/") || strings.HasSuffix(path, ".git") {
		return "", nil, fmt.Errorf("repository %q: trailing slash or .git is refused", raw)
	}
	path = strings.TrimPrefix(path, "/")
	segs := strings.Split(path, "/")
	for _, s := range segs {
		if err := checkSegment(s); err != nil {
			return "", nil, fmt.Errorf("repository %q: %w", raw, err)
		}
	}
	return strings.ToLower(u.Hostname()), segs, nil
}

// RepositoryAllowed reports whether the canonical repository is under one of the
// rules: same host, the organisation's segments equal segment for segment, and
// at least one more segment after them.
func RepositoryAllowed(raw string, rules []RepositoryRule) error {
	host, segs, err := CanonicalRepository(raw)
	if err != nil {
		return err
	}
	for _, r := range rules {
		if r.AnyOrganisation {
			// Host equal, and at least an organisation and a repository.
			if host == r.Host && len(segs) >= 2 {
				return nil
			}
			continue
		}
		org, err := orgSegments(r.Organisation)
		if err != nil || host != r.Host || len(segs) <= len(org) {
			continue
		}
		match := true
		for i := range org {
			if segs[i] != org[i] {
				match = false
				break
			}
		}
		if match {
			return nil
		}
	}
	return fmt.Errorf("repository %q is not under any declared host and organisation", raw)
}
