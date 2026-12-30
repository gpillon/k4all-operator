package controller

import (
	"context"
	"fmt"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// The Host of a machine that became a node here stays in Cloister as long as
// the node is there: it keeps the machine from being taken for a free one, and
// Cloister's own administrators cannot delete it. When the Node was deleted
// for good, the operator deletes the Host too. Nothing on the machine changes.
const (
	hostJoined = "Joined"
	// goneNodeAfter is how long a Node must be away. A kubelet whose Node
	// was deleted by mistake makes it again when it starts.
	goneNodeAfter = time.Hour
	goneNodePoll  = 5 * time.Minute
)

// keepHosts runs until ctx ends. What it knows of the time is in its memory: a
// new process of the operator waits the whole time again.
func (r *NodeJoinReconciler) keepHosts(ctx context.Context) error {
	gone := map[types.UID]time.Time{}
	for {
		if err := r.releaseHosts(ctx, gone); err != nil && ctx.Err() == nil {
			ctrl.LoggerFrom(ctx).Error(err, "the machines of Cloister whose node is gone")
		}
		select {
		case <-ctx.Done():
			return nil
		case <-time.After(goneNodePoll):
		}
	}
}

// releaseHosts deletes the Hosts whose Node has been away for goneNodeAfter.
// gone says since when, and is kept by the caller.
func (r *NodeJoinReconciler) releaseHosts(ctx context.Context, gone map[types.UID]time.Time) error {
	list := &unstructured.UnstructuredList{}
	list.SetGroupVersionKind(cloisterHostKind)
	err := r.reader().List(ctx, list, client.InNamespace(cloisterNamespace))
	if meta.IsNoMatchError(err) || apierrors.IsNotFound(err) {
		return nil // no Cloister here
	} else if err != nil {
		return err
	}
	hosts, newest := map[int]*cloisterHost{}, map[string]time.Time{}
	for i := range list.Items {
		h := &cloisterHost{}
		if err := runtime.DefaultUnstructuredConverter.FromUnstructured(list.Items[i].Object, h); err != nil {
			return fmt.Errorf("read the Host %s: %w", list.Items[i].GetName(), err)
		}
		k := h.Status.K4all
		if k == nil || k.Step != hostJoined || k.NodeName == "" {
			continue
		}
		hosts[i] = h
		if k.Since.After(newest[k.NodeName]) {
			newest[k.NodeName] = k.Since.Time
		}
	}
	away := map[types.UID]bool{}
	for i, h := range hosts {
		u, k := &list.Items[i], h.Status.K4all
		err := r.reader().Get(ctx, types.NamespacedName{Name: k.NodeName}, &corev1.Node{})
		if client.IgnoreNotFound(err) != nil {
			return err
		}
		// Another machine can have the name by now: the last one that joined.
		if err == nil && !k.Since.Time.Before(newest[k.NodeName]) {
			continue
		}
		uid, version := u.GetUID(), u.GetResourceVersion()
		away[uid] = true
		since, known := gone[uid]
		if !known {
			gone[uid] = r.now()
			continue
		}
		if r.now().Sub(since) < goneNodeAfter {
			continue
		}
		err = r.Delete(ctx, u, client.Preconditions{UID: &uid, ResourceVersion: &version})
		if apierrors.IsConflict(err) {
			continue // it changed in this moment, and is looked at again
		}
		if client.IgnoreNotFound(err) != nil {
			return fmt.Errorf("delete the Host %s: %w", u.GetName(), err)
		}
		ctrl.LoggerFrom(ctx).Info("deleted the Host of a node that is gone", "host", u.GetName(), "node", k.NodeName)
	}
	for uid := range gone {
		if !away[uid] {
			delete(gone, uid) // the Node is back, or the Host is gone
		}
	}
	return nil
}
