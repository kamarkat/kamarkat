// Package analytics is the platform's analytics capability (ADR-123): the
// application's analytics database and raw schema, artefact admission, model-set
// builds and Cube serving. One implementation, run by analytics-controller on a
// managed cluster and in-process by `kakt emu` (ADR-123 §5, §9).
package analytics

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"regexp"
	"strings"
)

// identRE is a lowercase DNS label: the shape tenant and application ids have
// on a managed cluster, where they form the namespace and the tenant-id label
// (ADR-088).
var identRE = regexp.MustCompile(`^[a-z0-9]([-a-z0-9]*[a-z0-9])?$`)

var nonLabelRE = regexp.MustCompile(`[^a-z0-9]+`)

// maxIdentifierBytes is PostgreSQL's identifier limit (NAMEDATALEN - 1).
const maxIdentifierBytes = 63

// nameLabel is the label an id contributes to derived names. A DNS label is
// itself, so every name on a managed cluster is the id. Any other id (the
// emulator accepts ids clusters never see, such as local_tenant) is lowercased,
// each run of other characters becomes "-", and the first 8 hex digits of the
// id's SHA-256 are appended: stable across restarts, and distinct from the
// label of the id it resembles (local_tenant → local-tenant-<hash>).
func nameLabel(id string) (string, error) {
	if identRE.MatchString(id) {
		return id, nil
	}
	base := strings.Trim(nonLabelRE.ReplaceAllString(strings.ToLower(id), "-"), "-")
	if base == "" {
		return "", fmt.Errorf("id %q has no letter or digit", id)
	}
	sum := sha256.Sum256([]byte(id))
	return base + "-" + hex.EncodeToString(sum[:])[:8], nil
}

// Names are every name the platform derives for one application's analytics
// (ADR-123 §2). They are derived here only.
type Names struct {
	TenantID string
	AppID    string
	tenant   string // nameLabel(TenantID)
	app      string // nameLabel(AppID)
	roleStem string // tenant_<t>_<a>, or its bounded form
	dbStem   string // <t>-<a>, or its bounded form
}

// Role suffixes and the database suffix. rawOwnerSuffix is the longest role
// suffix, so a stem that fits it fits every role.
const (
	ingestSuffix   = "_ingest"
	dbtSuffix      = "_dbt"
	cubeSuffix     = "_cube"
	rawOwnerSuffix = "_raw_owner"
	databaseSuffix = "-analytics"
	// pairHashHex is how much of the pair's SHA-256 a bounded name carries.
	pairHashHex = 12
)

// boundedStem returns full when full+suffix fits PostgreSQL's identifier
// limit. Otherwise it returns as much of full as leaves room, then sep and the
// first pairHashHex hex digits of SHA-256(tenantId NUL appId): stable, unique
// per tenant and application, and never longer than the limit.
func boundedStem(full, suffix, sep, tenantID, appID string) string {
	if len(full)+len(suffix) <= maxIdentifierBytes {
		return full
	}
	sum := sha256.Sum256([]byte(tenantID + "\x00" + appID))
	keep := maxIdentifierBytes - len(suffix) - len(sep) - pairHashHex
	return strings.TrimRight(full[:keep], sep) + sep + hex.EncodeToString(sum[:])[:pairHashHex]
}

// NewNames derives the names for a tenant and application.
func NewNames(tenantID, appID string) (Names, error) {
	n := Names{TenantID: tenantID, AppID: appID}
	var err error
	if n.tenant, err = nameLabel(tenantID); err != nil {
		return Names{}, fmt.Errorf("tenantId: %w", err)
	}
	if n.app, err = nameLabel(appID); err != nil {
		return Names{}, fmt.Errorf("appId: %w", err)
	}
	n.roleStem = boundedStem("tenant_"+strings.ReplaceAll(n.tenant, "-", "_")+"_"+strings.ReplaceAll(n.app, "-", "_"), rawOwnerSuffix, "_", tenantID, appID)
	n.dbStem = boundedStem(n.tenant+"-"+n.app, databaseSuffix, "-", tenantID, appID)
	for _, name := range []string{n.RawOwnerRole(), n.Database()} {
		if len(name) > maxIdentifierBytes {
			return Names{}, fmt.Errorf("derived name %q exceeds PostgreSQL's %d-byte identifier limit", name, maxIdentifierBytes)
		}
	}
	return n, nil
}

// Database is <tenantId>-<appId>-analytics, bounded to PostgreSQL's limit.
func (n Names) Database() string { return n.dbStem + databaseSuffix }

// IngestRole may only EXECUTE raw.append.
func (n Names) IngestRole() string { return n.roleStem + ingestSuffix }

// DBTRole reads the per-build bounded source schema and owns model-set schemas.
func (n Names) DBTRole() string { return n.roleStem + dbtSuffix }

// CubeRole reads only the serving schemas of Ready model sets.
func (n Names) CubeRole() string { return n.roleStem + cubeSuffix }

// RawOwnerRole is the non-login owner of raw and of raw.append (SECURITY DEFINER).
func (n Names) RawOwnerRole() string { return n.roleStem + rawOwnerSuffix }

// digestHex returns the hex of a sha256:<hex> digest, refusing anything else.
func digestHex(digest string) (string, error) {
	const p = "sha256:"
	if !strings.HasPrefix(digest, p) || len(digest) != len(p)+64 {
		return "", fmt.Errorf("digest %q is not sha256:<64 hex>", digest)
	}
	h := digest[len(p):]
	for _, c := range h {
		if !(c >= '0' && c <= '9' || c >= 'a' && c <= 'f') {
			return "", fmt.Errorf("digest %q is not lowercase hex", digest)
		}
	}
	return h, nil
}

// ServingSchema is the schema Cube reads for a model set: ms_<first 16 hex>.
func ServingSchema(digest string) (string, error) {
	h, err := digestHex(digest)
	if err != nil {
		return "", err
	}
	return "ms_" + h[:16], nil
}

// NextSchema is where a build writes before it is swapped in.
func NextSchema(digest string) (string, error) {
	s, err := ServingSchema(digest)
	return s + "_next", err
}

// SourceSchema holds the build's watermark-bounded views of raw. Only the dbt
// role reads it; Cube never does.
func SourceSchema(digest string) (string, error) {
	h, err := digestHex(digest)
	if err != nil {
		return "", err
	}
	return "src_" + h[:16], nil
}

// quoteIdent quotes a PostgreSQL identifier.
func quoteIdent(s string) string { return `"` + strings.ReplaceAll(s, `"`, `""`) + `"` }

// quoteLiteral quotes a PostgreSQL string literal.
func quoteLiteral(s string) string { return "'" + strings.ReplaceAll(s, "'", "''") + "'" }
