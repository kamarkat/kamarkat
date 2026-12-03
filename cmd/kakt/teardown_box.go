package main

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/spf13/cobra"
	"gopkg.in/yaml.v3"

	"github.com/kamarkat/kamarkat/internal/kakt-cli/constants"
	"github.com/kamarkat/kamarkat/internal/kakt-cli/hubaccess"
	"github.com/kamarkat/kamarkat/internal/kakt-cli/teardown"
	"github.com/kamarkat/kamarkat/internal/platform/escrow"
	"github.com/kamarkat/kamarkat/internal/platform/objectstore"
)

// boxCluster is one cluster a box declares, and the region its buckets are in.
type boxCluster struct {
	Name    string
	Region  string
	Managed bool
}

func newTeardownBoxCmd() *cobra.Command {
	var gitopsDir, box string
	var confirm, infraOnly bool
	var timeout time.Duration
	cmd := &cobra.Command{
		Use:   "box",
		Short: "Destroy a whole box: its managed clusters, then its management cluster, then its buckets",
		Long: `Destroy everything a box runs in your cloud account, in one command.

  1. Every managed cluster the repository declares, through the management cluster.
  2. The management cluster.
  3. The box's buckets, emptied and deleted in the region each one is in: the
     backup bucket (every cluster's database archive) and each cluster's log bucket.
  4. A final check that nothing is left: no provider resource attributed to any
     of the box's clusters, none of its buckets, none of its DNS records.

Run it in the box's GitOps repository. It asks for nothing the repository
already declares, and --box must repeat the box id as typed confirmation.

NOT REVERSIBLE. The backup bucket holds the box's only database backups. If
the cluster teardown does not complete, the buckets are left untouched, so a
failed run never leaves a box with infrastructure but no backups.

What stays: your GitOps repository and your escrow, which are yours to delete.`,
		SilenceUsage: true,
		RunE: func(cmd *cobra.Command, _ []string) error {
			return runTeardownBox(cmd.Context(), gitopsDir, box, confirm, infraOnly, timeout)
		},
	}
	f := cmd.Flags()
	f.StringVar(&gitopsDir, "gitops-dir", ".", "the box's GitOps repository")
	f.StringVar(&box, "box", "", "the box id, repeated as confirmation (required)")
	f.BoolVar(&confirm, "confirm", false, "confirm destroying the box (required)")
	f.BoolVar(&infraOnly, "infrastructure-only", false,
		"the management cluster's API cannot be reached: delete the clusters' provider resources directly")
	f.DurationVar(&timeout, "timeout", 30*time.Minute, "how long to wait for each managed cluster's own deletion")
	_ = cmd.MarkFlagRequired("box")
	return cmd
}

func runTeardownBox(ctx context.Context, gitopsDir, box string, confirm, infraOnly bool, timeout time.Duration) error {
	coords, err := hubaccess.Declaration(gitopsDir, "")
	if err != nil {
		return err
	}
	if box != coords.BoxID {
		return fmt.Errorf("--box %q is not this repository's box (%s): repeat the box id exactly to confirm", box, coords.BoxID)
	}
	if !confirm {
		return fmt.Errorf("destroying a box requires --confirm")
	}
	clusters, err := declaredBoxClusters(gitopsDir, coords.ClusterName)
	if err != nil {
		return err
	}

	// Everything the box needs to be destroyed is read BEFORE anything is: the
	// escrow persists, but a run that stops half way must not need what it removed.
	access, err := hubaccess.Open(ctx, coords)
	if err != nil {
		return err
	}
	boxScope := hubaccess.Identity{BoxID: coords.BoxID, ClusterName: coords.BoxID}
	token, err := access.Provider(ctx, hubaccess.Identity{BoxID: coords.BoxID, ClusterName: coords.ClusterName}, constants.ProviderHetzner)
	if err != nil {
		return err
	}
	s3cred, err := access.Artifact(ctx, boxScope, escrow.ArtifactBackupStoreCredential)
	if err != nil {
		return err
	}
	keys := escrow.ParseFields(s3cred)
	accessKey, secretKey := keys[escrow.FieldAccessKeyID], keys[escrow.FieldSecretAccessKey]
	dnsOwner, dnsZone, _ := teardown.DeclaredDNSOwnership(gitopsDir, coords.ClusterName)

	buckets := []string{objectstore.BackupBucket(coords.BoxID)}
	for _, c := range clusters {
		buckets = append(buckets, objectstore.LogsBucket(c.Name))
	}
	mgmt := clusters[len(clusters)-1]

	fmt.Printf("Destroying box %s\n", coords.BoxID)
	for _, c := range clusters {
		kind := "management cluster"
		if c.Managed {
			kind = "managed cluster"
		}
		fmt.Printf("  %-18s %s (%s)\n", kind, c.Name, c.Region)
	}
	fmt.Printf("  %-18s %s\n", "buckets", strings.Join(buckets, ", "))
	if dnsZone != "" {
		fmt.Printf("  %-18s records owned by %s in %s\n", "DNS", dnsOwner, dnsZone)
	}
	fmt.Println()

	// ── 1 and 2: the clusters, managed first, through the existing teardown ──
	var managed []string
	for _, c := range clusters {
		if c.Managed {
			managed = append(managed, c.Name)
		}
	}
	opts := teardownOptions{ClusterName: mgmt.Name, GitopsDir: gitopsDir, Timeout: timeout, Force: true}
	if infraOnly {
		opts.InfraOnly = strings.Join(append(append([]string{}, managed...), mgmt.Name), ",")
	} else {
		opts.Destroy = strings.Join(managed, ",")
	}
	orchestrator, err := executeTeardown(ctx, opts)
	if err != nil {
		return fmt.Errorf("%w\n\nThe box's buckets were NOT touched: its backups stay until its "+
			"clusters are gone. Fix the cause and run this again", err)
	}

	// ── 3: the buckets, each in the region it is actually in ────────────────
	if accessKey == "" || secretKey == "" {
		return fmt.Errorf("the escrow holds no object-storage credential, so the buckets %s cannot be "+
			"deleted; enrol it with `kakt escrow enroll-store-credential` and run this again", strings.Join(buckets, ", "))
	}
	var bucketErrs []string
	for i, b := range buckets {
		region := mgmt.Region
		if i > 0 {
			region = clusters[i-1].Region
		}
		client, at, err := findBucket(ctx, b, region, accessKey, secretKey)
		if err != nil {
			bucketErrs = append(bucketErrs, err.Error())
			continue
		}
		if client == nil {
			fmt.Printf("[teardown] bucket %s does not exist; nothing to delete\n", b)
			continue
		}
		n, err := client.EmptyAndRemoveBucket(ctx, b)
		if err != nil {
			bucketErrs = append(bucketErrs, err.Error())
			continue
		}
		fmt.Printf("[teardown] ✓ deleted bucket %s in %s (%d object versions)\n", b, at, n)
	}

	// ── 4: nothing remains ──────────────────────────────────────────────────
	var remains []string
	remains = append(remains, bucketErrs...)
	inv, err := teardown.ProviderInventory(ctx, token, orchestrator.OwnershipKeys())
	if err != nil {
		remains = append(remains, "the provider could not be read to confirm nothing remains: "+err.Error())
	} else {
		for _, a := range inv.Eligible() {
			remains = append(remains, fmt.Sprintf("provider %s %s (id %d)", a.Kind, a.Name, a.ID))
		}
	}
	for _, b := range buckets {
		client, at, err := findBucket(ctx, b, mgmt.Region, accessKey, secretKey)
		switch {
		case err != nil:
			remains = append(remains, "bucket "+b+" could not be checked: "+err.Error())
		case client != nil:
			remains = append(remains, "bucket "+b+" still exists in "+at)
		}
	}
	if dnsZone != "" && dnsOwner != "" {
		names, err := teardown.OwnedDNSRecords(ctx, teardown.DNSToken(token), dnsZone, dnsOwner)
		if err != nil {
			remains = append(remains, "DNS records could not be checked: "+err.Error())
		}
		for _, n := range names {
			remains = append(remains, "DNS record "+n+"."+dnsZone)
		}
	}
	if len(remains) > 0 {
		sort.Strings(remains)
		return fmt.Errorf("box %s is NOT fully destroyed. Remaining:\n  - %s", coords.BoxID, strings.Join(remains, "\n  - "))
	}
	fmt.Printf("\n✓ Box %s destroyed. Verified: no provider resource of its %d cluster(s), none of its %d bucket(s) "+
		"and no DNS record it owned remains.\n  Your GitOps repository and your escrow are kept; delete them when you no longer need them.\n",
		coords.BoxID, len(clusters), len(buckets))
	return nil
}

// declaredBoxClusters lists the clusters a repository declares, managed ones
// first and the management cluster last, with the region each runs in.
func declaredBoxClusters(gitopsDir, mgmt string) ([]boxCluster, error) {
	files, err := filepath.Glob(filepath.Join(gitopsDir, "registry", "clusters", "*", "values.yaml"))
	if err != nil {
		return nil, err
	}
	var managed []boxCluster
	var management *boxCluster
	for _, f := range files {
		raw, err := os.ReadFile(f)
		if err != nil {
			return nil, err
		}
		var v struct {
			Region          string `yaml:"region"`
			EnvironmentSlug string `yaml:"environmentSlug"`
		}
		if err := yaml.Unmarshal(raw, &v); err != nil {
			return nil, fmt.Errorf("%s: %w", f, err)
		}
		c := boxCluster{Name: filepath.Base(filepath.Dir(f)), Region: v.Region, Managed: v.EnvironmentSlug != ""}
		if c.Name == mgmt {
			management = &c
		} else if c.Managed {
			managed = append(managed, c)
		}
	}
	if management == nil {
		return nil, fmt.Errorf("the repository does not declare management cluster %s", mgmt)
	}
	for i := range managed {
		if managed[i].Region == "" {
			managed[i].Region = management.Region
		}
	}
	sort.Slice(managed, func(i, j int) bool { return managed[i].Name < managed[j].Name })
	return append(managed, *management), nil
}

// findBucket returns a client for the region bucket is in, trying the declared
// region first. A nil client with no error means the bucket exists nowhere.
func findBucket(ctx context.Context, bucket, region, accessKey, secretKey string) (*objectstore.Client, string, error) {
	tried := map[string]bool{}
	for _, r := range append([]string{region}, objectstore.Regions...) {
		if r == "" || tried[r] {
			continue
		}
		tried[r] = true
		c, err := objectstore.New(objectstore.Endpoint(r), r, accessKey, secretKey)
		if err != nil {
			return nil, "", err
		}
		ok, err := c.BucketExists(ctx, bucket)
		if err != nil {
			return nil, "", err
		}
		if ok {
			return c, r, nil
		}
	}
	return nil, "", nil
}
