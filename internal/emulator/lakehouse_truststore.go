package emulator

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
)

// JVMTruststore describes the per-instance PKCS12 truststore generated from the
// selected JDK's cacerts combined with the emulator instance Root CA (ADR-119 §5).
type JVMTruststore struct {
	Path     string
	Password string
	Alias    string
}

// BuildLakehouseJVMTruststore creates <pkiDir>/cacerts.p12 by importing the base
// JDK cacerts entries and the emulator instance caCertPath using javaHome/bin/keytool.
// Certificate verification is never disabled.
func BuildLakehouseJVMTruststore(ctx context.Context, javaHome, pkiDir, caCertPath string) (*JVMTruststore, error) {
	if javaHome == "" {
		return nil, fmt.Errorf("cannot build JVM truststore: Java home is empty")
	}
	if _, err := os.Stat(caCertPath); err != nil {
		return nil, fmt.Errorf("reading emulator CA cert %q: %w", caCertPath, err)
	}
	keytool := filepath.Join(javaHome, "bin", "keytool")
	if _, err := os.Stat(keytool); err != nil {
		return nil, fmt.Errorf("locating JDK keytool at %q: %w", keytool, err)
	}
	baseCacerts, err := locateJDKCacerts(javaHome)
	if err != nil {
		return nil, err
	}
	if err := os.MkdirAll(pkiDir, 0o755); err != nil {
		return nil, fmt.Errorf("creating PKI dir: %w", err)
	}

	pwBytes := make([]byte, 12)
	if _, err := rand.Read(pwBytes); err != nil {
		return nil, err
	}
	password := hex.EncodeToString(pwBytes)
	outPath := filepath.Join(pkiDir, "cacerts.p12")
	_ = os.Remove(outPath)

	// Convert the JDK's base cacerts into a fresh PKCS12 keystore with our per-instance password.
	if err := runKeytool(ctx, keytool,
		"-importkeystore",
		"-noprompt",
		"-srckeystore", baseCacerts,
		"-srcstorepass", "changeit",
		"-destkeystore", outPath,
		"-deststoretype", "PKCS12",
		"-deststorepass", password,
	); err != nil {
		return nil, fmt.Errorf("importing base JDK cacerts into PKCS12 truststore: %w", err)
	}

	alias := "kakt-emu-ca"
	if err := runKeytool(ctx, keytool,
		"-importcert",
		"-noprompt",
		"-trustcacerts",
		"-alias", alias,
		"-file", caCertPath,
		"-keystore", outPath,
		"-storetype", "PKCS12",
		"-storepass", password,
	); err != nil {
		return nil, fmt.Errorf("importing emulator CA into PKCS12 truststore: %w", err)
	}
	_ = os.Chmod(outPath, 0o600)

	return &JVMTruststore{
		Path:     outPath,
		Password: password,
		Alias:    alias,
	}, nil
}

// VerifyJVMTruststoreContainsAlias verifies via keytool -list that alias is present.
func VerifyJVMTruststoreContainsAlias(ctx context.Context, javaHome, storePath, password, alias string) error {
	keytool := filepath.Join(javaHome, "bin", "keytool")
	return runKeytool(ctx, keytool,
		"-list",
		"-keystore", storePath,
		"-storetype", "PKCS12",
		"-storepass", password,
		"-alias", alias,
	)
}

func locateJDKCacerts(javaHome string) (string, error) {
	for _, rel := range []string{
		filepath.Join("lib", "security", "cacerts"),
		filepath.Join("jre", "lib", "security", "cacerts"),
	} {
		p := filepath.Join(javaHome, rel)
		if info, err := os.Stat(p); err == nil && !info.IsDir() {
			return p, nil
		}
	}
	return "", fmt.Errorf("could not locate base cacerts under JAVA_HOME %q", javaHome)
}

func runKeytool(ctx context.Context, keytoolPath string, args ...string) error {
	cmd := exec.CommandContext(ctx, keytoolPath, args...)
	var stderr bytes.Buffer
	var stdout bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		msg := strings.TrimSpace(stderr.String())
		if msg == "" {
			msg = strings.TrimSpace(stdout.String())
		}
		return fmt.Errorf("keytool failed (%w): %s", err, msg)
	}
	return nil
}
