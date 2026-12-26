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
	"os"
	"strconv"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/spf13/cobra"
	"github.com/volcano-sh/kthena/client-go/clientset/versioned"
	networking "github.com/volcano-sh/kthena/pkg/apis/networking/v1alpha1"
	workload "github.com/volcano-sh/kthena/pkg/apis/workload/v1alpha1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/sets"
	"k8s.io/client-go/tools/clientcmd"
	"sigs.k8s.io/yaml"
)

var (
	outputFormat     string
	getNamespace     string
	getAllNamespaces bool
)

// getCmd represents the get command
var getCmd = &cobra.Command{
	Use:   "get",
	Short: "Display one or many resources",
	Long: `Display one or many resources.

Supported resources:
  templates              List the bundled manifest templates
  template NAME          Show one bundled manifest template
  model-servings         List ModelServing resources (alias: ms, model-serving)
  model-servers          List ModelServer resources (alias: mserver, model-server)
  model-routes           List ModelRoute resources (alias: mroute, model-route)
  autoscaling-policies   List AutoscalingPolicy resources (alias: asp, autoscaling-policy)
  model-boosters         List deprecated ModelBooster resources (alias: model-booster)

The namespace comes from -n/--namespace and falls back to the current
kubeconfig context. For cluster resources, -A/--all-namespaces lists
across every namespace and adds a NAMESPACE column. Templates are local
and ignore both flags.`,
	Example: `  # Browse and inspect bundled templates
  kthena get templates
  kthena get template deepseek-ai/DeepSeek-R1-Distill-Qwen-32B
  kthena get template deepseek-ai/DeepSeek-R1-Distill-Qwen-32B -o yaml

  # List resources in the current namespace
  kthena get model-servings
  kthena get model-servers
  kthena get model-routes
  kthena get autoscaling-policies

  # Pick a namespace or list across all namespaces
  kthena get model-servings -n production
  kthena get model-servers --all-namespaces

  # Resource aliases are accepted
  kthena get ms
  kthena get mserver
  kthena get mroute`,
}

// getTemplatesCmd represents the get templates command
var getTemplatesCmd = &cobra.Command{
	Use:   "templates",
	Short: "List available manifest templates",
	Long: `List all available manifest templates that can be used with kthena commands.

Templates are predefined combinations of kthena resources that can be
customized with your specific values.`,
	Args: cobra.NoArgs,
	Example: `  kthena get templates
  kthena get templates -o yaml`,
	RunE: runGetTemplates,
}

// getTemplateCmd represents the get template command
var getTemplateCmd = &cobra.Command{
	Use:   "template [NAME]",
	Short: "Get a specific template",
	Long: `Get a specific template by name.

Use -o yaml flag to output the template content in YAML format.`,
	Args: cobra.ExactArgs(1),
	Example: `  kthena get template deepseek-ai/DeepSeek-R1-Distill-Qwen-32B
  kthena get template deepseek-ai/DeepSeek-R1-Distill-Qwen-32B -o yaml`,
	RunE: runGetTemplate,
}

// getModelBoostersCmd represents the get model-boosters command
var getModelBoostersCmd = &cobra.Command{
	Use:     "model-boosters [NAME]",
	Aliases: []string{"model-booster"},
	Short:   "List registered models",
	Long: `List Model resources in the cluster. 

ModelBooster is deprecated in v1.1; prefer ModelServing and ModelServer.
If NAME is provided, only models containing the specified name will be displayed.`,
	Args: cobra.MaximumNArgs(1),
	Example: `  kthena get model-boosters
  kthena get model-boosters my-model
  kthena get model-boosters --all-namespaces`,
	RunE: runGetModelBoosters,
}

// getModelServingsCmd represents the get model-servings command
var getModelServingsCmd = &cobra.Command{
	Use:     "model-servings",
	Aliases: []string{"ms", "model-serving"},
	Short:   "List model serving workloads",
	Long: `List ModelServing resources in the cluster.

Columns: NAME, READY, STATUS, AGE (plus NAMESPACE with --all-namespaces).`,
	Args: cobra.NoArgs,
	Example: `  kthena get model-servings
  kthena get model-servings -n production
  kthena get model-servings --all-namespaces`,
	RunE: runGetModelServings,
}

// getAutoscalingPoliciesCmd represents the get autoscaling-policies command
var getAutoscalingPoliciesCmd = &cobra.Command{
	Use:     "autoscaling-policies",
	Aliases: []string{"asp", "autoscaling-policy"},
	Short:   "List autoscaling policies",
	Long: `List AutoscalingPolicy resources in the cluster.

Columns: NAME, AGE (plus NAMESPACE with --all-namespaces).`,
	Args: cobra.NoArgs,
	Example: `  kthena get autoscaling-policies
  kthena get autoscaling-policies -n production`,
	RunE: runGetAutoscalingPolicies,
}

func init() {
	rootCmd.AddCommand(getCmd)
	getCmd.AddCommand(getTemplatesCmd)
	getCmd.AddCommand(getTemplateCmd)
	getCmd.AddCommand(getModelBoostersCmd)
	getCmd.AddCommand(getModelServingsCmd)
	getCmd.AddCommand(getAutoscalingPoliciesCmd)
	getCmd.AddCommand(getModelRoutesCmd)
	getCmd.AddCommand(getModelServersCmd)

	// Add output format flag
	getCmd.PersistentFlags().StringVarP(&outputFormat, "output", "o", "", "Output format (yaml|json|table)")

	// Add namespace flags
	getCmd.PersistentFlags().StringVarP(&getNamespace, "namespace", "n", "", "Kubernetes namespace (default: current context namespace)")
	getCmd.PersistentFlags().BoolVarP(&getAllNamespaces, "all-namespaces", "A", false, "List resources across all namespaces")
}

func runGetTemplates(cmd *cobra.Command, args []string) error {
	templateNames, err := ListTemplates()
	if err != nil {
		return fmt.Errorf("failed to read templates: %v", err)
	}

	if len(templateNames) == 0 {
		fmt.Println("No templates found.")
		return nil
	}

	if outputFormat == "yaml" {
		var templates []ManifestInfo
		for _, templateName := range templateNames {
			manifestInfo, err := GetTemplateInfo(templateName)
			if err != nil {
				manifestInfo = ManifestInfo{
					Name:        templateName,
					Description: "No description available",
					FilePath:    fmt.Sprintf("%s.yaml", templateName),
				}
			}
			templates = append(templates, manifestInfo)
		}

		data, err := yaml.Marshal(templates)
		if err != nil {
			return fmt.Errorf("failed to marshal to YAML: %v", err)
		}
		fmt.Print(string(data))
		return nil
	}

	// Default table output
	var manifests []ManifestInfo
	for _, templateName := range templateNames {
		manifestInfo, err := GetTemplateInfo(templateName)
		if err != nil {
			manifestInfo = ManifestInfo{
				Name:        templateName,
				Description: "No description available",
				FilePath:    fmt.Sprintf("%s.yaml", templateName),
			}
		}
		manifests = append(manifests, manifestInfo)
	}

	// Print manifests in tabular format
	w := tabwriter.NewWriter(os.Stdout, 0, 0, 3, ' ', 0)
	fmt.Fprintln(w, "NAME\tDESCRIPTION")
	for _, manifest := range manifests {
		fmt.Fprintf(w, "%s\t%s\n", manifest.Name, manifest.Description)
	}

	return w.Flush()
}

func runGetTemplate(cmd *cobra.Command, args []string) error {
	templateName := args[0]

	if !TemplateExists(templateName) {
		return fmt.Errorf("template '%s' not found", templateName)
	}

	if outputFormat == "yaml" || outputFormat == "" {
		content, err := GetTemplateContent(templateName)
		if err != nil {
			return fmt.Errorf("failed to read template: %v", err)
		}
		fmt.Print(content)
		return nil
	}

	// For other output formats, show template info
	manifestInfo, err := GetTemplateInfo(templateName)
	if err != nil {
		return fmt.Errorf("failed to get template info: %v", err)
	}

	w := tabwriter.NewWriter(os.Stdout, 0, 0, 3, ' ', 0)
	fmt.Fprintln(w, "NAME\tDESCRIPTION")
	fmt.Fprintf(w, "%s\t%s\n", manifestInfo.Name, manifestInfo.Description)
	return w.Flush()
}

// newKubeConfig builds the deferred client config with kubectl's precedence:
// the KUBECONFIG path list first, then ~/.kube/config. Every CLI entry point
// that talks to the cluster should load through this one helper.
func newKubeConfig() clientcmd.ClientConfig {
	loadingRules := clientcmd.NewDefaultClientConfigLoadingRules()
	return clientcmd.NewNonInteractiveDeferredLoadingClientConfig(loadingRules, &clientcmd.ConfigOverrides{})
}

// getKthenaClient builds a kthena clientset and also returns the namespace
// from the current kubeconfig context so callers can fall back to it when
// the user hasn't passed -n/--namespace explicitly.
func getKthenaClient() (client *versioned.Clientset, contextNamespace string, err error) {
	kubeConfig := newKubeConfig()

	restConfig, err := kubeConfig.ClientConfig()
	if err != nil {
		return nil, "", fmt.Errorf("failed to load kubeconfig: %v", err)
	}

	client, err = versioned.NewForConfig(restConfig)
	if err != nil {
		return nil, "", fmt.Errorf("failed to create kthena client: %v", err)
	}

	// Namespace() falls back to "default" itself if the context has none set
	// so contextNamespace is always non empty on success
	contextNamespace, _, err = kubeConfig.Namespace()
	if err != nil {
		contextNamespace = "default"
	}

	return client, contextNamespace, nil
}

// resolveGetNamespace picks the effective namespace with kubectl's usual
// precedence: --all-namespaces wins outright, then an explicit -n/--namespace
// flag, then the current kubeconfig context's namespace.
func resolveGetNamespace(contextNamespace string) string {
	if getAllNamespaces {
		return ""
	}
	if getNamespace != "" {
		return getNamespace
	}
	return contextNamespace
}

// getModelServingStatus derives a human-readable status from ModelServing conditions.
func getModelServingStatus(conditions []metav1.Condition) string {
	for _, c := range conditions {
		if c.Type == string(workload.ModelServingAvailable) && c.Status == metav1.ConditionTrue {
			return "Available"
		}
	}
	for _, c := range conditions {
		if c.Type == string(workload.ModelServingUpdateInProgress) && c.Status == metav1.ConditionTrue {
			return "Updating"
		}
	}
	for _, c := range conditions {
		if c.Type == string(workload.ModelServingProgressing) && c.Status == metav1.ConditionTrue {
			return "Progressing"
		}
	}
	return "Unknown"
}

// getModelBoosterStatus derives a human-readable status from ModelBooster conditions.
func getModelBoosterStatus(conditions []metav1.Condition) string {
	for _, c := range conditions {
		if c.Type == string(workload.ModelStatusConditionTypeFailed) && c.Status == metav1.ConditionTrue {
			return "Failed"
		}
	}
	for _, c := range conditions {
		if c.Type == string(workload.ModelStatusConditionTypeActive) && c.Status == metav1.ConditionTrue {
			return "Active"
		}
	}
	for _, c := range conditions {
		if c.Type == string(workload.ModelStatusConditionTypeInitialized) && c.Status == metav1.ConditionTrue {
			return "Initialized"
		}
	}
	return "Unknown"
}

func runGetModelBoosters(cmd *cobra.Command, args []string) error {
	client, contextNamespace, err := getKthenaClient()
	if err != nil {
		return err
	}

	namespace := resolveGetNamespace(contextNamespace)
	ctx := context.Background()

	models, err := client.WorkloadV1alpha1().ModelBoosters(namespace).List(ctx, metav1.ListOptions{})
	if err != nil {
		return fmt.Errorf("failed to list Models: %v", err)
	}

	// Get name filter if provided
	var nameFilter string
	if len(args) > 0 {
		nameFilter = args[0]
	}

	// Count matching models first
	matchCount := 0
	for _, model := range models.Items {
		if nameFilter == "" || strings.Contains(strings.ToLower(model.Name), strings.ToLower(nameFilter)) {
			matchCount++
		}
	}

	if matchCount == 0 {
		if nameFilter != "" {
			fmt.Printf("No Models found matching '%s'.\n", nameFilter)
		} else {
			if getAllNamespaces {
				fmt.Println("No Models found across all namespaces.")
			} else {
				fmt.Printf("No Models found in namespace %s.\n", namespace)
			}
		}
		return nil
	}

	// Print header
	w := tabwriter.NewWriter(os.Stdout, 0, 0, 3, ' ', 0)
	if getAllNamespaces {
		fmt.Fprintln(w, "NAMESPACE\tNAME\tSTATUS\tAGE")
	} else {
		fmt.Fprintln(w, "NAME\tSTATUS\tAGE")
	}

	// Print matching Models
	for _, model := range models.Items {
		if nameFilter == "" || strings.Contains(strings.ToLower(model.Name), strings.ToLower(nameFilter)) {
			age := time.Since(model.CreationTimestamp.Time).Truncate(time.Second)
			status := getModelBoosterStatus(model.Status.Conditions)
			if getAllNamespaces {
				fmt.Fprintf(w, "%s\t%s\t%s\t%s\n", model.Namespace, model.Name, status, age)
			} else {
				fmt.Fprintf(w, "%s\t%s\t%s\n", model.Name, status, age)
			}
		}
	}

	return w.Flush()
}

func runGetModelServings(cmd *cobra.Command, args []string) error {
	client, contextNamespace, err := getKthenaClient()
	if err != nil {
		return err
	}

	namespace := resolveGetNamespace(contextNamespace)
	ctx := context.Background()

	modelServingList, err := client.WorkloadV1alpha1().ModelServings(namespace).List(ctx, metav1.ListOptions{})
	if err != nil {
		return fmt.Errorf("failed to list ModelServings: %v", err)
	}

	if len(modelServingList.Items) == 0 {
		if getAllNamespaces {
			fmt.Println("No ModelServings found across all namespaces.")
		} else {
			fmt.Printf("No ModelServings found in namespace %s.\n", namespace)
		}
		return nil
	}

	// Print header
	w := tabwriter.NewWriter(os.Stdout, 0, 0, 3, ' ', 0)
	if getAllNamespaces {
		fmt.Fprintln(w, "NAMESPACE\tNAME\tREADY\tSTATUS\tAGE")
	} else {
		fmt.Fprintln(w, "NAME\tREADY\tSTATUS\tAGE")
	}

	// Print ModelServings
	for _, ms := range modelServingList.Items {
		age := time.Since(ms.CreationTimestamp.Time).Truncate(time.Second)
		ready := fmt.Sprintf("%d/%d", ms.Status.AvailableReplicas, ms.Status.Replicas)
		status := getModelServingStatus(ms.Status.Conditions)
		if getAllNamespaces {
			fmt.Fprintf(w, "%s\t%s\t%s\t%s\t%s\n", ms.Namespace, ms.Name, ready, status, age)
		} else {
			fmt.Fprintf(w, "%s\t%s\t%s\t%s\n", ms.Name, ready, status, age)
		}
	}
	return w.Flush()
}

func runGetAutoscalingPolicies(cmd *cobra.Command, args []string) error {
	client, contextNamespace, err := getKthenaClient()
	if err != nil {
		return err
	}

	namespace := resolveGetNamespace(contextNamespace)
	ctx := context.Background()

	policies, err := client.WorkloadV1alpha1().AutoscalingPolicies(namespace).List(ctx, metav1.ListOptions{})
	if err != nil {
		return fmt.Errorf("failed to list AutoscalingPolicies: %v", err)
	}

	if len(policies.Items) == 0 {
		if getAllNamespaces {
			fmt.Println("No AutoscalingPolicies found across all namespaces.")
		} else {
			fmt.Printf("No AutoscalingPolicies found in namespace %s.\n", namespace)
		}
		return nil
	}

	// Print header
	w := tabwriter.NewWriter(os.Stdout, 0, 0, 3, ' ', 0)
	if getAllNamespaces {
		fmt.Fprintln(w, "NAMESPACE\tNAME\tAGE")
	} else {
		fmt.Fprintln(w, "NAME\tAGE")
	}

	// Print AutoscalingPolicies
	for _, policy := range policies.Items {
		age := time.Since(policy.CreationTimestamp.Time).Truncate(time.Second)
		if getAllNamespaces {
			fmt.Fprintf(w, "%s\t%s\t%s\n", policy.Namespace, policy.Name, age)
		} else {
			fmt.Fprintf(w, "%s\t%s\n", policy.Name, age)
		}
	}

	return w.Flush()
}

var getModelRoutesCmd = &cobra.Command{
	Use:     "model-routes",
	Aliases: []string{"mroute", "model-route"},
	Short:   "List model routes",
	Long: `List ModelRoute resources in the cluster.

Columns: NAME, MODEL, RULES, AGE (plus NAMESPACE with --all-namespaces).
MODEL is the routed model name, or the LoRA adapters when the route only
serves adapters. RULES is the number of rules in the route.`,
	Args: cobra.NoArgs,
	Example: `  kthena get model-routes
  kthena get mroute -n production
  kthena get model-routes --all-namespaces`,
	RunE: runGetModelRoutes,
}

var getModelServersCmd = &cobra.Command{
	Use:     "model-servers",
	Aliases: []string{"mserver", "model-server"},
	Short:   "List model servers",
	Long: `List ModelServer resources in the cluster.

Columns: NAME, ENGINE, PORT, AGE (plus NAMESPACE with --all-namespaces).
ENGINE is spec.inferenceEngine. PORT is the comma-separated list of distinct
ports used by the serving instances: each endpoint's port, or
spec.workloadPort.port when an endpoint omits it. Without endpoints, PORT is
spec.workloadPort.port.`,
	Args: cobra.NoArgs,
	Example: `  kthena get model-servers
  kthena get mserver -n production
  kthena get model-servers --all-namespaces`,
	RunE: runGetModelServers,
}

func runGetModelRoutes(cmd *cobra.Command, args []string) error {
	client, contextNamespace, err := getKthenaClient()
	if err != nil {
		return err
	}

	namespace := resolveGetNamespace(contextNamespace)
	ctx := context.Background()

	routes, err := client.NetworkingV1alpha1().ModelRoutes(namespace).List(ctx, metav1.ListOptions{})
	if err != nil {
		return fmt.Errorf("failed to list ModelRoutes: %v", err)
	}

	if len(routes.Items) == 0 {
		if getAllNamespaces {
			fmt.Println("No ModelRoutes found across all namespaces.")
		} else {
			fmt.Printf("No ModelRoutes found in namespace %s.\n", namespace)
		}
		return nil
	}

	w := tabwriter.NewWriter(os.Stdout, 0, 0, 3, ' ', 0)
	if getAllNamespaces {
		fmt.Fprintln(w, "NAMESPACE\tNAME\tMODEL\tRULES\tAGE")
	} else {
		fmt.Fprintln(w, "NAME\tMODEL\tRULES\tAGE")
	}

	for _, route := range routes.Items {
		age := time.Since(route.CreationTimestamp.Time).Truncate(time.Second)
		model := route.Spec.ModelName
		if model == "" {
			if len(route.Spec.LoraAdapters) > 0 {
				model = strings.Join(route.Spec.LoraAdapters, ",")
			} else {
				model = "<lora>"
			}
		}
		rules := len(route.Spec.Rules)
		if getAllNamespaces {
			fmt.Fprintf(w, "%s\t%s\t%s\t%d\t%s\n", route.Namespace, route.Name, model, rules, age)
		} else {
			fmt.Fprintf(w, "%s\t%s\t%d\t%s\n", route.Name, model, rules, age)
		}
	}

	return w.Flush()
}

func runGetModelServers(cmd *cobra.Command, args []string) error {
	client, contextNamespace, err := getKthenaClient()
	if err != nil {
		return err
	}

	namespace := resolveGetNamespace(contextNamespace)
	ctx := context.Background()

	servers, err := client.NetworkingV1alpha1().ModelServers(namespace).List(ctx, metav1.ListOptions{})
	if err != nil {
		return fmt.Errorf("failed to list ModelServers: %v", err)
	}

	if len(servers.Items) == 0 {
		if getAllNamespaces {
			fmt.Println("No ModelServers found across all namespaces.")
		} else {
			fmt.Printf("No ModelServers found in namespace %s.\n", namespace)
		}
		return nil
	}

	w := tabwriter.NewWriter(os.Stdout, 0, 0, 3, ' ', 0)
	if getAllNamespaces {
		fmt.Fprintln(w, "NAMESPACE\tNAME\tENGINE\tPORT\tAGE")
	} else {
		fmt.Fprintln(w, "NAME\tENGINE\tPORT\tAGE")
	}

	for _, server := range servers.Items {
		age := time.Since(server.CreationTimestamp.Time).Truncate(time.Second)
		engine := string(server.Spec.InferenceEngine)
		ports := modelServerPorts(server.Spec)
		if getAllNamespaces {
			fmt.Fprintf(w, "%s\t%s\t%s\t%s\t%s\n", server.Namespace, server.Name, engine, ports, age)
		} else {
			fmt.Fprintf(w, "%s\t%s\t%s\t%s\n", server.Name, engine, ports, age)
		}
	}

	return w.Flush()
}

func modelServerPorts(spec networking.ModelServerSpec) string {
	defaultPort := spec.WorkloadPort.Port
	if len(spec.Endpoints) == 0 {
		return strconv.FormatInt(int64(defaultPort), 10)
	}

	ports := sets.New[int32]()
	for _, endpoint := range spec.Endpoints {
		port := defaultPort
		if endpoint.Port != nil {
			port = *endpoint.Port
		}
		ports.Insert(port)
	}

	formatted := make([]string, 0, len(ports))
	for _, port := range sets.List(ports) {
		formatted = append(formatted, strconv.FormatInt(int64(port), 10))
	}
	return strings.Join(formatted, ",")
}
