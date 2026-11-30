package handler

import (
	"context"

	"go.uber.org/zap"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/util/workqueue"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/priorityqueue"
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	"github.com/reddit/achilles-sdk/pkg/fsm/metrics"
	libmeta "github.com/reddit/achilles-sdk/pkg/meta"
)

var _ handler.EventHandler = &ObservedEventHandler{}

// ObservedEventHandler wraps the underlying controller-runtime implementation with logging and metrics.
type ObservedEventHandler struct {
	scheme         *runtime.Scheme
	log            *zap.SugaredLogger
	controllerName string
	metrics        *metrics.Metrics

	// underlying handler that requests get forwarded to
	handler     handler.EventHandler
	triggerType TriggerType
}

type observedQueue struct {
	workqueue.TypedRateLimitingInterface[reconcile.Request]
	handler    *ObservedEventHandler
	eventType  string
	triggerRef types.NamespacedName
	triggerGVK schema.GroupVersionKind
}

type observedPriorityQueue struct {
	*observedQueue
	priorityQueue priorityqueue.PriorityQueue[reconcile.Request]
}

// NewObservedEventHandler creates an ObservedEventHandler
// Due to controller runtime upstream changes, we must pass the triggerType in directly.
// For enqueueRequestForOwner, use TriggerTypeChild
// For EnqueueRequestForObject, use TriggerTypeSelf
// For enqueueRequestsFromMapFunc, use TriggerTypeRelative
func NewObservedEventHandler(
	log *zap.SugaredLogger,
	scheme *runtime.Scheme,
	controllerName string,
	metrics *metrics.Metrics,
	origHandler handler.EventHandler,
	triggerType TriggerType,
) *ObservedEventHandler {
	return &ObservedEventHandler{
		log:            log,
		scheme:         scheme,
		controllerName: controllerName,
		metrics:        metrics,
		handler:        origHandler,
		triggerType:    triggerType,
	}
}

func (h *ObservedEventHandler) Create(ctx context.Context, evt event.CreateEvent, q workqueue.TypedRateLimitingInterface[reconcile.Request]) {
	h.handler.Create(ctx, evt, h.observedQueue("create", evt.Object, q))
}

func (h *ObservedEventHandler) Update(ctx context.Context, evt event.UpdateEvent, q workqueue.TypedRateLimitingInterface[reconcile.Request]) {
	h.handler.Update(ctx, evt, h.observedQueue("update", evt.ObjectNew, q))
}

func (h *ObservedEventHandler) Delete(ctx context.Context, evt event.DeleteEvent, q workqueue.TypedRateLimitingInterface[reconcile.Request]) {
	h.handler.Delete(ctx, evt, h.observedQueue("delete", evt.Object, q))
}

func (h *ObservedEventHandler) Generic(ctx context.Context, evt event.GenericEvent, q workqueue.TypedRateLimitingInterface[reconcile.Request]) {
	h.handler.Generic(ctx, evt, h.observedQueue("generic", evt.Object, q))
}

func (h *ObservedEventHandler) observedQueue(
	eventType string,
	trigger client.Object,
	q workqueue.TypedRateLimitingInterface[reconcile.Request],
) workqueue.TypedRateLimitingInterface[reconcile.Request] {
	observed := &observedQueue{
		TypedRateLimitingInterface: q,
		handler:                    h,
		eventType:                  eventType,
		// ref to the object being reconciled (which may differ from the triggering object for owner ref based triggers)
		triggerRef: client.ObjectKeyFromObject(trigger),
		triggerGVK: libmeta.MustGVKForObject(trigger, h.scheme),
	}
	// Handlers need the priority interface to deprioritize initial-list and unchanged events.
	if pq, ok := q.(priorityqueue.PriorityQueue[reconcile.Request]); ok {
		return &observedPriorityQueue{observedQueue: observed, priorityQueue: pq}
	}
	return observed
}

func (q *observedQueue) Add(item reconcile.Request) {
	q.observeEvent(item)
	q.TypedRateLimitingInterface.Add(item)
}

func (q *observedPriorityQueue) AddWithOpts(opts priorityqueue.AddOpts, items ...reconcile.Request) {
	for _, item := range items {
		q.observeEvent(item)
	}
	q.priorityQueue.AddWithOpts(opts, items...)
}

func (q *observedPriorityQueue) GetWithPriority() (reconcile.Request, int, bool) {
	return q.priorityQueue.GetWithPriority()
}

// logs an event trigger
func (q *observedQueue) observeEvent(req reconcile.Request) {
	triggerGVK := q.triggerGVK
	triggerType := q.handler.triggerType.String()

	// record trigger metric
	q.handler.metrics.RecordTrigger(
		triggerGVK,
		req.NamespacedName,
		q.eventType,
		triggerType,
		q.handler.controllerName,
	)

	// log trigger metric
	q.handler.log.
		With(fieldNameRequestObjKey, req.String()).
		With(fieldNameEvent, q.eventType).
		With(fieldNameTriggerType, triggerType).
		With(fieldNameTriggerGroup, triggerGVK.Group).
		With(fieldNameTriggerVersion, triggerGVK.Version).
		With(fieldNameTriggerKind, triggerGVK.Kind).
		With(fieldNameRequestName, req.Name).
		With(fieldNameRequestNamespace, req.Namespace).
		Debug(triggerMessage)
}
