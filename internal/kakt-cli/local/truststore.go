package local

import (
	"bytes"
	"crypto/sha1"
	"crypto/x509"
	"encoding/binary"
	"encoding/pem"
	"fmt"
	"unicode/utf16"
)

const (
	jksMagic      = uint32(0xfeedfeed)
	jksVersion    = uint32(2)
	jksTagTrusted = uint32(2)
	jksWhitener   = "Mighty Aphrodite"
	// Fixed deterministic timestamp so re-running EnsureMkcertCA does not churn
	// Kubernetes ConfigMap/Secret resource versions when the CA set is unchanged.
	jksFixedTimestampMillis = int64(1700000000000)
)

// BuildJavaTruststore serializes every X.509 CERTIFICATE block from pemBundle
// into a standard Java KeyStore (JKS v2) truststore protected by password.
func BuildJavaTruststore(pemBundle []byte, password string) ([]byte, error) {
	if len(bytes.TrimSpace(pemBundle)) == 0 {
		return nil, fmt.Errorf("build java truststore: PEM bundle is empty")
	}

	var certs [][]byte
	rest := pemBundle
	for {
		var block *pem.Block
		block, rest = pem.Decode(rest)
		if block == nil {
			break
		}
		if block.Type != "CERTIFICATE" {
			continue
		}
		if _, err := x509.ParseCertificate(block.Bytes); err != nil {
			return nil, fmt.Errorf("build java truststore: parse certificate #%d: %w", len(certs)+1, err)
		}
		certs = append(certs, block.Bytes)
	}
	if len(certs) == 0 {
		return nil, fmt.Errorf("build java truststore: no X.509 certificates found in PEM bundle")
	}

	var body bytes.Buffer
	_ = binary.Write(&body, binary.BigEndian, jksMagic)
	_ = binary.Write(&body, binary.BigEndian, jksVersion)
	_ = binary.Write(&body, binary.BigEndian, uint32(len(certs)))

	for i, der := range certs {
		alias := fmt.Sprintf("kamarkat-ca-%04d", i)
		if err := writeJKSString(&body, alias); err != nil {
			return nil, err
		}
		_ = binary.Write(&body, binary.BigEndian, jksTagTrusted)
		_ = binary.Write(&body, binary.BigEndian, jksFixedTimestampMillis)
		if err := writeJKSString(&body, "X.509"); err != nil {
			return nil, err
		}
		_ = binary.Write(&body, binary.BigEndian, uint32(len(der)))
		body.Write(der)
	}

	h := sha1.New()
	for _, r := range utf16.Encode([]rune(password)) {
		var pair [2]byte
		binary.BigEndian.PutUint16(pair[:], r)
		h.Write(pair[:])
	}
	h.Write([]byte(jksWhitener))
	h.Write(body.Bytes())

	var out bytes.Buffer
	out.Write(body.Bytes())
	out.Write(h.Sum(nil))
	return out.Bytes(), nil
}

func writeJKSString(buf *bytes.Buffer, s string) error {
	if len(s) > 65535 {
		return fmt.Errorf("JKS string length %d exceeds uint16 max", len(s))
	}
	_ = binary.Write(buf, binary.BigEndian, uint16(len(s)))
	buf.WriteString(s)
	return nil
}
