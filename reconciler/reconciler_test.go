// SPDX-FileCopyrightText: 2026 Blair Hamilton
// SPDX-License-Identifier: Apache-2.0

package reconciler_test

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/testutil"
	apimeta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/events"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	"github.com/blairham/k8s-controller-kit/plan"
	"github.com/blairham/k8s-controller-kit/reconciler"
)

// widget is a minimal plan-driven resource for the tests.
type widget struct {
	metav1.TypeMeta   `             json:",inline"`
	metav1.ObjectMeta `             json:"metadata,omitempty"`
	Spec              widgetSpec   `json:"spec"`
	Status            widgetStatus `json:"status"`
}

type widgetSpec struct {
	Want    []string `json:"want,omitempty"`
	Observe bool     `json:"observe,omitempty"`
	Revoke  bool     `json:"revoke,omitempty"`
}

type widgetStatus struct {
	LastApplied        *metav1.Time       `json:"lastApplied,omitempty"`
	LastPlanned        *metav1.Time       `json:"lastPlanned,omitempty"`
	Hash               string             `json:"hash,omitempty"`
	Conditions         []metav1.Condition `json:"conditions,omitempty"`
	Warnings           []string           `json:"warnings,omitempty"`
	Pending            []string           `json:"pending,omitempty"`
	Owned              []string           `json:"owned,omitempty"`
	ObservedGeneration int64              `json:"observedGeneration,omitempty"`
	Applied            int                `json:"applied,omitempty"`
	PendingCount       int                `json:"pendingCount"`
}

func (w *widget) DeepCopyObject() runtime.Object {
	out := *w
	w.DeepCopyInto(&out.ObjectMeta)
	out.Spec.Want = append([]string(nil), w.Spec.Want...)
	out.Status.Conditions = append([]metav1.Condition(nil), w.Status.Conditions...)
	out.Status.Warnings = append([]string(nil), w.Status.Warnings...)
	out.Status.Pending = append([]string(nil), w.Status.Pending...)
	out.Status.Owned = append([]string(nil), w.Status.Owned...)
	if w.Status.LastApplied != nil {
		out.Status.LastApplied = w.Status.LastApplied.DeepCopy()
	}
	if w.Status.LastPlanned != nil {
		out.Status.LastPlanned = w.Status.LastPlanned.DeepCopy()
	}
	return &out
}

type widgetList struct {
	metav1.TypeMeta `         json:",inline"`
	metav1.ListMeta `         json:"metadata,omitempty"`
	Items           []widget `json:"items"`
}

func (l *widgetList) DeepCopyObject() runtime.Object {
	out := &widgetList{TypeMeta: l.TypeMeta}
	l.DeepCopyInto(&out.ListMeta)
	for i := range l.Items {
		w, _ := l.Items[i].DeepCopyObject().(*widget)
		out.Items = append(out.Items, *w)
	}
	return out
}

var gv = schema.GroupVersion{Group: "test.k8s-controller-kit.io", Version: "v1"}

// target is a fake system: a set of items, some of which refuse to be created.
type target struct {
	planErr error
	have    map[string]bool
	refuse  map[string]bool
	// fresh holds items created since the last plan, while lagOnce is set.
	fresh   map[string]bool
	log     []string
	opened  int
	revoked bool
	prune   bool
	// lagOnce hides items from the first plan after they are created, as a
	// broker's metadata lags the topics it has just created.
	lagOnce bool
}

type step struct {
	t          *target
	item       string
	bestEffort bool
	remove     bool
}

func (s step) Describe() string {
	if s.remove {
		return "DELETE " + s.item
	}
	return "CREATE " + s.item
}
func (step) Rationale() string    { return "" }
func (s step) IsBestEffort() bool { return s.bestEffort }
func (step) Tolerates(error) bool { return false }
func (s step) Apply(context.Context) error {
	s.t.log = append(s.t.log, s.Describe())
	if s.remove {
		delete(s.t.have, s.item)
		s.t.revoked = true
		return nil
	}
	if s.t.refuse[s.item] {
		return fmt.Errorf("refused %s", s.item)
	}
	s.t.have[s.item] = true
	if s.t.lagOnce {
		if s.t.fresh == nil {
			s.t.fresh = map[string]bool{}
		}
		s.t.fresh[s.item] = true
	}
	return nil
}

type session struct {
	t *target
	w *widget
}

func (s session) Plan(context.Context) (*plan.Plan, error) {
	if s.t.planErr != nil {
		return nil, s.t.planErr
	}
	var p plan.Plan
	for _, item := range s.w.Spec.Want {
		if s.t.fresh[item] {
			delete(s.t.fresh, item) // seen as missing once, then present
			p.Add(step{t: s.t, item: item, bestEffort: strings.HasPrefix(item, "soft-")})
			continue
		}
		if !s.t.have[item] {
			p.Add(step{t: s.t, item: item, bestEffort: strings.HasPrefix(item, "soft-")})
		}
	}
	return &p, nil
}

func (s session) RevokePlan(context.Context) (*plan.Plan, error) {
	var p plan.Plan
	for _, item := range s.w.Spec.Want {
		p.Add(step{t: s.t, item: item, remove: true})
	}
	return &p, nil
}

func (session) Close() error { return nil }

type harness struct {
	c       client.Client
	r       *reconciler.Reconciler[*widget]
	t       *target
	reg     *prometheus.Registry
	metrics *reconciler.Metrics
	events  *events.FakeRecorder
}

const finalizer = "test.k8s-controller-kit.io/revoke"

func newHarness(tb testing.TB, w *widget) *harness {
	tb.Helper()
	s := runtime.NewScheme()
	s.AddKnownTypes(gv, &widget{}, &widgetList{})
	metav1.AddToGroupVersion(s, gv)

	w.Name, w.Namespace = "w", "ns"
	c := fake.NewClientBuilder().WithScheme(s).WithStatusSubresource(&widget{}).WithObjects(w).Build()
	tgt := &target{have: map[string]bool{}, refuse: map[string]bool{}}
	reg := prometheus.NewRegistry()
	m := reconciler.NewMetrics(reg, reconciler.MetricsConfig{Prefix: "test", Kind: "Widget", Noun: "operation"})
	rec := events.NewFakeRecorder(100)
	r := &reconciler.Reconciler[*widget]{
		Client:   c,
		Recorder: rec,
		Name:     "widget",
		New:      func() *widget { return &widget{} },
		Open: func(_ context.Context, w *widget) (reconciler.Session, error) {
			tgt.opened++
			if tgt.prune {
				return pruningSession{session{t: tgt, w: w}}, nil
			}
			return session{t: tgt, w: w}, nil
		},
		Observing:      func(w *widget) bool { return w.Spec.Observe },
		RevokeOnDelete: func(w *widget) bool { return w.Spec.Revoke },
		StatusOf: func(w *widget) reconciler.Status {
			st := &w.Status
			return reconciler.Status{
				Conditions:         &st.Conditions,
				ObservedGeneration: &st.ObservedGeneration,
				AppliedPlanHash:    &st.Hash,
				LastAppliedTime:    &st.LastApplied,
				Applied:            &st.Applied,
				Warnings:           &st.Warnings,
				PendingCount:       &st.PendingCount,
				Pending:            &st.Pending,
				LastPlannedTime:    &st.LastPlanned,
				Owned:              &st.Owned,
			}
		},
		Finalizer: finalizer,
		Metrics:   m,
		Noun:      "operation",
		Target:    "cluster",
	}
	return &harness{c: c, r: r, t: tgt, reg: reg, metrics: m, events: rec}
}

func (h *harness) reconcile(tb testing.TB) (ctrl.Result, error) {
	tb.Helper()
	return h.r.Reconcile(
		context.Background(),
		ctrl.Request{NamespacedName: types.NamespacedName{Namespace: "ns", Name: "w"}},
	)
}

// emitted drains the events recorded so far.
func (h *harness) emitted() []string {
	var got []string
	for {
		select {
		case e := <-h.events.Events:
			got = append(got, e)
		default:
			return got
		}
	}
}

func (h *harness) get(tb testing.TB) *widget {
	tb.Helper()
	var w widget
	if err := h.c.Get(context.Background(), types.NamespacedName{Namespace: "ns", Name: "w"}, &w); err != nil {
		tb.Fatalf("get: %v", err)
	}
	return &w
}

func cond(tb testing.TB, w *widget, typ string) metav1.Condition {
	tb.Helper()
	c := apimeta.FindStatusCondition(w.Status.Conditions, typ)
	if c == nil {
		tb.Fatalf("no %s condition in %+v", typ, w.Status.Conditions)
	}
	return *c
}

func gauge(tb testing.TB, reg *prometheus.Registry, name string) float64 {
	tb.Helper()
	mfs, err := reg.Gather()
	if err != nil {
		tb.Fatal(err)
	}
	for _, mf := range mfs {
		if mf.GetName() == name {
			return mf.GetMetric()[0].GetGauge().GetValue()
		}
	}
	tb.Fatalf("no series %s", name)
	return 0
}

func TestEnforceAppliesAndConverges(t *testing.T) {
	t.Parallel()
	h := newHarness(t, &widget{Spec: widgetSpec{Want: []string{"a", "b"}}})

	res, err := h.reconcile(t)
	if err != nil {
		t.Fatal(err)
	}
	if res.RequeueAfter != reconciler.DefaultDriftInterval {
		t.Errorf("RequeueAfter = %v, want the drift interval", res.RequeueAfter)
	}
	if !h.t.have["a"] || !h.t.have["b"] {
		t.Fatalf("target = %v, want a and b created", h.t.have)
	}
	w := h.get(t)
	if c := cond(t, w, reconciler.ConditionReady); c.Status != metav1.ConditionTrue || c.Reason != "Applied" ||
		c.Message != "applied 2 operation(s)" {
		t.Errorf("Ready = %+v", c)
	}
	if c := cond(t, w, reconciler.ConditionConverged); c.Status != metav1.ConditionTrue ||
		c.Message != "the cluster matches the spec; nothing is pending" {
		t.Errorf("Converged = %+v", c)
	}
	if w.Status.Applied != 2 || w.Status.Hash == "" || w.Status.LastApplied == nil || w.Status.LastPlanned == nil {
		t.Errorf("status = %+v", w.Status)
	}
	if w.Status.PendingCount != 0 || len(w.Finalizers) != 0 {
		t.Errorf("pending = %d, finalizers = %v", w.Status.PendingCount, w.Finalizers)
	}
	if got := gauge(t, h.reg, "test_access_ready"); got != 1 {
		t.Errorf("ready gauge = %v", got)
	}
	if got := testutil.CollectAndCount(h.reg, "test_access_pending_operations"); got != 1 {
		t.Errorf("pending series = %d, want 1", got)
	}

	// A second reconcile has nothing to do.
	if _, err := h.reconcile(t); err != nil {
		t.Fatal(err)
	}
	if w := h.get(t); w.Status.Applied != 0 {
		t.Errorf("converged reconcile applied %d", w.Status.Applied)
	}
}

func TestObserveNeverApplies(t *testing.T) {
	t.Parallel()
	h := newHarness(t, &widget{Spec: widgetSpec{Observe: true, Revoke: true, Want: []string{"a"}}})

	if _, err := h.reconcile(t); err != nil {
		t.Fatal(err)
	}
	if len(h.t.have) != 0 {
		t.Fatalf("observe changed the target: %v", h.t.have)
	}
	w := h.get(t)
	if c := cond(t, w, reconciler.ConditionReady); c.Reason != "Observed" || c.Status != metav1.ConditionTrue {
		t.Errorf("Ready = %+v", c)
	}
	if c := cond(t, w, reconciler.ConditionConverged); c.Status != metav1.ConditionFalse ||
		c.Message != "1 operation(s) pending, first: CREATE a" {
		t.Errorf("Converged = %+v", c)
	}
	if w.Status.PendingCount != 1 || len(w.Status.Pending) != 1 || w.Status.Pending[0] != "CREATE a" {
		t.Errorf("pending = %d %v", w.Status.PendingCount, w.Status.Pending)
	}
	// Observe never revokes, so it never needs the finalizer.
	if len(w.Finalizers) != 0 {
		t.Errorf("finalizers = %v, want none in Observe", w.Finalizers)
	}
}

func TestBestEffortFailureIsAWarningAndStaysPending(t *testing.T) {
	t.Parallel()
	h := newHarness(t, &widget{Spec: widgetSpec{Want: []string{"a", "soft-b"}}})
	h.t.refuse["soft-b"] = true

	if _, err := h.reconcile(t); err != nil {
		t.Fatal(err)
	}
	w := h.get(t)
	if c := cond(t, w, reconciler.ConditionReady); c.Reason != "AppliedWithWarnings" ||
		c.Message != "applied 1 operation(s), 1 skipped" {
		t.Errorf("Ready = %+v", c)
	}
	if len(w.Status.Warnings) != 1 || !strings.Contains(w.Status.Warnings[0], "refused soft-b") {
		t.Errorf("warnings = %v", w.Status.Warnings)
	}
	// The re-plan after applying is what reports the gap.
	if c := cond(t, w, reconciler.ConditionConverged); c.Status != metav1.ConditionFalse {
		t.Errorf("Converged = %+v, want False", c)
	}
	if got := gauge(t, h.reg, "test_access_warnings"); got != 1 {
		t.Errorf("warnings gauge = %v", got)
	}
	if got := h.emitted(); len(got) != 1 ||
		got[0] != "Warning PartiallyApplied 1 best-effort operation(s) were skipped (see status.warnings)" {
		t.Errorf("events = %q", got)
	}
}

func TestFatalApplyFailsTheReconcile(t *testing.T) {
	t.Parallel()
	h := newHarness(t, &widget{Spec: widgetSpec{Want: []string{"a"}}})
	h.t.refuse["a"] = true

	if _, err := h.reconcile(t); err == nil {
		t.Fatal("want an error for the work queue to retry")
	}
	w := h.get(t)
	if c := cond(t, w, reconciler.ConditionReady); c.Status != metav1.ConditionFalse || c.Reason != "ApplyFailed" {
		t.Errorf("Ready = %+v", c)
	}
	if got := gauge(t, h.reg, "test_access_ready"); got != 0 {
		t.Errorf("ready gauge = %v, want 0", got)
	}
	if got := h.emitted(); len(got) != 1 || !strings.HasPrefix(got[0], "Warning ApplyFailed ") {
		t.Errorf("events = %q", got)
	}
}

// A failed reconcile moves ObservedGeneration to the new generation, so nothing
// on the status may still carry the previous generation's plan. Before this,
// Converged=False and Pending kept naming a refusal the new spec no longer
// asked for, and a client waiting on ObservedGeneration read it as current.
func TestFailureDoesNotLeaveThePreviousGenerationsPlan(t *testing.T) {
	t.Parallel()
	h := newHarness(t, &widget{Spec: widgetSpec{Want: []string{"a", "soft-b"}}})
	h.t.refuse["soft-b"] = true
	if _, err := h.reconcile(t); err != nil {
		t.Fatal(err)
	}
	if w := h.get(
		t,
	); len(w.Status.Pending) != 1 ||
		cond(t, w, reconciler.ConditionConverged).Status != metav1.ConditionFalse {
		t.Fatalf("setup: want soft-b pending, got %+v", w.Status)
	}

	w := h.get(t)
	w.Spec.Want = []string{"a", "c"}
	w.Generation++
	if err := h.c.Update(context.Background(), w); err != nil {
		t.Fatal(err)
	}
	h.t.refuse["c"] = true
	if _, err := h.reconcile(t); err == nil {
		t.Fatal("want the fatal apply of c to fail the reconcile")
	}

	w = h.get(t)
	if w.Status.ObservedGeneration != w.Generation {
		t.Fatalf("observedGeneration = %d, want %d", w.Status.ObservedGeneration, w.Generation)
	}
	if c := cond(t, w, reconciler.ConditionReady); c.Status != metav1.ConditionFalse || c.Reason != "ApplyFailed" {
		t.Errorf("Ready = %+v", c)
	}
	if c := cond(t, w, reconciler.ConditionConverged); c.Status != metav1.ConditionUnknown ||
		c.ObservedGeneration != w.Generation || strings.Contains(c.Message, "soft-b") {
		t.Errorf("Converged = %+v, want Unknown for this generation", c)
	}
	if w.Status.PendingCount != 0 || len(w.Status.Pending) != 0 {
		t.Errorf("pending = %d %v, want none: no plan for this generation succeeded", w.Status.PendingCount, w.Status.Pending)
	}
	if len(w.Status.Warnings) != 0 {
		t.Errorf("warnings = %v, want none: they named the previous generation's refusal", w.Status.Warnings)
	}
}

func TestPlanErrorIsPlanFailed(t *testing.T) {
	t.Parallel()
	h := newHarness(t, &widget{Spec: widgetSpec{Want: []string{"a"}}})
	h.t.planErr = errors.New("cluster unreachable")

	if _, err := h.reconcile(t); err == nil {
		t.Fatal("want an error")
	}
	if c := cond(t, h.get(t), reconciler.ConditionReady); c.Reason != "PlanFailed" || c.Message != "cluster unreachable" {
		t.Errorf("Ready = %+v", c)
	}
}

func TestRevokeOnDeleteRunsTheRevokePlan(t *testing.T) {
	t.Parallel()
	h := newHarness(t, &widget{Spec: widgetSpec{Revoke: true, Want: []string{"a"}}})

	if _, err := h.reconcile(t); err != nil {
		t.Fatal(err)
	}
	if w := h.get(t); len(w.Finalizers) != 1 || w.Finalizers[0] != finalizer {
		t.Fatalf("finalizers = %v", w.Finalizers)
	}
	if err := h.c.Delete(context.Background(), h.get(t)); err != nil {
		t.Fatal(err)
	}
	if _, err := h.reconcile(t); err != nil {
		t.Fatal(err)
	}
	if !h.t.revoked || h.t.have["a"] {
		t.Errorf("revoke did not run: %+v", h.t)
	}
	var w widget
	err := h.c.Get(context.Background(), types.NamespacedName{Namespace: "ns", Name: "w"}, &w)
	if err == nil {
		t.Errorf("resource still present with finalizers %v", w.Finalizers)
	}
	// The resource is gone, so its series must be too.
	if got := testutil.CollectAndCount(h.reg); got != 0 {
		t.Errorf("%d series left after delete", got)
	}
}

func TestPendingIsCappedButCountIsExact(t *testing.T) {
	t.Parallel()
	want := make([]string, 60)
	for i := range want {
		want[i] = fmt.Sprintf("i%02d", i)
	}
	h := newHarness(t, &widget{Spec: widgetSpec{Observe: true, Want: want}})
	if _, err := h.reconcile(t); err != nil {
		t.Fatal(err)
	}
	w := h.get(t)
	if w.Status.PendingCount != 60 || len(w.Status.Pending) != 50 {
		t.Errorf("pending = %d, listed %d; want 60 and 50", w.Status.PendingCount, len(w.Status.Pending))
	}
}

func TestNilMetricsIsAllowed(t *testing.T) {
	t.Parallel()
	h := newHarness(t, &widget{Spec: widgetSpec{Want: []string{"a"}}})
	h.r.Metrics = nil
	if _, err := h.reconcile(t); err != nil {
		t.Fatal(err)
	}
}

// The re-plan right after an apply can see what was just applied as still
// missing (a broker's metadata catching up with topics it has just created).
// Status writes do not reconcile, so returning the drift interval there left
// the resource Converged=False for an hour: k5s rigs on kafka-access-controller
// 0.0.4 timed out with every topic "pending" that was already on the broker.
func TestPendingAfterApplyIsReplannedSoon(t *testing.T) {
	t.Parallel()
	h := newHarness(t, &widget{Spec: widgetSpec{Want: []string{"a", "b"}}})
	h.t.lagOnce = true

	res, err := h.reconcile(t)
	if err != nil {
		t.Fatal(err)
	}
	if c := cond(t, h.get(t), reconciler.ConditionConverged); c.Status != metav1.ConditionFalse {
		t.Fatalf("Converged = %+v, want False while the target lags", c)
	}
	if res.RequeueAfter != reconciler.DefaultPendingRetry {
		t.Fatalf("RequeueAfter = %v, want %v: a pending re-plan must be looked at again soon",
			res.RequeueAfter, reconciler.DefaultPendingRetry)
	}

	// The requeue sees the target caught up: converged, back to the drift interval.
	res, err = h.reconcile(t)
	if err != nil {
		t.Fatal(err)
	}
	if c := cond(t, h.get(t), reconciler.ConditionConverged); c.Status != metav1.ConditionTrue {
		t.Fatalf("Converged = %+v, want True once the target caught up", c)
	}
	if res.RequeueAfter != reconciler.DefaultDriftInterval {
		t.Fatalf("RequeueAfter = %v, want the drift interval once converged", res.RequeueAfter)
	}
}

// A step that stays pending for good (a refused best-effort one) must not
// re-apply every few seconds: the retry doubles up to the drift interval, and
// starts over once the resource converges.
func TestPendingRetryBacksOffToTheDriftInterval(t *testing.T) {
	t.Parallel()
	h := newHarness(t, &widget{Spec: widgetSpec{Want: []string{"a", "soft-b"}}})
	h.t.refuse["soft-b"] = true
	h.r.PendingRetry = time.Minute
	h.r.DriftInterval = 10 * time.Minute

	got := make([]time.Duration, 0, 6)
	for range 6 {
		res, err := h.reconcile(t)
		if err != nil {
			t.Fatal(err)
		}
		got = append(got, res.RequeueAfter)
	}
	want := []time.Duration{
		time.Minute, 2 * time.Minute, 4 * time.Minute, 8 * time.Minute,
		10 * time.Minute, 10 * time.Minute,
	}
	if !slices.Equal(got, want) {
		t.Fatalf("RequeueAfter sequence = %v, want %v", got, want)
	}

	// Converging resets the streak: the next pending pass starts at PendingRetry.
	delete(h.t.refuse, "soft-b")
	if res, err := h.reconcile(t); err != nil || res.RequeueAfter != 10*time.Minute {
		t.Fatalf("converged reconcile = %v, %v; want the drift interval", res.RequeueAfter, err)
	}
	h.t.lagOnce = true
	w := h.get(t)
	w.Spec.Want = append(w.Spec.Want, "c")
	if err := h.c.Update(context.Background(), w); err != nil {
		t.Fatal(err)
	}
	if res, err := h.reconcile(t); err != nil || res.RequeueAfter != time.Minute {
		t.Fatalf("first pending pass after converging = %v, %v; want PendingRetry again", res.RequeueAfter, err)
	}
}

// Observe applies nothing, so it has nothing to retry: it keeps the drift interval.
func TestObserveKeepsTheDriftInterval(t *testing.T) {
	t.Parallel()
	h := newHarness(t, &widget{Spec: widgetSpec{Want: []string{"a"}, Observe: true}})
	res, err := h.reconcile(t)
	if err != nil {
		t.Fatal(err)
	}
	if res.RequeueAfter != reconciler.DefaultDriftInterval {
		t.Fatalf("RequeueAfter = %v, want the drift interval in observe mode", res.RequeueAfter)
	}
}
