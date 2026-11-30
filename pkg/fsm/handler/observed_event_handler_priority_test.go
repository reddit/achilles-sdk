package handler_test

import (
	"context"
	"fmt"
	"testing"

	"github.com/google/go-cmp/cmp"
	"github.com/prometheus/client_golang/prometheus"
	ioprometheusclient "github.com/prometheus/client_model/go"
	"go.uber.org/zap"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta/testrestmapper"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/util/workqueue"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/controller/priorityqueue"
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	fsmhandler "github.com/reddit/achilles-sdk/pkg/fsm/handler"
	"github.com/reddit/achilles-sdk/pkg/fsm/metrics"
)

func TestObserveOwnerEventPriority(t *testing.T) {
	cases := []struct {
		name     string
		event    string
		initial  bool
		oldRV    string
		newRV    string
		priority int
	}{
		{name: "initial create", event: "create", initial: true, priority: handler.LowPriority},
		{name: "new create", event: "create"},
		{name: "unchanged update", event: "update", oldRV: "1", newRV: "1", priority: handler.LowPriority},
		{name: "changed update", event: "update", oldRV: "1", newRV: "2"},
		{name: "delete", event: "delete"},
		{name: "generic", event: "generic"},
	}
	for _, tc := range cases {
		for _, usePriority := range []bool{true, false} {
			t.Run(fmt.Sprintf("%s/priority=%t", tc.name, usePriority), func(t *testing.T) {
				h, reg := newObservedOwnerHandler(t)
				var q workqueue.TypedRateLimitingInterface[reconcile.Request]
				if usePriority {
					q = priorityqueue.New[reconcile.Request](t.Name())
				} else {
					q = workqueue.NewTypedRateLimitingQueue(workqueue.NewTypedItemExponentialFailureRateLimiter[reconcile.Request](0, 0))
				}
				defer q.ShutDown()

				child := ownedSecret("parent")
				child.ResourceVersion = tc.newRV
				ctx := context.TODO()
				switch tc.event {
				case "create":
					h.Create(ctx, event.CreateEvent{Object: child, IsInInitialList: tc.initial}, q)
				case "update":
					old := child.DeepCopy()
					old.ResourceVersion = tc.oldRV
					h.Update(ctx, event.UpdateEvent{ObjectOld: old, ObjectNew: child}, q)
				case "delete":
					h.Delete(ctx, event.DeleteEvent{Object: child}, q)
				case "generic":
					h.Generic(ctx, event.GenericEvent{Object: child}, q)
				}

				if got := q.Len(); got != 1 {
					t.Fatalf("queue length = %d, want 1", got)
				}
				var got queuedOwner
				want := queuedOwner{Request: reconcile.Request{NamespacedName: types.NamespacedName{Namespace: "test", Name: "parent"}}}
				if pq, ok := q.(priorityqueue.PriorityQueue[reconcile.Request]); ok {
					got.Request, got.Priority, got.Shutdown = pq.GetWithPriority()
					want.Priority = tc.priority
				} else {
					got.Request, got.Shutdown = q.Get()
				}
				q.Done(got.Request)
				if diff := cmp.Diff(want, got); diff != "" {
					t.Errorf("queued owner (-want +got):\n%s", diff)
				}
				assertOwnerTrigger(t, reg, tc.event)
			})
		}
	}
}

func TestObserveOwnerReplayAllowsNewRequest(t *testing.T) {
	h, _ := newObservedOwnerHandler(t)
	q := priorityqueue.New[reconcile.Request](t.Name())
	defer q.ShutDown()
	ctx := context.TODO()
	const replayCount = 2000
	wantReplay := make(map[reconcile.Request]queuedOwner, replayCount)
	for i := range replayCount {
		name := fmt.Sprintf("existing-%04d", i)
		req := reconcile.Request{NamespacedName: types.NamespacedName{Namespace: "test", Name: name}}
		wantReplay[req] = queuedOwner{Request: req, Priority: handler.LowPriority}
		h.Create(ctx, event.CreateEvent{Object: ownedSecret(name), IsInInitialList: true}, q)
	}
	h.Create(ctx, event.CreateEvent{Object: ownedSecret("new")}, q)
	if got := q.Len(); got != replayCount+1 {
		t.Fatalf("queue length = %d, want %d", got, replayCount+1)
	}
	var got queuedOwner
	got.Request, got.Priority, got.Shutdown = q.GetWithPriority()
	q.Done(got.Request)
	want := queuedOwner{Request: reconcile.Request{NamespacedName: types.NamespacedName{Namespace: "test", Name: "new"}}}
	if diff := cmp.Diff(want, got); diff != "" {
		t.Fatalf("first queued owner (-want +got):\n%s", diff)
	}
	gotReplay := make(map[reconcile.Request]queuedOwner, replayCount)
	for range replayCount {
		if q.Len() == 0 {
			t.Fatalf("queue drained after %d replayed owners, want %d", len(gotReplay), replayCount)
		}
		got.Request, got.Priority, got.Shutdown = q.GetWithPriority()
		q.Done(got.Request)
		if _, duplicate := gotReplay[got.Request]; duplicate {
			t.Fatalf("owner %s replayed more than once", got.Request)
		}
		gotReplay[got.Request] = got
	}
	if diff := cmp.Diff(wantReplay, gotReplay); diff != "" {
		t.Fatalf("replayed owners (-want +got):\n%s", diff)
	}
	if got := q.Len(); got != 0 {
		t.Errorf("queue length after replay = %d, want 0", got)
	}
}

type queuedOwner struct {
	Request  reconcile.Request
	Priority int
	Shutdown bool
}

func newObservedOwnerHandler(t *testing.T) (*fsmhandler.ObservedEventHandler, *prometheus.Registry) {
	t.Helper()
	scheme := runtime.NewScheme()
	if err := corev1.AddToScheme(scheme); err != nil {
		t.Fatalf("registering core scheme: %s", err)
	}
	reg := prometheus.NewRegistry()
	return fsmhandler.NewObservedEventHandler(
		zap.NewNop().Sugar(), scheme, controllerName, metrics.MustMakeMetrics(scheme, reg),
		handler.EnqueueRequestForOwner(scheme, testrestmapper.TestOnlyStaticRESTMapper(scheme), &corev1.ConfigMap{}, handler.OnlyControllerOwner()),
		fsmhandler.TriggerTypeChild,
	), reg
}

func ownedSecret(parent string) *corev1.Secret {
	return &corev1.Secret{ObjectMeta: metav1.ObjectMeta{
		Name: parent + "-secret", Namespace: "test",
		OwnerReferences: []metav1.OwnerReference{{APIVersion: "v1", Kind: "ConfigMap", Name: parent, Controller: ptr.To(true)}},
	}}
}

func assertOwnerTrigger(t *testing.T, reg *prometheus.Registry, eventType string) {
	t.Helper()
	assertExpectedCounterMetrics(t, reg, [][]*ioprometheusclient.LabelPair{{
		newLabelPair("group", ""), newLabelPair("version", "v1"), newLabelPair("kind", "Secret"),
		newLabelPair("event", eventType), newLabelPair("type", "child"), newLabelPair("reqName", "parent"),
		newLabelPair("reqNamespace", "test"), newLabelPair("controller", controllerName),
	}}, []*float64{ptr.To[float64](1)}, "achilles_trigger")
}
