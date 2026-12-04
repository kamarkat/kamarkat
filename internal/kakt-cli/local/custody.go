package local

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"strings"
	"time"

	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/tools/clientcmd"

	"github.com/kamarkat/kamarkat/internal/kakt-cli/openbao"
	"github.com/kamarkat/kamarkat/internal/platform/escrow"
)

// EnsureLocalCustody populates the file-backed box and custody escrow stores
// for a local parity instance so openbao-trust-bootstrap and pki-signed have the
// instance's recovery PGP keypair and root CA without requiring an external
// Infisical administrator session.
func EnsureLocalCustody(ctx context.Context, escrowDir, instanceName, kubeconfigPath string) error {
	if strings.TrimSpace(escrowDir) == "" || strings.TrimSpace(instanceName) == "" {
		return fmt.Errorf("ensure local custody: escrowDir and instanceName are required")
	}
	box, err := escrow.NewFileEscrow(ctx, escrowDir, instanceName, kubeconfigPath)
	if err != nil {
		return fmt.Errorf("open local box escrow: %w", err)
	}
	custody, err := escrow.NewFileEscrow(ctx, escrowDir, escrow.LocalCustodyProjectID, kubeconfigPath)
	if err != nil {
		return fmt.Errorf("open local custody escrow: %w", err)
	}
	existingID, err := box.RestoreProjectArtifact(ctx, openbao.ArtifactCustodyProjectID)
	if err != nil {
		return fmt.Errorf("read local custody project id: %w", err)
	}
	if strings.TrimSpace(existingID) == "" {
		if err := box.BackupProjectArtifact(ctx, openbao.ArtifactCustodyProjectID, escrow.LocalCustodyProjectID); err != nil {
			return fmt.Errorf("record local custody project id: %w", err)
		}
	}
	if _, err := openbao.EstablishCustody(ctx, box, custody, instanceName, time.Now()); err != nil {
		return fmt.Errorf("establish local custody artifacts: %w", err)
	}
	return nil
}

// SignLocalIntermediateForCluster signs OpenBao's issuing intermediate CSR
// using the local instance's file-backed custody root CA. Used only by the
// local parity provider where no separate human administrator runs `kakt pki
// sign-intermediate`.
func SignLocalIntermediateForCluster(ctx context.Context, kubeconfigPath, clusterName string) error {
	escrowDir, boxID := resolveLocalEscrowCoords(clusterName)
	if escrowDir == "" || boxID == "" {
		return nil
	}
	custody, err := escrow.NewFileEscrow(ctx, escrowDir, escrow.LocalCustodyProjectID, kubeconfigPath)
	if err != nil {
		return fmt.Errorf("open local custody escrow: %w", err)
	}
	rawRoot, err := custody.RestoreProjectArtifact(ctx, openbao.ArtifactRootCA)
	if err != nil {
		return fmt.Errorf("read local custody root CA: %w", err)
	}
	if strings.TrimSpace(rawRoot) == "" {
		return fmt.Errorf("local custody holds no root CA (%s) for %s", openbao.ArtifactRootCA, boxID)
	}
	var root openbao.RootCA
	if err := json.Unmarshal([]byte(rawRoot), &root); err != nil {
		return fmt.Errorf("parse local custody root CA: %w", err)
	}
	cfg, err := clientcmd.BuildConfigFromFlags("", kubeconfigPath)
	if err != nil {
		return fmt.Errorf("load kubeconfig %s for local PKI signing: %w", kubeconfigPath, err)
	}
	cs, err := kubernetes.NewForConfig(cfg)
	if err != nil {
		return fmt.Errorf("create kubernetes client for local PKI signing: %w", err)
	}
	return openbao.SignIntermediateOnBox(ctx, cs, openbao.SignOptions{
		BoxID:      boxID,
		Kubeconfig: kubeconfigPath,
		Root:       root,
		Validity:   openbao.DefaultIntermediateValidity,
		Now:        time.Now(),
		Out:        os.Stdout,
	})
}

func resolveLocalEscrowCoords(clusterName string) (escrowDir, boxID string) {
	escrowDir = strings.TrimSpace(os.Getenv(escrow.LocalEscrowDirEnv))
	boxID = strings.TrimSpace(os.Getenv("ESCROW_PROVIDER_PROJECT_ID"))
	if escrowDir != "" && boxID != "" {
		return escrowDir, boxID
	}
	states, err := ListStates()
	if err != nil {
		return escrowDir, boxID
	}
	for _, st := range states {
		if st.ClusterName == clusterName || st.MgmtClusterName == clusterName {
			if escrowDir == "" {
				escrowDir = st.EscrowDir
			}
			if boxID == "" {
				boxID = st.Name
			}
			break
		}
	}
	return escrowDir, boxID
}
