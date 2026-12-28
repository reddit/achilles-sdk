package internal

import (
	"context"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap/zaptest"
	k8serrors "k8s.io/apimachinery/pkg/api/errors"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	"github.com/reddit/achilles-sdk/pkg/fsm/metrics"
	"github.com/reddit/achilles-sdk/pkg/fsm/types"
	testv1alpha1 "github.com/reddit/achilles-sdk/pkg/internal/tests/api/test/v1alpha1"
	"github.com/reddit/achilles-sdk/pkg/io"
	"github.com/reddit/achilles-sdk/pkg/meta"
)

// Once the finalizer is gone the object is too, so a finalizer state that asks for a requeue must keep it.
func TestReconcileKeepsFinalizerUntilFinalizerStatesStopRequeueing(t *testing.T) {
	type state = types.State[*testv1alpha1.TestClaim]

	for name, tc := range map[string]struct {
		result   types.Result
		wantNext bool
	}{
		"done and requeue":                               {result: types.DoneAndRequeueResult("waiting", time.Second)},
		"done and requeue after completion":              {result: types.DoneAndRequeueAfterCompletion("waiting", time.Second), wantNext: true},
		"done and requeue after completion with backoff": {result: types.DoneAndRequeueAfterCompletionWithBackoff("waiting"), wantNext: true},
	} {
		t.Run(name, func(t *testing.T) {
			ctx := context.Background()
			obj := newTestClaim()
			obj.SetFinalizers([]string{finalizerKey})

			apiClient := fake.NewClientBuilder().WithScheme(scheme).WithObjects(obj).WithStatusSubresource(obj).Build()
			require.NoError(t, apiClient.Delete(ctx, obj))

			m := metrics.MustMakeMetrics(scheme, prometheus.NewRegistry())
			m.InitializeForGVK(meta.MustGVKForObject(obj, scheme))

			result := tc.result
			ranNext := false
			next := &state{
				Name: "second",
				Transition: func(context.Context, *testv1alpha1.TestClaim, *types.OutputSet) (*state, types.Result) {
					ranNext = true
					return nil, types.DoneResult()
				},
			}
			finalizerState := &state{
				Name: "first",
				Transition: func(context.Context, *testv1alpha1.TestClaim, *types.OutputSet) (*state, types.Result) {
					return next, result
				},
			}

			r := NewFSMReconciler[testv1alpha1.TestClaim, *testv1alpha1.TestClaim](
				"test", zaptest.NewLogger(t).Sugar(),
				&io.ClientApplicator{Client: apiClient, Applicator: io.NewAPIPatchingApplicator(apiClient)},
				apiClient, scheme, nil, finalizerState, nil, m,
				types.ReconcilerOptions[testv1alpha1.TestClaim, *testv1alpha1.TestClaim]{},
			)
			req := reconcile.Request{NamespacedName: client.ObjectKeyFromObject(obj)}

			res, err := r.Reconcile(ctx, req)
			require.NoError(t, err)
			assert.False(t, res.IsZero())
			assert.Equal(t, tc.wantNext, ranNext)

			stored := &testv1alpha1.TestClaim{}
			require.NoError(t, apiClient.Get(ctx, req.NamespacedName, stored))
			assert.Contains(t, stored.GetFinalizers(), finalizerKey)

			// the object is released once the state no longer requeues
			result = types.DoneResult()
			res, err = r.Reconcile(ctx, req)
			require.NoError(t, err)
			assert.True(t, res.IsZero())
			assert.True(t, ranNext)
			assert.True(t, k8serrors.IsNotFound(apiClient.Get(ctx, req.NamespacedName, stored)))
		})
	}
}
