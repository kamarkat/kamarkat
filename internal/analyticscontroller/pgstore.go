package analyticscontroller

import (
	"context"
	"errors"
	"fmt"
	"github.com/kamarkat/kamarkat/internal/platform/artefacttrust"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// ArtefactsDatabase is the controller's own database on analytics-cnpg: the
// platform registry's content, backed up with the cluster (ADR-123 §4).
const ArtefactsDatabase = "analytics_artefacts"

// PGStore is the cluster's analytics.ArtefactStore.
type PGStore struct {
	Pool *pgxpool.Pool
}

// OpenPGStore creates the artefacts database if absent and its tables, then
// opens a pool on it. adminURL connects to the maintenance database as the
// superuser; artefactsURL to the artefacts database.
func OpenPGStore(ctx context.Context, adminURL, artefactsURL string) (*PGStore, error) {
	conn, err := pgx.Connect(ctx, adminURL)
	if err != nil {
		return nil, fmt.Errorf("connect to analytics-cnpg: %w", err)
	}
	var exists bool
	err = conn.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM pg_database WHERE datname=$1)`, ArtefactsDatabase).Scan(&exists)
	if err == nil && !exists {
		_, err = conn.Exec(ctx, "CREATE DATABASE "+ArtefactsDatabase)
	}
	if err == nil {
		_, err = conn.Exec(ctx, "REVOKE CONNECT ON DATABASE "+ArtefactsDatabase+" FROM PUBLIC")
	}
	conn.Close(ctx)
	if err != nil {
		return nil, fmt.Errorf("create %s: %w", ArtefactsDatabase, err)
	}
	pool, err := pgxpool.New(ctx, artefactsURL)
	if err != nil {
		return nil, err
	}
	for _, s := range []string{
		`CREATE TABLE IF NOT EXISTS blobs (
			app text NOT NULL, digest text NOT NULL, data bytea NOT NULL,
			created_at timestamptz NOT NULL DEFAULT now(), PRIMARY KEY (app, digest))`,
		`CREATE TABLE IF NOT EXISTS manifests (
			app text NOT NULL, repo text NOT NULL, reference text NOT NULL, digest text NOT NULL, data bytea NOT NULL,
			created_at timestamptz NOT NULL DEFAULT now(), PRIMARY KEY (app, repo, reference))`,
	} {
		if _, err := pool.Exec(ctx, s); err != nil {
			pool.Close()
			return nil, fmt.Errorf("prepare %s: %w", ArtefactsDatabase, err)
		}
	}
	return &PGStore{Pool: pool}, nil
}

func (p *PGStore) PutBlob(ctx context.Context, app, digest string, b []byte) error {
	_, err := p.Pool.Exec(ctx, `INSERT INTO blobs (app, digest, data) VALUES ($1, $2, $3) ON CONFLICT (app, digest) DO NOTHING`, app, digest, b)
	return err
}

func (p *PGStore) Blob(ctx context.Context, app, digest string) ([]byte, error) {
	var b []byte
	err := p.Pool.QueryRow(ctx, `SELECT data FROM blobs WHERE app=$1 AND digest=$2`, app, digest).Scan(&b)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, artefacttrust.ErrArtefactNotFound
	}
	return b, err
}

func (p *PGStore) PutManifest(ctx context.Context, app, repo, reference string, b []byte) error {
	d := artefacttrust.DigestOf(b)
	tx, err := p.Pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx) //nolint:errcheck
	for _, ref := range []string{reference, d} {
		if _, err := tx.Exec(ctx, `INSERT INTO manifests (app, repo, reference, digest, data) VALUES ($1, $2, $3, $4, $5)
			ON CONFLICT (app, repo, reference) DO UPDATE SET digest=EXCLUDED.digest, data=EXCLUDED.data, created_at=now()`,
			app, repo, ref, d, b); err != nil {
			return err
		}
	}
	return tx.Commit(ctx)
}

func (p *PGStore) Manifest(ctx context.Context, app, repo, reference string) ([]byte, error) {
	var b []byte
	err := p.Pool.QueryRow(ctx, `SELECT data FROM manifests WHERE app=$1 AND repo=$2 AND reference=$3`, app, repo, reference).Scan(&b)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, artefacttrust.ErrArtefactNotFound
	}
	return b, err
}

// Sweep removes, for app, every artefact older than artefacttrust.ArtefactRetention
// that no model set names (keep holds "<repo>@<digest>"), with its attestation,
// then every blob no remaining manifest references.
func (p *PGStore) Sweep(ctx context.Context, app string, keep map[string]bool) error {
	cutoff := time.Now().Add(-artefacttrust.ArtefactRetention)
	rows, err := p.Pool.Query(ctx, `SELECT repo, digest FROM manifests WHERE app=$1 AND reference=digest AND created_at < $2`, app, cutoff)
	if err != nil {
		return err
	}
	type ref struct{ repo, digest string }
	var drop []ref
	for rows.Next() {
		var r ref
		if err := rows.Scan(&r.repo, &r.digest); err != nil {
			rows.Close()
			return err
		}
		if keep[r.repo+"@"+r.digest] {
			continue
		}
		// An attestation manifest is removed with its artefact, not by age.
		var isAttestation bool
		if err := p.Pool.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM manifests WHERE app=$1 AND repo=$2 AND digest=$3 AND reference LIKE 'sha256-%.att')`,
			app, r.repo, r.digest).Scan(&isAttestation); err != nil {
			rows.Close()
			return err
		}
		if !isAttestation {
			drop = append(drop, r)
		}
	}
	rows.Close()
	for _, r := range drop {
		tag, err := artefacttrust.AttestationTag(r.digest)
		if err != nil {
			continue
		}
		if _, err := p.Pool.Exec(ctx, `DELETE FROM manifests WHERE app=$1 AND repo=$2 AND (reference=$3 OR digest=$3
			OR digest IN (SELECT digest FROM manifests WHERE app=$1 AND repo=$2 AND reference=$4))`, app, r.repo, r.digest, tag); err != nil {
			return err
		}
	}
	_, err = p.Pool.Exec(ctx, `DELETE FROM blobs b WHERE b.app=$1 AND b.created_at < $2 AND NOT EXISTS (
		SELECT 1 FROM manifests m WHERE m.app=b.app AND position(b.digest in convert_from(m.data, 'UTF8')) > 0)`, app, cutoff)
	return err
}
