package main

import (
	"encoding/json"
	"fmt"
	"os"

	"github.com/spf13/cobra"

	"github.com/kamarkat/kamarkat/internal/emulator"
	"github.com/kamarkat/kamarkat/internal/platform/analytics"
)

func newEmuAnalyticsCmd() *cobra.Command {
	c := &cobra.Command{Use: "analytics", Short: "Analytics capability helpers (ADR-123)"}
	c.AddCommand(newEmuAnalyticsPublishCmd())
	return c
}

// newEmuAnalyticsPublishCmd runs inside a declared builder workload: its
// registry, signing endpoint and token come from the workload's variables.
func newEmuAnalyticsPublishCmd() *cobra.Command {
	var r analytics.PublishRequest
	c := &cobra.Command{
		Use:   "publish --dir <src> --repository <name> --source-uri <https://host/org/repo> --commit <sha>",
		Short: "Pack an analytics artefact deterministically, push it, and sign its provenance as this builder workload",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			r.Registry = os.Getenv(emulator.EnvAnalyticsRegistry)
			r.SigningURL = os.Getenv(emulator.EnvAnalyticsSigningURL)
			r.TokenFile = os.Getenv(emulator.EnvAnalyticsSigningTokenFile)
			if r.Registry == "" || r.SigningURL == "" || r.TokenFile == "" {
				return fmt.Errorf("%s, %s and %s are not set: run this inside a declared analytics builder workload", emulator.EnvAnalyticsRegistry, emulator.EnvAnalyticsSigningURL, emulator.EnvAnalyticsSigningTokenFile)
			}
			res, err := analytics.Publish(cmd.Context(), r)
			if err != nil {
				return err
			}
			b, _ := json.MarshalIndent(res, "", "  ")
			fmt.Println(string(b))
			return nil
		},
	}
	c.Flags().StringVar(&r.Dir, "dir", "", "Source directory holding dbt/ and cube/")
	c.Flags().StringVar(&r.Repository, "repository", "", "Repository in the emulator's registry")
	c.Flags().StringVar(&r.SourceURI, "source-uri", "", "Source repository the artefact was built from")
	c.Flags().StringVar(&r.GitCommit, "commit", "", "Source commit")
	return c
}
