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

package webhook

import (
	"context"
	"crypto/tls"
	"fmt"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"time"

	"golang.org/x/net/http/httpguts"
	admissionv1 "k8s.io/api/admission/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/sets"
	"k8s.io/apimachinery/pkg/util/validation"
	"k8s.io/apimachinery/pkg/util/validation/field"
	"k8s.io/client-go/kubernetes"
	"k8s.io/klog/v2"

	networkingv1alpha1 "github.com/volcano-sh/kthena/pkg/apis/networking/v1alpha1"
	"github.com/volcano-sh/kthena/pkg/kthena-router/common"
	"github.com/volcano-sh/kthena/pkg/kthena-router/scheduler/plugins"
)

const timeout = 30 * time.Second

// KthenaRouterValidator handles validation of ModelRoute and ModelServer resources.
type KthenaRouterValidator struct {
	httpServer *http.Server
	kubeClient kubernetes.Interface
}

// NewKthenaRouterValidator creates a new KthenaRouterValidator.
func NewKthenaRouterValidator(kubeClient kubernetes.Interface, port int) *KthenaRouterValidator {
	server := &http.Server{
		Addr:         fmt.Sprintf(":%d", port),
		ReadTimeout:  timeout,
		WriteTimeout: timeout,
		TLSConfig: &tls.Config{
			MinVersion: tls.VersionTLS12,
		},
	}

	return &KthenaRouterValidator{
		httpServer: server,
		kubeClient: kubeClient,
	}
}

func (v *KthenaRouterValidator) Run(ctx context.Context, tlsCertFile, tlsPrivateKey string) {
	mux := http.NewServeMux()
	mux.HandleFunc("/validate/modelroute", v.HandleModelRoute)
	mux.HandleFunc("/validate/modelserver", v.HandleModelServer)
	mux.HandleFunc("/validate/externalmodelprovider", v.HandleExternalModelProvider)
	mux.HandleFunc("/validate/schedulerprofile", v.HandleSchedulerProfile)
	mux.HandleFunc("/healthz", func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		if _, err := w.Write([]byte("ok")); err != nil {
			klog.Errorf("failed to write health check response: %v", err)
		}
	})
	v.httpServer.Handler = mux

	// Start server
	klog.Infof("Starting webhook server on %s", v.httpServer.Addr)
	go func() {
		if err := v.httpServer.ListenAndServeTLS(tlsCertFile, tlsPrivateKey); err != nil && err != http.ErrServerClosed {
			klog.Fatalf("failed to listen and serve validating webhook: %v", err)
		}
	}()

	// shutdown gracefully shuts down the server
	<-ctx.Done()
	v.shutdown()
}

// HandleModelRoute handles admission requests for ModelRoute resources
func (v *KthenaRouterValidator) HandleModelRoute(w http.ResponseWriter, r *http.Request) {
	// Parse the admission request
	admissionReview, modelRoute, err := ParseModelRouteFromRequest(r)
	if err != nil {
		klog.Errorf("Failed to parse admission request: %v", err)
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}

	// Validate the ModelRoute
	allowed, reason := ValidateModelRoute(modelRoute)

	// Create the admission response
	admissionResponse := admissionv1.AdmissionResponse{
		Allowed: allowed,
		UID:     admissionReview.Request.UID,
	}

	if !allowed {
		admissionResponse.Result = &metav1.Status{
			Message: reason,
		}
	}

	// Create the admission review response
	admissionReview.Response = &admissionResponse

	// Send the response
	if err := SendAdmissionResponse(w, admissionReview); err != nil {
		klog.Errorf("Failed to send admission response: %v", err)
		http.Error(w, fmt.Sprintf("could not send response: %v", err), http.StatusInternalServerError)
		return
	}
}

// HandleModelServer handles admission requests for ModelServer resources
func (v *KthenaRouterValidator) HandleModelServer(w http.ResponseWriter, r *http.Request) {
	// Parse the admission request
	admissionReview, modelServer, err := ParseModelServerFromRequest(r)
	if err != nil {
		klog.Errorf("Failed to parse admission request: %v", err)
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}

	// Validate the ModelServer
	allowed, reason := ValidateModelServer(modelServer)

	// Create the admission response
	admissionResponse := admissionv1.AdmissionResponse{
		Allowed: allowed,
		UID:     admissionReview.Request.UID,
	}

	if !allowed {
		admissionResponse.Result = &metav1.Status{
			Message: reason,
		}
	}

	// Create the admission review response
	admissionReview.Response = &admissionResponse

	// Send the response
	if err := SendAdmissionResponse(w, admissionReview); err != nil {
		klog.Errorf("Failed to send admission response: %v", err)
		http.Error(w, fmt.Sprintf("could not send response: %v", err), http.StatusInternalServerError)
		return
	}
}

// HandleExternalModelProvider handles admission requests for ExternalModelProvider resources
func (v *KthenaRouterValidator) HandleExternalModelProvider(w http.ResponseWriter, r *http.Request) {
	// Parse the admission request
	admissionReview, provider, err := ParseExternalModelProviderFromRequest(r)
	if err != nil {
		klog.Errorf("Failed to parse admission request: %v", err)
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}

	// Validate the ExternalModelProvider
	allowed, reason := ValidateExternalModelProvider(provider)

	// Create the admission response
	admissionResponse := admissionv1.AdmissionResponse{
		Allowed: allowed,
		UID:     admissionReview.Request.UID,
	}

	if !allowed {
		admissionResponse.Result = &metav1.Status{
			Message: reason,
		}
	}

	// Create the admission review response
	admissionReview.Response = &admissionResponse

	// Send the response
	if err := SendAdmissionResponse(w, admissionReview); err != nil {
		klog.Errorf("Failed to send admission response: %v", err)
		http.Error(w, fmt.Sprintf("could not send response: %v", err), http.StatusInternalServerError)
		return
	}
}

// ValidateModelRoute validates the ModelRoute resource. It is shared between
// the admission webhook and the file-based resource source.
func ValidateModelRoute(modelRoute *networkingv1alpha1.ModelRoute) (bool, string) {
	var allErrs field.ErrorList
	specField := field.NewPath("spec")

	if modelRoute.Spec.ModelName == "" && len(modelRoute.Spec.LoraAdapters) == 0 {
		allErrs = append(allErrs, field.Required(specField, "either modelName or loraAdapters must be specified"))
	}

	for i, lora := range modelRoute.Spec.LoraAdapters {
		if lora == "" {
			allErrs = append(allErrs, field.Invalid(specField.Child("loraAdapters").Index(i), lora, "lora adapter name cannot be an empty string"))
		}
	}

	rulesField := specField.Child("rules")
	for i, rule := range modelRoute.Spec.Rules {
		if rule == nil {
			allErrs = append(allErrs, field.Invalid(rulesField.Index(i), rule, "rule must not be nil"))
			continue
		}
		ruleField := rulesField.Index(i)
		if len(rule.TargetModels) == 0 {
			allErrs = append(allErrs, field.Required(ruleField.Child("targetModels"), "each rule must have at least one target model"))
			continue
		}
		totalWeight := uint32(0)
		for j, targetModel := range rule.TargetModels {
			targetModelField := ruleField.Child("targetModels").Index(j)
			if targetModel == nil {
				allErrs = append(allErrs, field.Invalid(targetModelField, targetModel, "target model must not be nil"))
				continue
			}
			hasModelServer := targetModel.ModelServerName != ""
			hasExternalProvider := targetModel.ExternalModelProviderName != ""
			if hasModelServer == hasExternalProvider {
				allErrs = append(allErrs, field.Invalid(
					targetModelField,
					fmt.Sprintf("%s/%s", targetModel.ModelServerName, targetModel.ExternalModelProviderName),
					"exactly one of modelServerName or externalModelProviderName must be set",
				))
			}
			if hasExternalProvider && len(modelRoute.Spec.LoraAdapters) > 0 {
				allErrs = append(allErrs, field.Invalid(targetModelField.Child("externalModelProviderName"), targetModel.ExternalModelProviderName, "lora routes must target modelServerName"))
			}
			if targetModel.Weight != nil {
				totalWeight += *targetModel.Weight
			} else {
				totalWeight += 100
			}
		}
		if totalWeight == 0 {
			allErrs = append(allErrs, field.Invalid(ruleField.Child("targetModels"), totalWeight, "total weight must be greater than zero"))
		}
		if rule.ModelMatch != nil {
			for key, sm := range rule.ModelMatch.Headers {
				if sm != nil && sm.Regex != nil {
					if _, err := regexp.Compile(*sm.Regex); err != nil {
						allErrs = append(allErrs, field.Invalid(ruleField.Child("modelMatch").Child("headers").Key(key).Child("regex"), *sm.Regex, err.Error()))
					}
				}
			}
			if rule.ModelMatch.Uri != nil && rule.ModelMatch.Uri.Regex != nil {
				if _, err := regexp.Compile(*rule.ModelMatch.Uri.Regex); err != nil {
					allErrs = append(allErrs, field.Invalid(ruleField.Child("modelMatch").Child("uri").Child("regex"), *rule.ModelMatch.Uri.Regex, err.Error()))
				}
			}
		}
	}

	if len(allErrs) > 0 {
		var messages []string
		for _, err := range allErrs {
			messages = append(messages, fmt.Sprintf("  - %s", err.Error()))
		}
		return false, fmt.Sprintf("validation failed:\n%s", strings.Join(messages, "\n"))
	}
	return true, ""
}

func validateSessionSticky(ss *networkingv1alpha1.SessionSticky, ssField *field.Path) field.ErrorList {
	var allErrs field.ErrorList
	if ss == nil {
		return allErrs
	}
	if len(ss.Sources) == 0 {
		allErrs = append(allErrs, field.Required(ssField.Child("sources"), "sources must be non-empty when sessionSticky is set"))
	}
	if len(ss.Sources) > 16 {
		allErrs = append(allErrs, field.Invalid(ssField.Child("sources"), len(ss.Sources), "must have at most 16 entries"))
	}
	if ss.SessionAffinitySeconds != nil && *ss.SessionAffinitySeconds < 1 {
		allErrs = append(allErrs, field.Invalid(ssField.Child("sessionAffinitySeconds"), *ss.SessionAffinitySeconds, "must be >= 1"))
	}
	switch ss.Mode {
	case "", networkingv1alpha1.SessionAffinityModeHard, networkingv1alpha1.SessionAffinityModeSoft:
	default:
		allErrs = append(allErrs, field.NotSupported(ssField.Child("mode"), ss.Mode, []string{
			string(networkingv1alpha1.SessionAffinityModeHard),
			string(networkingv1alpha1.SessionAffinityModeSoft),
		}))
	}
	if ss.Weight != nil {
		if *ss.Weight < 1 {
			allErrs = append(allErrs, field.Invalid(ssField.Child("weight"), *ss.Weight, "must be >= 1"))
		}
		if ss.Mode != networkingv1alpha1.SessionAffinityModeSoft {
			allErrs = append(allErrs, field.Forbidden(ssField.Child("weight"), "weight is only valid when mode is Soft"))
		}
	}
	for i := range ss.Sources {
		src := ss.Sources[i]
		sf := ssField.Child("sources").Index(i)
		if src.Name == "" {
			allErrs = append(allErrs, field.Required(sf.Child("name"), "name must not be empty"))
		}
		switch src.Type {
		case networkingv1alpha1.SessionKeySourceHeader,
			networkingv1alpha1.SessionKeySourceQuery,
			networkingv1alpha1.SessionKeySourceCookie,
			networkingv1alpha1.SessionKeySourceJWTClaim:
		default:
			allErrs = append(allErrs, field.Invalid(sf.Child("type"), src.Type, "must be Header, Query, Cookie, or JWTClaim"))
		}
	}
	return allErrs
}

// ValidateModelServer validates the ModelServer resource. It is shared between
// the admission webhook and the file-based resource source.
func ValidateModelServer(modelServer *networkingv1alpha1.ModelServer) (bool, string) {
	var allErrs field.ErrorList
	specField := field.NewPath("spec")
	workloadSelectorField := specField.Child("workloadSelector")
	endpointsField := specField.Child("endpoints")
	hasEndpoints := len(modelServer.Spec.Endpoints) > 0

	// `workloadPort` is not required at the CRD level so that static endpoints
	// can carry their own ports, but pods matched by a selector have no other
	// port source.
	if !hasEndpoints && modelServer.Spec.WorkloadPort.Port == 0 {
		allErrs = append(allErrs, field.Required(specField.Child("workloadPort", "port"), "workloadPort.port must be specified when endpoints are not used"))
	}

	if modelServer.Spec.WorkloadSelector == nil {
		if !hasEndpoints {
			allErrs = append(allErrs, field.Required(workloadSelectorField, "one of workloadSelector and endpoints must be specified"))
		}
	} else {
		matchLabelsField := workloadSelectorField.Child("matchLabels")
		if len(modelServer.Spec.WorkloadSelector.MatchLabels) == 0 {
			// Static endpoints are not selected by labels, so a selector that only
			// carries a pdGroup is valid for them.
			if !hasEndpoints {
				allErrs = append(allErrs, field.Required(matchLabelsField, "labels must contain at least one label"))
			}
		} else if _, err := metav1.LabelSelectorAsSelector(&metav1.LabelSelector{MatchLabels: modelServer.Spec.WorkloadSelector.MatchLabels}); err != nil {
			allErrs = append(allErrs, field.Invalid(matchLabelsField, modelServer.Spec.WorkloadSelector.MatchLabels, fmt.Sprintf("invalid selector: %v", err)))
		}

		if modelServer.Spec.WorkloadSelector.PDGroup != nil {
			pdGroup := modelServer.Spec.WorkloadSelector.PDGroup
			pdGroupField := workloadSelectorField.Child("pdGroup")

			if pdGroup.GroupKey == "" {
				allErrs = append(allErrs, field.Required(pdGroupField.Child("groupKey"), "groupKey must be specified"))
			}
			prefillLabelsField := pdGroupField.Child("prefillLabels")
			if len(pdGroup.PrefillLabels) == 0 {
				allErrs = append(allErrs, field.Required(prefillLabelsField, "labels must contain at least one label"))
			} else if _, err := metav1.LabelSelectorAsSelector(&metav1.LabelSelector{MatchLabels: pdGroup.PrefillLabels}); err != nil {
				allErrs = append(allErrs, field.Invalid(prefillLabelsField, pdGroup.PrefillLabels, fmt.Sprintf("invalid selector: %v", err)))
			}

			decodeLabelsField := pdGroupField.Child("decodeLabels")
			if len(pdGroup.DecodeLabels) == 0 {
				allErrs = append(allErrs, field.Required(decodeLabelsField, "labels must contain at least one label"))
			} else if _, err := metav1.LabelSelectorAsSelector(&metav1.LabelSelector{MatchLabels: pdGroup.DecodeLabels}); err != nil {
				allErrs = append(allErrs, field.Invalid(decodeLabelsField, pdGroup.DecodeLabels, fmt.Sprintf("invalid selector: %v", err)))
			}
		}
	}

	allErrs = append(allErrs, validateEndpoints(modelServer, endpointsField)...)
	allErrs = append(allErrs, validateConnectionPool(specField, modelServer)...)
	if tp := modelServer.Spec.TrafficPolicy; tp != nil {
		allErrs = append(allErrs, validateSessionSticky(tp.SessionSticky, specField.Child("trafficPolicy").Child("sessionSticky"))...)
	}

	if len(allErrs) > 0 {
		var messages []string
		for _, err := range allErrs {
			messages = append(messages, fmt.Sprintf("  - %s", err.Error()))
		}
		return false, fmt.Sprintf("validation failed:\n%s", strings.Join(messages, "\n"))
	}
	return true, ""
}

// validateEndpoints validates the statically configured serving instances.
func validateEndpoints(modelServer *networkingv1alpha1.ModelServer, endpointsField *field.Path) field.ErrorList {
	var allErrs field.ErrorList
	if len(modelServer.Spec.Endpoints) == 0 {
		return allErrs
	}

	if modelServer.Spec.WorkloadSelector != nil && len(modelServer.Spec.WorkloadSelector.MatchLabels) > 0 {
		allErrs = append(allErrs, field.Forbidden(endpointsField, "endpoints and workloadSelector.matchLabels are mutually exclusive"))
	}

	names := make(map[string]struct{}, len(modelServer.Spec.Endpoints))
	for i, endpoint := range modelServer.Spec.Endpoints {
		endpointField := endpointsField.Index(i)
		if endpoint.Name == "" {
			allErrs = append(allErrs, field.Required(endpointField.Child("name"), "name must be specified"))
		} else if _, duplicated := names[endpoint.Name]; duplicated {
			allErrs = append(allErrs, field.Duplicate(endpointField.Child("name"), endpoint.Name))
		} else {
			names[endpoint.Name] = struct{}{}
		}

		if endpoint.Address == "" {
			allErrs = append(allErrs, field.Required(endpointField.Child("address"), "address must be specified"))
		}

		port := modelServer.Spec.WorkloadPort.Port
		if endpoint.Port != nil {
			port = *endpoint.Port
			if port < 1 || port > 65535 {
				allErrs = append(allErrs, field.Invalid(endpointField.Child("port"), port, "port must be between 1 and 65535"))
			}
		} else if port < 1 {
			allErrs = append(allErrs, field.Required(endpointField.Child("port"), "port must be specified when spec.workloadPort.port is unset"))
		}

		for key, value := range endpoint.Labels {
			for _, err := range validation.IsQualifiedName(key) {
				allErrs = append(allErrs, field.Invalid(endpointField.Child("labels"), key, err))
			}
			for _, err := range validation.IsValidLabelValue(value) {
				allErrs = append(allErrs, field.Invalid(endpointField.Child("labels").Key(key), value, err))
			}
		}
	}

	return allErrs
}

// validateConnectionPool validates the trafficPolicy.connectionPool fields.
// Negative limits and non-positive idle timeouts are rejected rather than
// silently replaced with defaults.
func validateConnectionPool(specField *field.Path, modelServer *networkingv1alpha1.ModelServer) field.ErrorList {
	var allErrs field.ErrorList
	if modelServer.Spec.TrafficPolicy == nil || modelServer.Spec.TrafficPolicy.ConnectionPool == nil {
		return allErrs
	}
	cp := modelServer.Spec.TrafficPolicy.ConnectionPool
	cpField := specField.Child("trafficPolicy").Child("connectionPool")

	if cp.MaxIdleConnections != nil && *cp.MaxIdleConnections < 0 {
		allErrs = append(allErrs, field.Invalid(cpField.Child("maxIdleConnections"), *cp.MaxIdleConnections, "must be non-negative"))
	}
	if cp.MaxIdleConnectionsPerHost != nil && *cp.MaxIdleConnectionsPerHost < 0 {
		allErrs = append(allErrs, field.Invalid(cpField.Child("maxIdleConnectionsPerHost"), *cp.MaxIdleConnectionsPerHost, "must be non-negative"))
	}
	if cp.MaxConnectionsPerHost != nil && *cp.MaxConnectionsPerHost < 0 {
		allErrs = append(allErrs, field.Invalid(cpField.Child("maxConnectionsPerHost"), *cp.MaxConnectionsPerHost, "must be non-negative"))
	}
	if cp.IdleTimeout != nil && cp.IdleTimeout.Duration <= 0 {
		allErrs = append(allErrs, field.Invalid(cpField.Child("idleTimeout"), cp.IdleTimeout.Duration, "must be a positive duration"))
	}

	// SGLang runs prefill and decode concurrently, holding connections to two
	// pods at once. A capped maxConnectionsPerHost can deadlock two concurrent
	// requests. Only applies when the SGLang connector is selected (engine is
	// SGLang and no kvConnector is explicitly set); an explicit connector uses
	// serial prefill-decode. Other pool fields only affect reuse, so stay allowed.
	if cp.MaxConnectionsPerHost != nil && *cp.MaxConnectionsPerHost > 0 {
		usesSGLangConnector := modelServer.Spec.InferenceEngine == networkingv1alpha1.SGLang &&
			(modelServer.Spec.KVConnector == nil || modelServer.Spec.KVConnector.Type == "")
		if usesSGLangConnector {
			allErrs = append(allErrs, field.Invalid(cpField.Child("maxConnectionsPerHost"), *cp.MaxConnectionsPerHost,
				"not supported for SGLang: concurrent prefill-decode requires unlimited per-host connections to avoid deadlock"))
		}
	}
	return allErrs
}

// ValidateExternalModelProvider validates the ExternalModelProvider resource.
// It is shared between the admission webhook and the file-based resource source.
func ValidateExternalModelProvider(provider *networkingv1alpha1.ExternalModelProvider) (bool, string) {
	var allErrs field.ErrorList
	specField := field.NewPath("spec")

	switch provider.Spec.ProviderType {
	case "", networkingv1alpha1.OpenAI, networkingv1alpha1.Anthropic:
	default:
		allErrs = append(allErrs, field.NotSupported(
			specField.Child("providerType"),
			provider.Spec.ProviderType,
			[]string{string(networkingv1alpha1.OpenAI), string(networkingv1alpha1.Anthropic)},
		))
	}

	parsedURL, err := url.Parse(provider.Spec.BaseURL)
	if err != nil || parsedURL.Scheme != "https" || parsedURL.Host == "" {
		allErrs = append(allErrs, field.Invalid(specField.Child("baseURL"), provider.Spec.BaseURL, "baseURL must use https"))
	} else if parsedURL.User != nil || parsedURL.RawQuery != "" || parsedURL.Fragment != "" {
		allErrs = append(allErrs, field.Invalid(specField.Child("baseURL"), provider.Spec.BaseURL, "baseURL must not contain userinfo, query, or fragment"))
	}

	for header, value := range provider.Spec.Headers {
		headerField := specField.Child("headers").Key(header)
		if !httpguts.ValidHeaderFieldName(header) {
			allErrs = append(allErrs, field.Invalid(headerField, header, "header name is invalid"))
			continue
		}
		if common.IsReservedProviderHeader(header) {
			allErrs = append(allErrs, field.Invalid(headerField, header, "header is reserved and cannot be configured as a static header"))
		}
		if !httpguts.ValidHeaderFieldValue(value) {
			allErrs = append(allErrs, field.Invalid(headerField, value, "header value must be a valid HTTP header field value"))
		}
	}

	if provider.Spec.Auth != nil {
		authField := specField.Child("auth")
		switch provider.Spec.Auth.Scheme {
		case "", networkingv1alpha1.ProviderAuthSchemeBearer, networkingv1alpha1.ProviderAuthSchemeAPIKey:
		default:
			allErrs = append(allErrs, field.NotSupported(
				authField.Child("scheme"),
				provider.Spec.Auth.Scheme,
				[]string{string(networkingv1alpha1.ProviderAuthSchemeBearer), string(networkingv1alpha1.ProviderAuthSchemeAPIKey)},
			))
		}
		secretRefField := authField.Child("secretRef")
		if provider.Spec.Auth.SecretRef.Name == "" {
			allErrs = append(allErrs, field.Required(secretRefField.Child("name"), "secret name is required"))
		}
		if provider.Spec.Auth.SecretRef.Key == "" {
			allErrs = append(allErrs, field.Required(secretRefField.Child("key"), "secret key is required"))
		}
		if provider.Spec.Auth.SecretRef.Optional != nil && *provider.Spec.Auth.SecretRef.Optional {
			allErrs = append(allErrs, field.Invalid(secretRefField.Child("optional"), true, "optional must be false or unset"))
		}
	}

	if len(allErrs) > 0 {
		var messages []string
		for _, err := range allErrs {
			messages = append(messages, fmt.Sprintf("  - %s", err.Error()))
		}
		return false, fmt.Sprintf("validation failed:\n%s", strings.Join(messages, "\n"))
	}
	return true, ""
}

func (v *KthenaRouterValidator) shutdown() {
	klog.Info("shutting down webhook server")
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()

	if err := v.httpServer.Shutdown(ctx); err != nil {
		klog.Errorf("failed to shutdown server: %v", err)
	}
}

// HandleSchedulerProfile handles admission requests for SchedulerProfile resources
func (v *KthenaRouterValidator) HandleSchedulerProfile(w http.ResponseWriter, r *http.Request) {
	// Parse the admission request
	admissionReview, profile, err := ParseSchedulerProfileFromRequest(r)
	if err != nil {
		klog.Errorf("Failed to parse admission request: %v", err)
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}

	// Validate the SchedulerProfile
	allowed, reason := ValidateSchedulerProfile(profile)

	// Create the admission response
	admissionResponse := admissionv1.AdmissionResponse{
		Allowed: allowed,
		UID:     admissionReview.Request.UID,
	}

	if !allowed {
		admissionResponse.Result = &metav1.Status{
			Message: reason,
		}
	}

	// Create the admission review response
	admissionReview.Response = &admissionResponse

	// Send the response
	if err := SendAdmissionResponse(w, admissionReview); err != nil {
		klog.Errorf("Failed to send admission response: %v", err)
		http.Error(w, fmt.Sprintf("could not send response: %v", err), http.StatusInternalServerError)
		return
	}
}

// ValidateSchedulerProfile validates a SchedulerProfile: plugin names must be
// known, pluginConfig entries must be unique, plugin args must be valid,
// filter/score roles must match, score weights must be positive, and score
// combination rules must hold.
func ValidateSchedulerProfile(profile *networkingv1alpha1.SchedulerProfile) (bool, string) {
	var allErrs field.ErrorList
	specField := field.NewPath("spec")

	// Validate pluginConfig: every entry must name a known plugin, appear
	// once, and carry args the plugin accepts.
	seenConfig := sets.New[string]()
	for i, pc := range profile.Spec.PluginConfig {
		pcField := specField.Child("pluginConfig").Index(i)
		if !plugins.IsKnownPlugin(pc.Name) {
			allErrs = append(allErrs, field.Invalid(pcField.Child("name"), pc.Name, "unknown plugin name"))
			continue
		}
		if seenConfig.Has(pc.Name) {
			allErrs = append(allErrs, field.Duplicate(pcField.Child("name"), pc.Name))
		} else {
			seenConfig.Insert(pc.Name)
		}

		if err := plugins.ValidatePluginArgs(pc.Name, pc.Args); err != nil {
			allErrs = append(allErrs, field.Invalid(pcField.Child("args"), string(pc.Args.Raw), err.Error()))
		}
	}

	// Validate the filter list: known plugins, unique, and capable of
	// serving as a filter.
	filterField := specField.Child("plugins", "filter")
	seenFilters := sets.New[string]()
	for i, name := range profile.Spec.Plugins.Filter {
		pluginField := filterField.Index(i)
		if !plugins.IsKnownPlugin(name) {
			allErrs = append(allErrs, field.Invalid(pluginField, name, "unknown plugin name"))
			continue
		}
		if seenFilters.Has(name) {
			allErrs = append(allErrs, field.Duplicate(pluginField, name))
		} else {
			seenFilters.Insert(name)
		}
		if !plugins.SupportsFilterRole(name) {
			allErrs = append(allErrs, field.Invalid(
				pluginField, name, fmt.Sprintf("plugin %q cannot be used as a filter", name)))
		}
	}

	// Validate the score list: known plugins, unique, capable of serving as
	// a score, and a positive weight.
	scoreField := specField.Child("plugins", "score")
	seenScores := sets.New[string]()
	for i, pw := range profile.Spec.Plugins.Score {
		pluginField := scoreField.Index(i)
		if !plugins.IsKnownPlugin(pw.Name) {
			allErrs = append(allErrs, field.Invalid(pluginField.Child("name"), pw.Name, "unknown plugin name"))
			continue
		}
		if seenScores.Has(pw.Name) {
			allErrs = append(allErrs, field.Duplicate(pluginField.Child("name"), pw.Name))
			continue
		}
		seenScores.Insert(pw.Name)

		if !plugins.SupportsScoreRole(pw.Name) {
			allErrs = append(allErrs, field.Invalid(pluginField.Child("name"), pw.Name,
				fmt.Sprintf("plugin %q cannot be used as a score plugin", pw.Name)))
		}
		if pw.Weight <= 0 {
			allErrs = append(allErrs, field.Invalid(pluginField.Child("weight"), pw.Weight, "must be greater than 0"))
		}
	}

	// Validate cross-plugin semantics: e.g. the random plugin must be the
	// only score plugin.
	enabledScoreNames := make([]string, 0, len(profile.Spec.Plugins.Score))
	for _, pw := range profile.Spec.Plugins.Score {
		enabledScoreNames = append(enabledScoreNames, pw.Name)
	}
	if err := plugins.ValidateScorePluginCombination(enabledScoreNames); err != nil {
		allErrs = append(allErrs, field.Invalid(scoreField, enabledScoreNames, err.Error()))
	}

	// Render all collected errors into the admission response message.
	if len(allErrs) > 0 {
		var messages []string
		for _, err := range allErrs {
			messages = append(messages, "  - "+err.Error())
		}
		return false, "validation failed:\n" + strings.Join(messages, "\n")
	}
	return true, ""
}
