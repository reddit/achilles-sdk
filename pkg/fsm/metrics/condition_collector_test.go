package metrics

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/testutil"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/cache"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/manager"

	"github.com/reddit/achilles-sdk-api/api"
	"github.com/reddit/achilles-sdk/pkg/fsm/types"
	testv1alpha1 "github.com/reddit/achilles-sdk/pkg/internal/tests/api/test/v1alpha1"
	"github.com/reddit/achilles-sdk/pkg/shard"
)

type conditionManager struct {
	manager.Manager
	cache *conditionCache
	start manager.Runnable
}

func (m *conditionManager) Add(r manager.Runnable) error {
	m.start = r
	return nil
}

func (m *conditionManager) GetCache() cache.Cache { return m.cache }

type conditionCache struct {
	cache.Cache
	waiting chan struct{}
	synced  chan struct{}
	items   []*testv1alpha1.TestClaimed
	err     error
}

func (c *conditionCache) GetInformer(ctx context.Context, _ client.Object, _ ...cache.InformerGetOption) (cache.Informer, error) {
	close(c.waiting)
	select {
	case <-c.synced:
		return nil, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

func (c *conditionCache) List(_ context.Context, list client.ObjectList, _ ...client.ListOption) error {
	list.(*testv1alpha1.TestClaimedList).Items = c.items
	return c.err
}

func TestConditionMetricsFromCache(t *testing.T) {
	reg := prometheus.NewPedanticRegistry()
	m := MustMakeMetricsWithOptions(scheme, reg, types.MetricsOptions{})
	obj := &testv1alpha1.TestClaimed{ObjectMeta: metav1.ObjectMeta{Name: "existing"}}
	obj.SetConditions(api.Condition{Type: api.TypeReady, Status: corev1.ConditionTrue})
	excluded := &testv1alpha1.TestClaimed{ObjectMeta: metav1.ObjectMeta{Name: "excluded"}}
	c := &conditionCache{waiting: make(chan struct{}), synced: make(chan struct{}), items: []*testv1alpha1.TestClaimed{obj, excluded}}
	mgr := &conditionManager{cache: c}
	opts := types.MetricsOptions{ConditionTypes: []api.ConditionType{"Bound", api.TypeReady, "Bound"}}
	include := func(o client.Object) bool { return o.GetName() != "excluded" }
	require.NoError(t, m.CollectConditionsFromCache(mgr, obj, opts, include))
	require.Error(t, m.CollectConditionsFromCache(mgr, obj, opts, include))

	// Neither a standby nor a leader waiting for sync should export samples.
	count := func() int {
		n, err := testutil.GatherAndCount(reg, conditionName)
		require.NoError(t, err)
		return n
	}
	require.Zero(t, count())
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- mgr.start.Start(ctx) }()
	<-c.waiting
	require.Zero(t, count())
	close(c.synced)
	require.Eventually(t, func() bool {
		n, err := testutil.GatherAndCount(reg, conditionName)
		return err == nil && n == 8
	}, time.Second, time.Millisecond)

	// Compare every label and value to the reconcile path. No reconcile has
	// run in the new process, and Bound has no persisted value yet.
	other := &testv1alpha1.TestClaim{ObjectMeta: metav1.ObjectMeta{Name: "legacy", Namespace: "default"}}
	m.RecordReadiness(other)
	check := func() {
		t.Helper()
		expected := prometheus.NewRegistry()
		legacy := MustMakeMetricsWithOptions(scheme, expected, types.MetricsOptions{})
		legacy.RecordReadiness(other)
		legacy.RecordReadiness(obj)
		legacy.RecordCondition(obj, "Bound")
		want, err := expected.Gather()
		require.NoError(t, err)
		got, err := reg.Gather()
		require.NoError(t, err)
		require.Equal(t, want, got)
	}
	check()
	m.RecordReadiness(obj)
	m.RecordCondition(obj, "Bound")
	obj.SetConditions(api.Condition{Type: api.TypeReady, Status: corev1.ConditionFalse}, api.Condition{Type: "Bound", Status: corev1.ConditionTrue})
	check()
	now := metav1.Now()
	obj.DeletionTimestamp = &now
	check()
	c.items = nil
	require.Equal(t, 4, count()) // only the other controller

	c.items = []*testv1alpha1.TestClaimed{obj}
	c.err = errors.New("list failed")
	require.Equal(t, 4, count())
	require.Equal(t, 1.0, testutil.ToFloat64(m.sink.readinessGauge.listErrors.WithLabelValues(testv1alpha1.Group, testv1alpha1.Version, "TestClaimed")))
	c.err = nil
	require.Equal(t, 12, count())
	cancel()
	require.NoError(t, <-done)
	require.Equal(t, 4, count())
}

func TestCachedConditionsFollowShardOwnership(t *testing.T) {
	sh, err := shard.Parse(shard.DefaultKey, []string{"east"})
	require.NoError(t, err)
	owner := shard.NewOwner(fake.NewClientBuilder().Build(), shard.OwnerConfig{
		Shard: sh, Instance: "worker", Identity: "pod", Namespace: "default",
		List: func(context.Context) (shard.Inventory, error) { return shard.Inventory{}, nil },
	})
	ctx := shard.NewContext(t.Context(), owner)
	obj := &testv1alpha1.TestClaimed{ObjectMeta: metav1.ObjectMeta{Name: "item", Labels: map[string]string{shard.DefaultKey: "east"}}}
	c := &conditionCache{items: []*testv1alpha1.TestClaimed{obj}}
	src := cachedConditions{gvk: testv1alpha1.TestClaimedGroupVersionKind, list: &testv1alpha1.TestClaimedList{}, conditions: []api.ConditionType{api.TypeReady}}
	count := func() int {
		ch := make(chan prometheus.Metric, 4)
		require.NoError(t, src.collect(ctx, c, ch))
		return len(ch)
	}
	require.Zero(t, count()) // pending
	require.NoError(t, owner.Sync(ctx))
	require.Equal(t, 4, count())
	obj.Labels[shard.DefaultKey] = "west"
	require.Zero(t, count())
}

func TestDisabledConditionsDoNotStartCollectorOrFallBackToGauges(t *testing.T) {
	for _, disabled := range []types.AchillesMetrics{types.AchillesResourceReadiness, types.AchillesResourceCondition} {
		t.Run(disabled.String(), func(t *testing.T) {
			reg := prometheus.NewRegistry()
			m := MustMakeMetricsWithOptions(scheme, reg, types.MetricsOptions{})
			obj := &testv1alpha1.TestClaimed{}
			mgr := &conditionManager{}
			opts := types.MetricsOptions{ConditionTypes: []api.ConditionType{api.TypeReady}, DisableMetrics: []types.AchillesMetrics{disabled}}
			require.NoError(t, m.CollectConditionsFromCache(mgr, obj, opts, nil))
			require.Nil(t, mgr.start)
			m.RecordReadiness(obj)
			got, err := reg.Gather()
			require.NoError(t, err)
			require.Empty(t, got)
		})
	}
}
