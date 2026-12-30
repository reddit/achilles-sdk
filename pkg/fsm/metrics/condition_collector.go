package metrics

import (
	"context"
	"fmt"
	"maps"
	"slices"
	"sync"

	"github.com/prometheus/client_golang/prometheus"
	apimeta "k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/manager"

	"github.com/reddit/achilles-sdk-api/api"
	"github.com/reddit/achilles-sdk/pkg/fsm/types"
	"github.com/reddit/achilles-sdk/pkg/meta"
	"github.com/reddit/achilles-sdk/pkg/shard"
)

const (
	conditionName = "achilles_resource_readiness"
	conditionHelp = "The status condition of type \"Ready\" for an Achilles resource."
)

var conditionDesc = prometheus.NewDesc(conditionName, conditionHelp, conditionGaugeLabel{}.names(), nil)

// Controllers share a registry. A kind must have exactly one source, even
// between controller setup and the first successful cache sync.
type conditionCollector struct {
	*prometheus.GaugeVec
	listErrors *prometheus.CounterVec
	mu         sync.RWMutex
	sources    map[schema.GroupVersionKind]func(chan<- prometheus.Metric) error
}

func newConditionCollector() *conditionCollector {
	return &conditionCollector{
		GaugeVec: prometheus.NewGaugeVec(prometheus.GaugeOpts{Name: conditionName, Help: conditionHelp}, conditionGaugeLabel{}.names()),
		listErrors: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "achilles_condition_collection_errors_total",
			Help: "Number of failures collecting status conditions from the informer cache.",
		}, []string{"group", "version", "kind"}),
		sources: make(map[schema.GroupVersionKind]func(chan<- prometheus.Metric) error),
	}
}

func (c *conditionCollector) fromCache(gvk schema.GroupVersionKind) bool {
	c.mu.RLock()
	defer c.mu.RUnlock()
	_, ok := c.sources[gvk]
	return ok
}

func (c *conditionCollector) Collect(ch chan<- prometheus.Metric) {
	c.GaugeVec.Collect(ch)
	c.mu.RLock()
	sources := maps.Clone(c.sources)
	c.mu.RUnlock()

	for gvk, collect := range sources {
		if collect != nil && collect(ch) != nil {
			c.listErrors.WithLabelValues(gvk.Group, gvk.Version, gvk.Kind).Inc()
		}
	}
}

// CollectConditionsFromCache registers one controller's condition metrics at
// setup. All other kinds continue to use gauges populated by their reconcilers.
func (m *Metrics) CollectConditionsFromCache(
	mgr manager.Manager,
	obj client.Object,
	opts types.MetricsOptions,
	include func(client.Object) bool,
) error {
	gvk := meta.MustTypedObjectRefFromObject(obj, m.scheme).GroupVersionKind()
	c := m.sink.readinessGauge
	c.mu.Lock()
	if _, exists := c.sources[gvk]; exists {
		c.mu.Unlock()
		return fmt.Errorf("condition collector already configured for %s", gvk)
	}
	c.sources[gvk] = nil
	c.mu.Unlock()

	if m.options.IsMetricDisabled(types.AchillesResourceCondition) || opts.IsMetricDisabled(types.AchillesResourceCondition) {
		return nil
	}
	conditions := slices.Clone(opts.ConditionTypes)
	if m.options.IsMetricDisabled(types.AchillesResourceReadiness) || opts.IsMetricDisabled(types.AchillesResourceReadiness) {
		conditions = slices.DeleteFunc(conditions, func(ct api.ConditionType) bool { return ct == api.TypeReady })
	} else {
		conditions = append(conditions, api.TypeReady)
	}
	slices.Sort(conditions)
	conditions = slices.Compact(conditions)
	if len(conditions) == 0 {
		return nil
	}

	listObj, err := m.scheme.New(gvk.GroupVersion().WithKind(gvk.Kind + "List"))
	if err != nil {
		return fmt.Errorf("constructing %s list: %w", gvk, err)
	}
	list, ok := listObj.(client.ObjectList)
	if !ok {
		return fmt.Errorf("%s list is not a client.ObjectList", gvk)
	}

	source := cachedConditions{gvk: gvk, list: list, conditions: conditions, include: include}
	// A manager runnable starts only on the leader and gets the same shard
	// owner as the reconciler. GetInformer waits for sync here so a scrape
	// never needs to wait for the cache to warm up.
	return mgr.Add(manager.RunnableFunc(func(ctx context.Context) error {
		cache := mgr.GetCache()
		if _, err := cache.GetInformer(ctx, obj); err != nil {
			if ctx.Err() != nil {
				return nil
			}
			return fmt.Errorf("waiting for %s informer: %w", gvk, err)
		}
		c.mu.Lock()
		c.sources[gvk] = func(ch chan<- prometheus.Metric) error {
			return source.collect(ctx, cache, ch)
		}
		c.mu.Unlock()
		<-ctx.Done()
		c.mu.Lock()
		c.sources[gvk] = nil
		c.mu.Unlock()
		return nil
	}))
}

type cachedConditions struct {
	gvk        schema.GroupVersionKind
	list       client.ObjectList
	conditions []api.ConditionType
	include    func(client.Object) bool
}

func (s cachedConditions) collect(ctx context.Context, reader client.Reader, ch chan<- prometheus.Metric) error {
	if ctx.Err() != nil {
		return nil
	}
	// Each scrape gets a fresh list. Keep the cache's defensive copies as the
	// object is also passed to the controller's filter.
	items := s.list.DeepCopyObject().(client.ObjectList)
	if err := reader.List(ctx, items); err != nil {
		return err
	}
	emit := func(value float64, labels []string) {
		ch <- prometheus.MustNewConstMetric(conditionDesc, prometheus.GaugeValue, value, labels...)
	}
	return apimeta.EachListItem(items, func(item runtime.Object) error {
		o, ok := item.(conditionedObject)
		if !ok {
			return fmt.Errorf("%T is not a conditioned object", item)
		}
		if shard.Check(ctx, o) != shard.Owned || (s.include != nil && !s.include(o)) {
			return nil
		}
		for _, ct := range s.conditions {
			conditionSamples(client.ObjectKeyFromObject(o), s.gvk, o.GetCondition(ct), !o.GetDeletionTimestamp().IsZero(), emit)
		}
		return nil
	})
}
