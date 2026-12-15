/*
Copyright The Volcano Authors.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package cmd

import (
	"context"
	"fmt"
	"io"
	"os"

	"github.com/spf13/cobra"
	"github.com/volcano-sh/kthena/client-go/clientset/versioned"
	"github.com/volcano-sh/kthena/pkg/model-booster-controller/migrate"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

var (
	migrateFile               string
	migrateOutput             string
	migrateNamespace          string
	migrateDryRun             bool
	migrateDeleteModelBooster bool
)

var migrateCmd = &cobra.Command{
	Use:   "migrate",
	Short: "Migrate deprecated Kthena resources",
	Long: `Migrate deprecated Kthena resources to their supported replacements.

Use "kthena migrate model-booster" to convert ModelBooster YAML manifests into
standalone ModelServing, ModelServer, and ModelRoute manifests, or to detach
live cluster child resources from a running ModelBooster without restarting pods.`,
}

var migrateModelBoosterCmd = &cobra.Command{
	Use:     "model-booster [NAME]",
	Aliases: []string{"model-boosters"},
	Short:   "Migrate a ModelBooster to ModelServing, ModelServer, and ModelRoute",
	Long: `Migrate a deprecated ModelBooster resource to standalone ModelServing,
ModelServer, and ModelRoute resources.

Two migration modes are supported:
  1. Offline manifest conversion (-f/--file):
     Converts one or more ModelBooster YAML manifests into standalone
     ModelServing, ModelServer, and ModelRoute manifests without ModelBooster
     ownerReferences or controller labels.

  2. Live cluster detachment (NAME):
     Safely removes ModelBooster ownerReferences and controller ownership labels
     from the generated ModelServing, ModelServer, and ModelRoute resources
     without modifying workload specs or restarting inference pods.

Examples:
  # Convert a local ModelBooster YAML file to standalone manifests
  kthena migrate model-booster -f examples/model-booster/Qwen2.5-0.5B-Instruct.yaml -o migrated.yaml

  # Preview live detachment of an existing cluster ModelBooster
  kthena migrate model-booster my-model -n default --dry-run

  # Detach child resources in place and keep the ModelBooster until verified
  kthena migrate model-booster my-model -n default

  # Detach child resources and delete the ModelBooster with orphan propagation
  kthena migrate model-booster my-model -n default --delete-model-booster`,
	Args: cobra.MaximumNArgs(1),
	RunE: runMigrateModelBooster,
}

func init() {
	rootCmd.AddCommand(migrateCmd)
	migrateCmd.AddCommand(migrateModelBoosterCmd)

	migrateModelBoosterCmd.Flags().StringVarP(&migrateFile, "file", "f", "", "Path to a ModelBooster YAML file to convert offline (use '-' for stdin)")
	migrateModelBoosterCmd.Flags().StringVarP(&migrateOutput, "output", "o", "", "Output file path for offline conversion (defaults to stdout)")
	migrateModelBoosterCmd.Flags().StringVarP(&migrateNamespace, "namespace", "n", "", "Kubernetes namespace for live migration (default: current context namespace)")
	migrateModelBoosterCmd.Flags().BoolVar(&migrateDryRun, "dry-run", false, "Preview live detachment actions without modifying cluster resources")
	migrateModelBoosterCmd.Flags().BoolVar(&migrateDeleteModelBooster, "delete-model-booster", false, "Delete the ModelBooster with orphan propagation after detaching all child resources")
}

func runMigrateModelBooster(cmd *cobra.Command, args []string) error {
	if migrateFile != "" && len(args) > 0 {
		return fmt.Errorf("cannot specify both --file and a ModelBooster name")
	}
	if migrateFile == "" && len(args) == 0 {
		return fmt.Errorf("specify either --file for offline conversion or a ModelBooster NAME for live migration")
	}
	if migrateFile != "" {
		if migrateDeleteModelBooster {
			return fmt.Errorf("--delete-model-booster cannot be used with --file")
		}
		return runMigrateModelBoosterFile(cmd, migrateFile, migrateOutput)
	}
	if migrateOutput != "" {
		return fmt.Errorf("--output can only be used with --file")
	}

	client, contextNamespace, err := getKthenaClient()
	if err != nil {
		return err
	}
	ns := migrateNamespace
	if ns == "" {
		ns = contextNamespace
	}
	if ns == "" {
		ns = metav1.NamespaceDefault
	}
	return runMigrateModelBoosterCluster(cmd.Context(), client, cmd.OutOrStdout(), ns, args[0], migrate.DetachOptions{
		DryRun:             migrateDryRun,
		DeleteModelBooster: migrateDeleteModelBooster,
	})
}

func runMigrateModelBoosterFile(cmd *cobra.Command, inputPath, outputPath string) error {
	var input []byte
	var err error
	if inputPath == "-" {
		input, err = io.ReadAll(cmd.InOrStdin())
	} else {
		input, err = os.ReadFile(inputPath)
	}
	if err != nil {
		return fmt.Errorf("failed to read input %q: %w", inputPath, err)
	}

	output, err := migrate.ConvertYAML(input)
	if err != nil {
		return err
	}

	if outputPath != "" {
		if err := os.WriteFile(outputPath, output, 0o600); err != nil {
			return fmt.Errorf("failed to write output %q: %w", outputPath, err)
		}
		_, _ = fmt.Fprintf(cmd.OutOrStdout(), "Wrote migrated manifests to %s\n", outputPath)
		return nil
	}

	_, err = cmd.OutOrStdout().Write(output)
	return err
}

func runMigrateModelBoosterCluster(ctx context.Context, client versioned.Interface, out io.Writer, namespace, name string, opts migrate.DetachOptions) error {
	if ctx == nil {
		ctx = context.Background()
	}
	result, err := migrate.DetachModelBooster(ctx, client, namespace, name, opts)
	if err != nil {
		return err
	}
	for _, action := range result.Actions {
		_, _ = fmt.Fprintf(out, "%s/%s (namespace %s): %s\n", action.Kind, action.Name, action.Namespace, action.Status)
	}
	if !opts.DryRun && !opts.DeleteModelBooster {
		_, _ = fmt.Fprintf(out, "\nNext step: verify the workload and remove the ModelBooster safely with:\n  kubectl delete modelbooster %s -n %s --cascade=orphan\n", name, namespace)
	}
	return nil
}
