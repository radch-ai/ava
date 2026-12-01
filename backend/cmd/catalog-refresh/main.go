// catalog-refresh is the repository-maintenance command behind
// `just refresh-catalog`: it resolves the curated manifest against the
// official registry and regenerates the committed featured snapshot.
// It is never shipped inside the ava binary.
package main

import (
	"context"
	"flag"
	"fmt"
	"io"
	"os"

	"github.com/radch-ai/ava/backend/internal/api/catalog"
)

func main() {
	os.Exit(run(os.Args[1:], os.Stderr))
}

func run(args []string, errOut io.Writer) int {
	fs := flag.NewFlagSet("catalog-refresh", flag.ContinueOnError)
	fs.SetOutput(errOut)
	manifest := fs.String("manifest", "", "path to featured.json (required)")
	output := fs.String("output", "", "path to the generated featured.snapshot.json (required)")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	if *manifest == "" || *output == "" {
		_, _ = fmt.Fprintln(errOut, "catalog-refresh: -manifest and -output are required")
		return 2
	}
	if err := catalog.Refresh(context.Background(), catalog.RefreshOptions{
		BaseURL:      catalog.DefaultBaseURL,
		ManifestPath: *manifest,
		OutputPath:   *output,
	}); err != nil {
		_, _ = fmt.Fprintf(errOut, "catalog-refresh: %v\n", err)
		return 1
	}
	return 0
}
