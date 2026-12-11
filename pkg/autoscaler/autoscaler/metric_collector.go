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

package autoscaler

import (
	"context"
	"fmt"
	"io"
	"maps"
	"math"
	"net"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	promapi "github.com/prometheus/client_golang/api"
	prometheusv1 "github.com/prometheus/client_golang/api/prometheus/v1"
	io_prometheus_client "github.com/prometheus/client_model/go"
	"github.com/prometheus/common/expfmt"
	"github.com/prometheus/common/model"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/sets"
	listerv1 "k8s.io/client-go/listers/core/v1"
	"k8s.io/client-go/util/workqueue"
	"k8s.io/klog/v2"

	"github.com/volcano-sh/kthena/pkg/apis/workload/v1alpha1"
	"github.com/volcano-sh/kthena/pkg/autoscaler/algorithm"
	"github.com/volcano-sh/kthena/pkg/autoscaler/datastructure"
	"github.com/volcano-sh/kthena/pkg/autoscaler/histogram"
	"github.com/volcano-sh/kthena/pkg/autoscaler/util"
	"github.com/volcano-sh/kthena/pkg/model-serving-controller/inplace"
	inferControllerUtils "github.com/volcano-sh/kthena/pkg/model-serving-controller/utils"
)

// maxConcurrentPodScrapes caps the pods of one metric group scraped at the same time.
const maxConcurrentPodScrapes = 100

type MetricCollector struct {
	PastHistograms *datastructure.SnapshotSlidingWindow[map[string]HistogramInfo]
	Target         *v1alpha1.Target
	Scope          Scope
	MetricTargets  map[string]float64
	// CollectTimeout bounds one UpdateMetrics call. Zero means
	// util.AutoscaleCtxTimeoutSeconds.
	CollectTimeout time.Duration
	promClients    map[string]promapi.Client
	promClientsMu  sync.Mutex
}

func NewMetricCollector(target *v1alpha1.Target, policy *v1alpha1.AutoscalingPolicy, metricTargets map[string]float64) *MetricCollector {
	namespace := target.TargetRef.Namespace
	if namespace == "" {
		namespace = policy.Namespace
	}
	return &MetricCollector{
		PastHistograms: datastructure.NewSnapshotSlidingWindow[map[string]HistogramInfo](util.SecondToTimestamp(util.SloQuantileSlidingWindowSeconds), util.SecondToTimestamp(util.SloQuantileDataKeepSeconds)),
		Target:         target,
		Scope: Scope{
			Namespace:     namespace,
			OwnedPolicyId: policy.UID,
		},
		MetricTargets: metricTargets,
		promClients:   make(map[string]promapi.Client),
	}
}

type HistogramInfo struct {
	PodStartTime *metav1.Time
	HistogramMap map[string]*histogram.Snapshot
}

type Scope struct {
	Namespace     string
	OwnedPolicyId types.UID
}

// Generations identifies the policy a scaler was built from. A policy that is
// recreated restarts at generation 1 with a new UID.
type Generations struct {
	AutoscalePolicyUID        types.UID
	AutoscalePolicyGeneration int64
}

func GetMetricTargets(autoscalePolicy *v1alpha1.AutoscalingPolicy) algorithm.Metrics {
	metricTargets := algorithm.Metrics{}
	if autoscalePolicy == nil {
		klog.Warning("autoscalePolicy is nil, can't get metricTargets")
		return metricTargets
	}

	for _, metric := range autoscalePolicy.Spec.Metrics {
		metricTargets[metric.Name] = metric.TargetValue.AsFloat64Slow()
	}
	return metricTargets
}

// UpdateMetrics collects the current value of every metric of the target. Each
// call has its own deadline, and all sources are read concurrently, so a pod or
// Prometheus server that does not answer only loses its own values.
func (collector *MetricCollector) UpdateMetrics(
	ctx context.Context,
	podLister listerv1.PodLister,
	targetMetricSources map[string]v1alpha1.MetricSource,
) (unreadyInstancesCountByMetric map[string]int32, readyInstancesMetrics map[string][]algorithm.Metrics, externalMetrics algorithm.Metrics, err error) {
	// Results are keyed by metric. Each metric only sees the pods its own source
	// selects, so a pod that was never asked for a metric is not counted as
	// missing it, and an unready pod only counts for the metrics that select it.
	unreadyInstancesCountByMetric = make(map[string]int32)
	readyInstancesMetrics = make(map[string][]algorithm.Metrics)

	pastHistograms, ok := collector.PastHistograms.GetLastUnfreshSnapshot()
	if !ok {
		pastHistograms = make(map[string]HistogramInfo)
	}
	currentHistograms := make(map[string]HistogramInfo)

	// Group pod metrics by identical PodMetricSource (uri/port/selector) so we
	// scrape each ready pod endpoint once per reconcile and extract every
	// required metric from the same payload. Prometheus-sourced metrics stay
	// per-metric.
	podGroups, prometheusSources := collector.planMetricSources(targetMetricSources)
	externalMetrics = collector.fetchMetricSources(ctx, podLister, podGroups, prometheusSources)

	for _, g := range podGroups {
		values, groupUnreadyPods, failed, collectErr := collectPodMetricsGroup(g, pastHistograms, currentHistograms)
		if collectErr != nil {
			klog.Warningf("collect pod metrics for target %s failed: %v", collector.Target.TargetRef.Name, collectErr)
			continue
		}
		if failed {
			klog.Warningf("collect pod metrics for target %s skipped because pod failed/restarted", collector.Target.TargetRef.Name)
			continue
		}
		groupMetrics := make([]algorithm.Metrics, 0, len(values))
		for _, podKey := range slices.Sorted(maps.Keys(values)) {
			groupMetrics = append(groupMetrics, values[podKey])
		}
		for _, spec := range g.specs {
			readyInstancesMetrics[spec.policyKey] = groupMetrics
			unreadyInstancesCountByMetric[spec.policyKey] = int32(len(groupUnreadyPods))
		}
	}

	collector.PastHistograms.Append(currentHistograms)
	return
}

// planMetricSources groups pod-sourced metrics by identical scrape configuration
// (so each pod endpoint is scraped once) and lists the prometheus-sourced metrics.
func (collector *MetricCollector) planMetricSources(
	targetMetricSources map[string]v1alpha1.MetricSource,
) (podGroups map[string]*podMetricGroup, prometheusSources map[string]*v1alpha1.PrometheusMetricSource) {
	podGroups = make(map[string]*podMetricGroup)
	prometheusSources = make(map[string]*v1alpha1.PrometheusMetricSource)

	for metricName := range collector.MetricTargets {
		source, exists := targetMetricSources[metricName]
		if !exists {
			klog.Warningf("metric source missing for metric %s in target %s", metricName, collector.Target.TargetRef.Name)
			continue
		}
		switch {
		case source.Pod != nil:
			addPodMetricToGroups(podGroups, metricName, source.Pod)
		case source.Prometheus != nil:
			prometheusSources[metricName] = source.Prometheus
		default:
			klog.Warningf("metric source backend config missing for metric %s", metricName)
		}
	}
	return
}

// fetchMetricSources scrapes every pod group and queries every prometheus source
// concurrently under one deadline. Pod results are stored in the groups.
func (collector *MetricCollector) fetchMetricSources(
	ctx context.Context,
	podLister listerv1.PodLister,
	podGroups map[string]*podMetricGroup,
	prometheusSources map[string]*v1alpha1.PrometheusMetricSource,
) algorithm.Metrics {
	timeout := collector.CollectTimeout
	if timeout <= 0 {
		timeout = util.AutoscaleCtxTimeoutSeconds * time.Second
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	var wg sync.WaitGroup
	for _, g := range podGroups {
		wg.Go(func() { collector.scrapePodGroup(ctx, podLister, g) })
	}

	externalMetrics := make(algorithm.Metrics, len(prometheusSources))
	var externalMetricsMu sync.Mutex
	for metricName, src := range prometheusSources {
		wg.Go(func() {
			value, err := collector.fetchPrometheusMetric(ctx, src)
			if err != nil {
				klog.Warningf("collect prometheus metric %s failed: %v", metricName, err)
				return
			}
			externalMetricsMu.Lock()
			defer externalMetricsMu.Unlock()
			externalMetrics[metricName] = value
		})
	}
	wg.Wait()
	return externalMetrics
}

// addPodMetricToGroups registers a pod-sourced metric under the scrape group that
// shares its pod endpoint configuration.
func addPodMetricToGroups(podGroups map[string]*podMetricGroup, metricName string, podSource *v1alpha1.PodMetricSource) {
	if podSource == nil {
		podSource = &v1alpha1.PodMetricSource{}
	}
	scrapeName := podSource.Name
	if scrapeName == "" {
		scrapeName = metricName
	}
	key := podMetricGroupKey(podSource)
	g, ok := podGroups[key]
	if !ok {
		g = &podMetricGroup{podSource: podSource}
		podGroups[key] = g
	}
	g.specs = append(g.specs, podMetricSpec{policyKey: metricName, scrapeName: scrapeName})
}

// podMetricSpec ties a policy metric key to the metric name exposed by the pod.
type podMetricSpec struct {
	policyKey  string
	scrapeName string
}

// podMetricGroup is the set of metrics sharing one pod scrape configuration.
type podMetricGroup struct {
	podSource *v1alpha1.PodMetricSource
	specs     []podMetricSpec

	// Set by scrapePodGroup. scrapes has one entry per ready pod.
	scrapes     []podScrape
	unreadyPods sets.Set[string]
	failed      bool
	err         error
}

// podScrape is the result of scraping one pod.
type podScrape struct {
	pod      *corev1.Pod
	families map[string]*io_prometheus_client.MetricFamily
	err      error
}

// podMetricGroupKey returns a stable key identifying a pod scrape configuration.
func podMetricGroupKey(s *v1alpha1.PodMetricSource) string {
	return fmt.Sprintf("%s|%d|%s", s.Uri, s.Port, metav1.FormatLabelSelector(s.LabelSelector))
}

// scrapePodGroup scrapes each ready pod of the group exactly once, concurrently,
// and stores the results in g.
func (collector *MetricCollector) scrapePodGroup(ctx context.Context, podLister listerv1.PodLister, g *podMetricGroup) {
	pods, err := util.GetMetricPods(podLister, collector.Scope.Namespace, collector.Target, g.podSource)
	if err != nil {
		g.err = err
		return
	}
	if len(pods) == 0 {
		g.err = fmt.Errorf("pod list is empty")
		return
	}

	g.unreadyPods, g.failed = evaluatePodsReadiness(pods)
	if g.failed {
		return
	}

	for _, pod := range pods {
		if inferControllerUtils.IsPodRunningAndReady(pod) {
			g.scrapes = append(g.scrapes, podScrape{pod: pod})
		}
	}
	wanted := groupPolicyKeysByScrapeName(g.specs)
	// ParallelizeUntil skips the remaining pods once its context is done, which
	// would leave them without an error. The scrapes check ctx themselves.
	workqueue.ParallelizeUntil(context.Background(), maxConcurrentPodScrapes, len(g.scrapes), func(i int) {
		scrape := &g.scrapes[i]
		body, err := collector.scrapePod(ctx, scrape.pod, g.podSource)
		if err != nil {
			scrape.err = err
			return
		}
		scrape.families, scrape.err = parsePrometheusFamilies(body, wanted)
	})
}

// collectPodMetricsGroup extracts every metric required by the group from the
// payloads that scrapePodGroup stored in it.
func collectPodMetricsGroup(
	g *podMetricGroup,
	pastHistograms map[string]HistogramInfo,
	currentHistograms map[string]HistogramInfo,
) (values map[string]algorithm.Metrics, unreadyPods sets.Set[string], failed bool, err error) {
	if g.err != nil || g.failed {
		return nil, g.unreadyPods, g.failed, g.err
	}

	// Multiple policy keys may target the same scrape metric name.
	wanted := groupPolicyKeysByScrapeName(g.specs)

	values = make(map[string]algorithm.Metrics, len(g.scrapes))
	for _, scrape := range g.scrapes {
		podValues := make(algorithm.Metrics, len(g.specs))
		if scrapeErr := collectPodMetrics(scrape, wanted, podValues, pastHistograms, currentHistograms); scrapeErr != nil {
			// Keep the ready pod as an entry with no values so the algorithm counts
			// its metrics as missing, instead of dropping it or treating it as zero load.
			klog.Warningf("collect metrics from pod %s failed: %v", metricPodKey(scrape.pod), scrapeErr)
			podValues = make(algorithm.Metrics)
		}
		values[metricPodKey(scrape.pod)] = podValues
	}
	return values, g.unreadyPods, false, nil
}

// evaluatePodsReadiness counts pods that are not ready and reports whether any
// pod has failed or restarted.
func evaluatePodsReadiness(pods []*corev1.Pod) (unreadyPods sets.Set[string], failed bool) {
	unreadyPods = sets.New[string]()
	for _, pod := range pods {
		if !inferControllerUtils.IsPodRunningAndReady(pod) {
			unreadyPods.Insert(metricPodKey(pod))
		}
		if util.IsPodFailed(pod) || inplace.UnexpectedRestart(pod) {
			failed = true
		}
	}
	return
}

// metricPodKey identifies a pod across metric groups. Metric collectors are
// namespace-scoped, but include the namespace so the key remains unambiguous.
func metricPodKey(pod *corev1.Pod) string {
	return pod.Namespace + "/" + pod.Name
}

// groupPolicyKeysByScrapeName maps each scrape metric name to the policy keys
// that consume it.
func groupPolicyKeysByScrapeName(specs []podMetricSpec) map[string][]string {
	wanted := make(map[string][]string, len(specs))
	for _, s := range specs {
		wanted[s.scrapeName] = append(wanted[s.scrapeName], s.policyKey)
	}
	return wanted
}

// collectPodMetrics accumulates the metric values of a single scraped pod into
// values, refreshing the pod's histogram snapshots in currentHistograms.
func collectPodMetrics(
	scrape podScrape,
	wanted map[string][]string,
	values map[string]float64,
	pastHistograms map[string]HistogramInfo,
	currentHistograms map[string]HistogramInfo,
) error {
	if scrape.err != nil {
		return scrape.err
	}
	pod := scrape.pod
	pastHistogramMap := pastHistogramMapForPod(pod, pastHistograms)

	currentHistogramMap := currentHistograms[pod.Name].HistogramMap
	if currentHistogramMap == nil {
		currentHistogramMap = make(map[string]*histogram.Snapshot)
	}

	for scrapeName, policyKeys := range wanted {
		mf, found := scrape.families[scrapeName]
		if !found {
			continue
		}
		for _, policyKey := range policyKeys {
			v, snapshot, gotValue, extractErr := extractMetricFromFamily(mf, pastHistogramMap[policyKey])
			if extractErr != nil {
				return extractErr
			}
			if gotValue {
				if math.IsNaN(v) || math.IsInf(v, 0) {
					klog.V(4).Infof("Ignoring non-finite value %v for pod metric %s from %s", v, scrapeName, metricPodKey(pod))
				} else {
					values[policyKey] += v
				}
			}
			if snapshot != nil {
				currentHistogramMap[policyKey] = snapshot
			}
		}
	}

	currentHistograms[pod.Name] = HistogramInfo{
		PodStartTime: pod.Status.StartTime,
		HistogramMap: currentHistogramMap,
	}
	return nil
}

// pastHistogramMapForPod returns the previous histogram snapshots for pod, but
// only when the pod has not restarted since they were recorded.
func pastHistogramMapForPod(pod *corev1.Pod, pastHistograms map[string]HistogramInfo) map[string]*histogram.Snapshot {
	pastValue, ok := pastHistograms[pod.Name]
	if ok && pod.Status.StartTime != nil && pastValue.PodStartTime != nil && pod.Status.StartTime.Equal(pastValue.PodStartTime) {
		return pastValue.HistogramMap
	}
	return map[string]*histogram.Snapshot{}
}

func (collector *MetricCollector) scrapePod(ctx context.Context, pod *corev1.Pod, podSource *v1alpha1.PodMetricSource) (string, error) {
	url := collector.buildPodMetricURL(pod, podSource)
	podCtx, cancel := context.WithTimeout(ctx, util.AutoscaleCtxTimeoutSeconds*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(podCtx, http.MethodGet, url, nil)
	if err != nil {
		return "", err
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	if !util.IsRequestSuccess(resp.StatusCode) || resp.Body == nil {
		return "", fmt.Errorf("invalid metric response for pod %s", pod.Name)
	}
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return "", err
	}
	return string(body), nil
}

func (collector *MetricCollector) buildPodMetricURL(pod *corev1.Pod, podSource *v1alpha1.PodMetricSource) string {
	uri := podSource.Uri
	if uri == "" {
		uri = "/metrics"
	}
	port := podSource.Port
	if port == 0 {
		port = 8100
	}
	hostPort := net.JoinHostPort(pod.Status.PodIP, strconv.Itoa(int(port)))
	return fmt.Sprintf("http://%s%s", hostPort, uri)
}

// parsePrometheusFamilies decodes a Prometheus text exposition payload once and
// returns the MetricFamily entries whose names are present in wanted.
func parsePrometheusFamilies(body string, wanted map[string][]string) (map[string]*io_prometheus_client.MetricFamily, error) {
	families := make(map[string]*io_prometheus_client.MetricFamily, len(wanted))
	reader := strings.NewReader(body)
	decoder := expfmt.NewDecoder(reader, expfmt.NewFormat(expfmt.TypeTextPlain))
	for {
		mf := &io_prometheus_client.MetricFamily{}
		err := decoder.Decode(mf)
		if err == io.EOF {
			break
		}
		if err != nil {
			return nil, err
		}
		if _, ok := wanted[mf.GetName()]; !ok {
			continue
		}
		families[mf.GetName()] = mf
	}
	return families, nil
}

// extractMetricFromFamily returns the scalar value (and histogram snapshot, when
// applicable) for mf. Counter and gauge families may contain multiple labeled
// samples, so their values are summed.
func extractMetricFromFamily(mf *io_prometheus_client.MetricFamily, pastHistogram *histogram.Snapshot) (value float64, histSnapshot *histogram.Snapshot, found bool, err error) {
	if len(mf.Metric) < 1 {
		return 0, nil, false, nil
	}

	switch mf.GetType() {
	case io_prometheus_client.MetricType_COUNTER:
		validSamples := 0
		for _, metric := range mf.Metric {
			counter := metric.GetCounter()
			if counter == nil {
				continue
			}
			value += counter.GetValue()
			validSamples++
		}
		return value, nil, validSamples > 0, nil
	case io_prometheus_client.MetricType_GAUGE:
		validSamples := 0
		for _, metric := range mf.Metric {
			gauge := metric.GetGauge()
			if gauge == nil {
				continue
			}
			value += gauge.GetValue()
			validSamples++
		}
		return value, nil, validSamples > 0, nil
	case io_prometheus_client.MetricType_HISTOGRAM:
		// Histogram samples are cumulative bucket sets. Unlike counters/gauges,
		// labeled histogram series cannot be safely summed after decoding here.
		metric := mf.Metric[0]
		hist := metric.GetHistogram()
		if hist == nil {
			return 0, nil, false, nil
		}
		snapshot := histogram.NewSnapshotOfHistogram(hist)
		past := histogram.NewDefaultSnapshot()
		if pastHistogram != nil {
			past = pastHistogram
		}
		quantile, qErr := histogram.QuantileInDiff(util.SloQuantilePercentile, snapshot, past)
		if qErr != nil {
			return 0, snapshot, false, qErr
		}
		return quantile, snapshot, true, nil
	default:
		return 0, nil, false, fmt.Errorf("unsupported metric type %v", mf.GetType())
	}
}

func (collector *MetricCollector) fetchPrometheusMetric(ctx context.Context, src *v1alpha1.PrometheusMetricSource) (float64, error) {
	if src == nil {
		return 0, fmt.Errorf("prometheus metric source is nil")
	}
	if !strings.HasPrefix(src.ServerURL, "http://") && !strings.HasPrefix(src.ServerURL, "https://") {
		return 0, fmt.Errorf("unsupported prometheus serverURL scheme (must be http/https): %q", src.ServerURL)
	}

	timeout := util.AutoscaleCtxTimeoutSeconds * time.Second
	api, err := collector.getPrometheusAPI(src.ServerURL, timeout)
	if err != nil {
		return 0, err
	}

	// Bound the query so a stuck Prometheus cannot hang the reconcile, even if
	// the caller did not attach a deadline.
	queryCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	result, warnings, infos, err := api.Query(queryCtx, src.Query, time.Now())
	if err != nil {
		return 0, err
	}
	for _, warning := range warnings {
		klog.Warningf("prometheus query warning for %s: %s", collector.Target.TargetRef.Name, warning)
	}
	for _, info := range infos {
		klog.V(4).Infof("prometheus query info for %s: %s", collector.Target.TargetRef.Name, info)
	}

	switch v := result.(type) {
	case *model.Scalar:
		val := float64(v.Value)
		if math.IsNaN(val) || math.IsInf(val, 0) {
			return 0, fmt.Errorf("prometheus returned non-finite value %v for target %s", val, collector.Target.TargetRef.Name)
		}
		return val, nil
	case model.Vector:
		if len(v) != 1 {
			return 0, fmt.Errorf("prometheus query must return a single sample vector, got %d", len(v))
		}
		val := float64(v[0].Value)
		if math.IsNaN(val) || math.IsInf(val, 0) {
			return 0, fmt.Errorf("prometheus returned non-finite value %v for target %s", val, collector.Target.TargetRef.Name)
		}
		return val, nil
	default:
		return 0, fmt.Errorf("unsupported prometheus query result type %T", result)
	}
}

func (collector *MetricCollector) getPrometheusAPI(serverURL string, timeout time.Duration) (prometheusv1.API, error) {
	collector.promClientsMu.Lock()
	defer collector.promClientsMu.Unlock()
	if collector.promClients == nil {
		collector.promClients = make(map[string]promapi.Client)
	}

	if client, ok := collector.promClients[serverURL]; ok {
		return prometheusv1.NewAPI(client), nil
	}

	transport := &http.Transport{
		TLSHandshakeTimeout:   timeout,
		ResponseHeaderTimeout: timeout,
		ExpectContinueTimeout: timeout,
	}
	// NOTE: PrometheusMetricSource.Auth (TLS / bearer token) is intentionally
	// not honored yet. The field semantics are documented on the API types and
	// will be implemented in a follow-up change.
	client, err := promapi.NewClient(promapi.Config{
		Address:      serverURL,
		RoundTripper: transport,
	})
	if err != nil {
		return nil, err
	}

	collector.promClients[serverURL] = client
	return prometheusv1.NewAPI(client), nil
}
