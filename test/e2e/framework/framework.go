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

package framework

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	"github.com/volcano-sh/kthena/test/e2e/utils"
)

var (
	pfForwarder        utils.PortForwarder
	metricsPFForwarder utils.PortForwarder
)

// KthenaConfig holds the configuration for installing kthena
type KthenaConfig struct {
	Namespace                 string
	WorkloadEnabled           bool
	NetworkingEnabled         bool
	GatewayAPIEnabled         bool
	InferenceExtensionEnabled bool
	ModelExpressServerAddress string
	ImageTag                  string
	ChartPath                 string

	// TokenizerEnabled deploys the kthena-tokenizer service.
	TokenizerEnabled bool
	// TokenizerMode is "sidecar" (default) or "standalone".
	TokenizerMode string
	// TokenizerImageTag overrides the tokenizer image tag.
	TokenizerImageTag string
	// TokenizerRenderCommand overrides VLLM_RENDER_COMMAND via extraEnv.
	TokenizerRenderCommand string
	// TokenizerModels maps served model names to their tokenizer sources.
	TokenizerModels map[string]string
}

// NewDefaultConfig returns a default configuration for kthena installation
// consistent with charts/kthena/values.yaml
func NewDefaultConfig() *KthenaConfig {
	_, filename, _, _ := runtime.Caller(0)
	// filename is /.../test/e2e/framework/framework.go
	dir := filepath.Dir(filename)
	// dir is /.../test/e2e/framework
	chartPath := filepath.Join(dir, "../../../charts/kthena")

	return &KthenaConfig{
		Namespace:                 "dev",
		WorkloadEnabled:           true,
		NetworkingEnabled:         true,
		GatewayAPIEnabled:         false,
		InferenceExtensionEnabled: false,
		ImageTag:                  os.Getenv("TAG"),
		ChartPath:                 chartPath,
	}
}

// InstallKthena installs kthena via helm
func InstallKthena(cfg *KthenaConfig) error {
	if cfg.ImageTag == "" {
		cfg.ImageTag = "latest"
	}

	args := []string{
		// upgrade --install is idempotent: a suite that reuses the release name
		// after an incomplete uninstall does not fail with "already exists".
		"upgrade", "--install", "kthena", cfg.ChartPath,
		"--namespace", cfg.Namespace,
		"--create-namespace",
		"--set", fmt.Sprintf("workload.enabled=%v", cfg.WorkloadEnabled),
		"--set", fmt.Sprintf("networking.enabled=%v", cfg.NetworkingEnabled),
		"--set", fmt.Sprintf("networking.kthenaRouter.gatewayAPI.enabled=%v", cfg.GatewayAPIEnabled),
		"--set", fmt.Sprintf("networking.kthenaRouter.gatewayAPI.inferenceExtension=%v", cfg.InferenceExtensionEnabled),
		"--set", fmt.Sprintf("networking.kthenaRouter.image.tag=%s", cfg.ImageTag),
		"--set", fmt.Sprintf("networking.webhook.image.tag=%s", cfg.ImageTag),
		"--set", fmt.Sprintf("workload.controllerManager.image.tag=%s", cfg.ImageTag),
		"--set", fmt.Sprintf("workload.controllerManager.downloaderImage.tag=%s", cfg.ImageTag),
		"--set", fmt.Sprintf("workload.controllerManager.runtimeImage.tag=%s", cfg.ImageTag),
	}
	if cfg.ModelExpressServerAddress != "" {
		args = append(args, "--set", fmt.Sprintf("workload.controllerManager.modelExpressServerAddress=%s", cfg.ModelExpressServerAddress))
	}

	if cfg.TokenizerEnabled {
		args = append(args,
			"--set", fmt.Sprintf("networking.kthenaRouter.tokenizerService.enabled=%v", cfg.TokenizerEnabled),
		)
		if cfg.TokenizerMode != "" {
			args = append(args,
				"--set", fmt.Sprintf("networking.kthenaRouter.tokenizerService.mode=%s", cfg.TokenizerMode),
			)
		}
		tag := cfg.TokenizerImageTag
		if tag == "" {
			tag = cfg.ImageTag
		}
		// make test-e2e-tokenizer builds and loads IMG_TOKENIZER into kind;
		// deploy exactly that image rather than the chart's default repository.
		if repo, imgTag := splitImageRef(os.Getenv("IMG_TOKENIZER")); repo != "" {
			args = append(args,
				"--set", fmt.Sprintf("networking.kthenaRouter.tokenizerService.image.repository=%s", repo),
			)
			if imgTag != "" {
				tag = imgTag
			}
		}
		args = append(args,
			"--set", fmt.Sprintf("networking.kthenaRouter.tokenizerService.image.tag=%s", tag),
		)
		if cfg.TokenizerRenderCommand != "" {
			args = append(args,
				"--set", "networking.kthenaRouter.tokenizerService.extraEnv[0].name=VLLM_RENDER_COMMAND",
				"--set", fmt.Sprintf("networking.kthenaRouter.tokenizerService.extraEnv[0].value=%s", cfg.TokenizerRenderCommand),
			)
		}
		for model, source := range cfg.TokenizerModels {
			args = append(args,
				"--set", fmt.Sprintf("networking.kthenaRouter.tokenizerService.models.%s=%s", model, source),
			)
		}
	}

	cmd := exec.Command("helm", args...)
	cmd.Stdout = os.Stdout
	cmd.Stderr = os.Stderr
	fmt.Printf("Installing kthena: %s\n", strings.Join(cmd.Args, " "))
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("failed to install kthena: %v", err)
	}

	if err := waitForKthenaDeployments(cfg); err != nil {
		return err
	}

	// Wait for auto-generated Gateway if Gateway API is enabled
	if cfg.GatewayAPIEnabled {
		fmt.Printf("Waiting for auto-generated Gateway 'default' in '%s' namespace...\n", cfg.Namespace)
		// We use a simple loop with timeout as Gateway API resources might take a moment to be created by the controller
		start := time.Now()
		timeout := 2 * time.Minute
		for {
			cmd := exec.Command("kubectl", "get", "gateway", "default", "-n", cfg.Namespace)
			if err := cmd.Run(); err == nil {
				fmt.Println("Gateway 'default' is ready")
				break
			}
			if time.Since(start) > timeout {
				return fmt.Errorf("timeout waiting for auto-generated Gateway 'default' in namespace %s", cfg.Namespace)
			}
			time.Sleep(5 * time.Second)
		}
	}

	// Setup port-forward to router service if networking is enabled
	if cfg.NetworkingEnabled {
		fmt.Println("Setting up port-forward to router service...")
		var err error
		pfForwarder, err = utils.SetupPortForward(cfg.Namespace, "kthena-router", "8080", "80")
		if err != nil {
			return fmt.Errorf("failed to setup port-forward: %v", err)
		}
		metricsPFForwarder, err = utils.SetupPortForward(cfg.Namespace, utils.RouterMetricsService, utils.RouterMetricsPort, utils.RouterMetricsPort)
		if err != nil {
			pfForwarder.Close()
			pfForwarder = nil
			return fmt.Errorf("failed to setup metrics port-forward: %v", err)
		}
		// Note: SetupPortForward already waits for the port-forward to be ready.
		// Cleanup is handled by UninstallKthena via the global pfForwarder.
	}

	return nil
}

// RestartRouterPortForwards re-establishes the suite-wide router port-forwards on their default
// local ports. Port-forwards are bound to a single pod, so tests that roll out the router must call
// this afterwards to keep later tests using the default router and metrics URLs working.
func RestartRouterPortForwards(namespace string) error {
	if pfForwarder == nil && metricsPFForwarder == nil {
		return nil
	}
	if pfForwarder != nil {
		pfForwarder.Close()
		pfForwarder = nil
	}
	if metricsPFForwarder != nil {
		metricsPFForwarder.Close()
		metricsPFForwarder = nil
	}

	var err error
	pfForwarder, err = setupPortForwardWithRetry(namespace, "kthena-router", "8080", "80")
	if err != nil {
		return fmt.Errorf("failed to re-establish router port-forward: %w", err)
	}
	metricsPFForwarder, err = setupPortForwardWithRetry(namespace, utils.RouterMetricsService, utils.RouterMetricsPort, utils.RouterMetricsPort)
	if err != nil {
		return fmt.Errorf("failed to re-establish router metrics port-forward: %w", err)
	}
	return nil
}

// setupPortForwardWithRetry retries because the closed forwarder may still be releasing the local port.
func setupPortForwardWithRetry(namespace, service, localPort, remotePort string) (utils.PortForwarder, error) {
	var lastErr error
	for range 15 {
		pf, err := utils.SetupPortForward(namespace, service, localPort, remotePort)
		if err == nil {
			return pf, nil
		}
		lastErr = err
		time.Sleep(2 * time.Second)
	}
	return nil, lastErr
}

func waitForKthenaDeployments(cfg *KthenaConfig) error {
	for _, deployment := range kthenaDeployments(cfg) {
		fmt.Printf("Waiting for deployment %s to be ready...\n", deployment)
		cmd := exec.Command(
			"kubectl", "rollout", "status", "deployment/"+deployment,
			"--namespace", cfg.Namespace,
			"--timeout=300s",
		)
		cmd.Stdout = os.Stdout
		cmd.Stderr = os.Stderr
		if err := cmd.Run(); err != nil {
			return fmt.Errorf("failed to wait for deployment %s: %w", deployment, err)
		}
	}

	return nil
}

func kthenaDeployments(cfg *KthenaConfig) []string {
	deployments := make([]string, 0, 3)
	if cfg.WorkloadEnabled {
		deployments = append(deployments, "kthena-controller-manager")
	}
	if cfg.NetworkingEnabled {
		deployments = append(deployments, "kthena-router")
	}
	if cfg.TokenizerEnabled && cfg.TokenizerMode == "standalone" {
		deployments = append(deployments, "kthena-tokenizer")
	}
	return deployments
}

// UninstallKthena uninstalls kthena via helm
func UninstallKthena(namespace string) error {
	fmt.Printf("Uninstalling kthena from namespace %s\n", namespace)

	// Kill the port-forward process if it was started
	if pfForwarder != nil {
		fmt.Println("Stopping port-forward process...")
		pfForwarder.Close()
		pfForwarder = nil
	}
	if metricsPFForwarder != nil {
		fmt.Println("Stopping metrics port-forward process...")
		metricsPFForwarder.Close()
		metricsPFForwarder = nil
	}

	// --ignore-not-found makes helm exit 0 when the release does not exist,
	// so any remaining error is a genuine failure (cluster unreachable, etc.).
	cmd := exec.Command("helm", "uninstall", "kthena", "--namespace", namespace, "--ignore-not-found")
	cmd.Stdout = os.Stdout
	cmd.Stderr = os.Stderr
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("failed to uninstall kthena from namespace %s: %w", namespace, err)
	}

	// Kill any leftover port-forward processes as a fallback
	_ = exec.Command("pkill", "-f", "kubectl port-forward.*svc/kthena-router").Run()

	return nil
}

// splitImageRef splits "registry:port/repo:tag" into repository and tag. A
// colon only separates the tag when it comes after the last slash, so a
// registry port is not mistaken for a tag. Digests are not supported.
func splitImageRef(ref string) (repo, tag string) {
	if ref == "" {
		return "", ""
	}
	slash := strings.LastIndex(ref, "/")
	if colon := strings.LastIndex(ref, ":"); colon > slash {
		return ref[:colon], ref[colon+1:]
	}
	return ref, ""
}
