package controller

import (
	"context"
	"strings"
	"testing"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/tools/events"
	"sigs.k8s.io/controller-runtime/pkg/client"

	k4allv1alpha1 "github.com/gpillon/k4all-operator/api/v1alpha1"
)

// unmanagedObject is the object of the "restored" component: what 1.x
// installed, which the operator never applied.
const unmanagedObject = `apiVersion: v1
kind: ConfigMap
metadata:
  name: restored
  namespace: default
`

// drainEvents are the Events the fake recorder holds now.
func drainEvents(rec *events.FakeRecorder) []string {
	var out []string
	for {
		select {
		case e := <-rec.Events:
			out = append(out, e)
		default:
			return out
		}
	}
}

// #104: management Unmanaged → Removed. The operator never uninstalls a
// component it does not manage (a component restored from 1.x starts
// Unmanaged): it refuses, says to switch it to Managed first, and the
// status never says Removed while the component's objects run.
func TestReconcile_UnmanagedToRemovedIsRefused(t *testing.T) {
	ctx := context.Background()
	spec := k4allv1alpha1.ComponentSpec{
		Type: k4allv1alpha1.ComponentTypeManifest, Version: "v1.0.0",
		Management: k4allv1alpha1.ComponentManagementRemoved, InlineManifests: []string{unmanagedObject},
	}
	cl := newCluster(t,
		map[string]k4allv1alpha1.ComponentSpec{"restored": spec},
		map[string]k4allv1alpha1.ComponentStatus{"restored": {
			State: k4allv1alpha1.ComponentStateUnmanaged, Message: "lifecycle not managed by operator",
		}},
	)
	rec := events.NewFakeRecorder(10)
	cl.r.Recorder = rec
	cm := &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: "restored", Namespace: "default"}}
	if err := cl.c.Create(ctx, cm); err != nil {
		t.Fatal(err)
	}

	cl.reconcile()

	st := cl.manifest().Status.Components["restored"]
	if st.State != k4allv1alpha1.ComponentStateUnmanaged {
		t.Fatalf("state %s (%q), want Unmanaged: the operator does not manage it, and it still runs", st.State, st.Message)
	}
	if !strings.HasPrefix(st.Message, uninstallRefusedPrefix) || !strings.Contains(st.Message, "switch it to Managed first") {
		t.Errorf("message %q, want %q and the way on", st.Message, uninstallRefusedPrefix)
	}
	if err := cl.c.Get(ctx, client.ObjectKeyFromObject(cm), &corev1.ConfigMap{}); err != nil {
		t.Errorf("the component's object: %v, want it left in place", err)
	}
	if ready := readyCondition(t, cl.c); ready.Status != metav1.ConditionFalse || ready.Reason != uninstallRefusedReason ||
		!strings.Contains(ready.Message, "restored") {
		t.Errorf("Ready %s/%s %q, want False/UninstallRefused naming the component", ready.Status, ready.Reason, ready.Message)
	}
	got := drainEvents(rec)
	if len(got) != 1 || !strings.Contains(got[0], "Warning") || !strings.Contains(got[0], "RemovalRefused") ||
		!strings.Contains(got[0], "switch it to Managed first") {
		t.Errorf("events %q, want one Warning RemovalRefused", got)
	}

	// The next reconciles change nothing and announce nothing again.
	cl.reconcile()
	if again := cl.manifest().Status.Components["restored"]; again != st {
		t.Errorf("status changed at the next reconcile: %+v, was %+v", again, st)
	}
	if got := drainEvents(rec); len(got) != 0 {
		t.Errorf("events %q at the next reconcile, want none", got)
	}

	// Back to Unmanaged: as before, the refusal goes.
	cl.updateSpec("restored", func(s *k4allv1alpha1.ComponentSpec) { s.Management = k4allv1alpha1.ComponentManagementUnmanaged })
	cl.reconcile()
	if st := cl.manifest().Status.Components["restored"]; st.State != k4allv1alpha1.ComponentStateUnmanaged ||
		st.Message != "lifecycle not managed by operator" {
		t.Errorf("back to Unmanaged: %s %q", st.State, st.Message)
	}
	if ready := readyCondition(t, cl.c); ready.Reason == uninstallRefusedReason {
		t.Errorf("Ready still %s %q", ready.Reason, ready.Message)
	}
}

// A static pod whose manifest the operator did not write is Unmanaged in
// the status under management Managed (staticPodResult): it is not removed
// either, and the message says what to do instead.
func TestReconcile_AForeignStaticPodIsNotMarkedRemoved(t *testing.T) {
	cl := newCluster(t,
		map[string]k4allv1alpha1.ComponentSpec{"vip": {
			Type: k4allv1alpha1.ComponentTypeStaticPod, Version: "v1", Image: "example.com/vip:v1",
			Management: k4allv1alpha1.ComponentManagementRemoved,
		}},
		map[string]k4allv1alpha1.ComponentStatus{"vip": {
			State:   k4allv1alpha1.ComponentStateUnmanaged,
			Message: "vip: its static pod manifest was not written by the k4all-operator: left alone",
		}},
	)

	cl.reconcile()

	st := cl.manifest().Status.Components["vip"]
	if st.State != k4allv1alpha1.ComponentStateUnmanaged || !strings.HasPrefix(st.Message, uninstallRefusedPrefix) ||
		!strings.Contains(st.Message, "static pod manifest") {
		t.Errorf("%s %q, want Unmanaged, refused, naming the manifest", st.State, st.Message)
	}
}
