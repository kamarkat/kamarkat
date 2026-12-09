package analytics

import (
	"crypto"
	"crypto/ecdsa"
	"crypto/rand"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"strconv"
)

// The attestation an artefact must carry (ADR-123 §4a): a DSSE envelope over an
// in-toto v1 Statement whose predicate is SLSA v1 build provenance, signed with
// the application's signing key by a declared builder.
const (
	DSSEPayloadType         = "application/vnd.in-toto+json"
	InTotoStatementType     = "https://in-toto.io/Statement/v1"
	SLSAProvenanceType      = "https://slsa.dev/provenance/v1"
	AttestationMediaType    = "application/vnd.dsse.envelope.v1+json"
	BuilderWorkloadIDScheme = "kubernetes://"
)

// Envelope is a DSSE envelope.
type Envelope struct {
	PayloadType string      `json:"payloadType"`
	Payload     string      `json:"payload"`
	Signatures  []Signature `json:"signatures"`
}

// Signature is one DSSE signature.
type Signature struct {
	KeyID string `json:"keyid"`
	Sig   string `json:"sig"`
}

// Statement is the in-toto v1 statement the envelope carries.
type Statement struct {
	Type          string     `json:"_type"`
	Subject       []Subject  `json:"subject"`
	PredicateType string     `json:"predicateType"`
	Predicate     Provenance `json:"predicate"`
}

// Subject names the artefact by digest.
type Subject struct {
	Name   string            `json:"name"`
	Digest map[string]string `json:"digest"`
}

// Provenance is the part of SLSA v1 provenance the platform relies on.
type Provenance struct {
	BuildDefinition struct {
		BuildType          string `json:"buildType"`
		ExternalParameters struct {
			Source struct {
				URI    string            `json:"uri"`
				Digest map[string]string `json:"digest"`
			} `json:"source"`
		} `json:"externalParameters"`
	} `json:"buildDefinition"`
	RunDetails struct {
		Builder struct {
			ID string `json:"id"`
		} `json:"builder"`
	} `json:"runDetails"`
}

// pae is DSSE's pre-authentication encoding.
func pae(payloadType string, payload []byte) []byte {
	return []byte("DSSEv1 " + strconv.Itoa(len(payloadType)) + " " + payloadType + " " + strconv.Itoa(len(payload)) + " " + string(payload))
}

// SignStatement signs a statement with key into a DSSE envelope. It is the
// signing half the builder-workload signing service runs (ADR-123 §4a).
func SignStatement(st Statement, key *ecdsa.PrivateKey, keyID string) (Envelope, error) {
	payload, err := json.Marshal(st)
	if err != nil {
		return Envelope{}, err
	}
	sum := sha256.Sum256(pae(DSSEPayloadType, payload))
	sig, err := ecdsa.SignASN1(rand.Reader, key, sum[:])
	if err != nil {
		return Envelope{}, err
	}
	return Envelope{
		PayloadType: DSSEPayloadType,
		Payload:     base64.StdEncoding.EncodeToString(payload),
		Signatures:  []Signature{{KeyID: keyID, Sig: base64.StdEncoding.EncodeToString(sig)}},
	}, nil
}

// TrustPolicy is what an artefact's attestation is verified against.
type TrustPolicy struct {
	// PublicKey verifies the signature (the application's signing key).
	PublicKey *ecdsa.PublicKey
	// Builders are the declared builder identities, kubernetes://<ns>/<sa>.
	Builders map[string]bool
	// Repositories are the declared source organisations.
	Repositories []RepositoryRule
}

// VerifyAttestation admits an artefact's attestation, or names why not:
// signature, statement type, subject digest, builder, source repository.
func VerifyAttestation(env Envelope, artefactDigest string, p TrustPolicy) (Statement, error) {
	if env.PayloadType != DSSEPayloadType {
		return Statement{}, fmt.Errorf("admission: attestation payload type %q is not %q", env.PayloadType, DSSEPayloadType)
	}
	payload, err := base64.StdEncoding.DecodeString(env.Payload)
	if err != nil {
		return Statement{}, fmt.Errorf("admission: attestation payload is not base64: %w", err)
	}
	if p.PublicKey == nil {
		return Statement{}, fmt.Errorf("admission: no signing key is provisioned for this application")
	}
	sum := sha256.Sum256(pae(env.PayloadType, payload))
	verified := false
	for _, s := range env.Signatures {
		sig, derr := base64.StdEncoding.DecodeString(s.Sig)
		if derr == nil && ecdsa.VerifyASN1(p.PublicKey, sum[:], sig) {
			verified = true
			break
		}
	}
	if !verified {
		return Statement{}, fmt.Errorf("admission: no signature on the attestation verifies with this application's signing key")
	}
	var st Statement
	if err := json.Unmarshal(payload, &st); err != nil {
		return Statement{}, fmt.Errorf("admission: attestation is not an in-toto statement: %w", err)
	}
	if st.Type != InTotoStatementType || st.PredicateType != SLSAProvenanceType {
		return Statement{}, fmt.Errorf("admission: attestation is %q/%q, not in-toto v1 SLSA v1 provenance", st.Type, st.PredicateType)
	}
	hexd, err := digestHex(artefactDigest)
	if err != nil {
		return Statement{}, err
	}
	matched := false
	for _, s := range st.Subject {
		if s.Digest["sha256"] == hexd {
			matched = true
		}
	}
	if !matched {
		return Statement{}, fmt.Errorf("admission: digest mismatch: the attestation's subject is not %s", artefactDigest)
	}
	if b := st.Predicate.RunDetails.Builder.ID; !p.Builders[b] {
		return Statement{}, fmt.Errorf("admission: builder %q is not a declared builder of this application", b)
	}
	if err := RepositoryAllowed(st.Predicate.BuildDefinition.ExternalParameters.Source.URI, p.Repositories); err != nil {
		return Statement{}, fmt.Errorf("admission: %w", err)
	}
	if st.Predicate.BuildDefinition.ExternalParameters.Source.Digest["gitCommit"] == "" {
		return Statement{}, fmt.Errorf("admission: provenance names no source commit")
	}
	return st, nil
}

// MarshalPublicKey encodes a public key as PEM (SubjectPublicKeyInfo).
func MarshalPublicKey(k *ecdsa.PublicKey) ([]byte, error) {
	der, err := x509.MarshalPKIXPublicKey(k)
	if err != nil {
		return nil, err
	}
	return pem.EncodeToMemory(&pem.Block{Type: "PUBLIC KEY", Bytes: der}), nil
}

// ParsePublicKey decodes a PEM ECDSA public key.
func ParsePublicKey(b []byte) (*ecdsa.PublicKey, error) {
	blk, _ := pem.Decode(b)
	if blk == nil {
		return nil, fmt.Errorf("signing public key is not PEM")
	}
	k, err := x509.ParsePKIXPublicKey(blk.Bytes)
	if err != nil {
		return nil, err
	}
	ek, ok := k.(*ecdsa.PublicKey)
	if !ok {
		return nil, fmt.Errorf("signing public key is not ECDSA")
	}
	return ek, nil
}

// KeyID is a stable id for a public key: sha256 of its DER.
func KeyID(k *ecdsa.PublicKey) (string, error) {
	der, err := x509.MarshalPKIXPublicKey(k)
	if err != nil {
		return "", err
	}
	h := crypto.SHA256.New()
	h.Write(der)
	return fmt.Sprintf("sha256:%x", h.Sum(nil)), nil
}
