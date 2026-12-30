package controller

import (
	"slices"

	corev1 "k8s.io/api/core/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	k4allv1alpha1 "github.com/gpillon/k4all-operator/api/v1alpha1"
)

// The undo of a change that nobody confirmed, as the nodes tell it: which node
// has such a change (nodeNNCP.carries), whatever an object's status says, and
// what a node has that could not be taken back (undoNote).

// confirmedBase names the last confirmed spec of a bridge or of a network, ""
// when there is none: a change that is on a node is unconfirmed as long as this
// is what it was when the node was written.
func confirmedBase(obj client.Object) string {
	last := obj.GetAnnotations()[k4allv1alpha1.NetworkLastConfirmedSpecAnnotation]
	if last == "" {
		return ""
	}
	return hashHex([]byte(last), 16)
}

// unconfirmed tells whether an object has a change that waits for its
// confirmation, or will.
func unconfirmed[S any](obj client.Object, spec *S) bool {
	annotations := obj.GetAnnotations()
	_, asked := annotations[k4allv1alpha1.NetworkConfirmTimeoutAnnotation]
	return asked && obj.GetDeletionTimestamp().IsZero() && !acceptsNodes(annotations, obj.GetGeneration()) &&
		!sameSpec(annotations[k4allv1alpha1.NetworkLastConfirmedSpecAnnotation], spec)
}

// changedNames are the bridges and the network interfaces that are not the
// same in both.
func changedNames(a, b nodeIntent) []string {
	return append(differing(a.Bridges, b.Bridges, func(b bridgeIntent) string { return b.Name }),
		differing(a.Ports, b.Ports, func(p portIntent) string { return p.Name })...)
}

// unconfirmedOn is what the NNCP of a node, written for p, has of changes that
// nobody confirmed (networkUnconfirmedAnnotation): those it makes, and those
// that the one before it made. One whose undo the node cannot take, because it
// has no plan for it, stays among them.
func (w *networkWorld) unconfirmedOn(node string, p *nodePlan) map[string]string {
	was, before := nodeIntent{}, map[string]string{}
	if nncp := w.nncps[node]; nncp != nil {
		was, before = nncp.applied, nncp.unconfirmed
	}
	changes, out := changedNames(was, p.intent), map[string]string{}
	add := func(name string, obj client.Object, open bool) {
		base := confirmedBase(obj)
		had, ok := before[name]
		if changed := slices.Contains(changes, name); (open && changed) || (ok && had == base && (open || !changed)) {
			out[name] = base
		}
	}
	for i := range w.bridges {
		b := &w.bridges[i]
		add(b.Name, b, unconfirmed(b, &b.Spec))
	}
	for i := range w.networks {
		n := &w.networks[i]
		add(networkInterfaceName(n.Name), n, unconfirmed(n, &n.Spec))
	}
	return out
}

// carries tells whether the node has a change of the bridge or the interface
// name that nobody has confirmed since: its NNCP was written with it on the
// last confirmed spec base. Not when nmstate failed that very change, and put
// the node back.
func (n *nodeNNCP) carries(name, base string) bool {
	if on, ok := n.unconfirmed[name]; !ok || on != base {
		return false
	}
	return n.state != nncpFailing || n.written == nil || !slices.Contains(changedNames(n.applied, *n.written), name)
}

// carries tells whether a node has a change of the object that nobody has
// confirmed since; name is the object's on the nodes.
func (w *networkWorld) carries(name string, obj client.Object) bool {
	base := confirmedBase(obj)
	for _, nncp := range w.nncps {
		if nncp.carries(name, base) {
			return true
		}
	}
	return false
}

// isBusy puts what keeps the nodes busy into the world, as the time to confirm a
// change reads it; undoPasses is nodesBusy's.
func (w *networkWorld) isBusy(busy string, undoPasses bool) {
	w.undoPasses, w.hopToStart = undoPasses, hopToStart(w.nodes)
	w.stands = undoPasses || (busy != "" && !w.hopToStart && syncInWork(w.nodes) == "")
}

// hopToStart tells whether a node is drained for an upgrade's hop that
// k4all-upgrade has not started there: it waits for the confirmation of a
// network change before it does, and no more once it has.
func hopToStart(nodes []corev1.Node) bool {
	return slices.ContainsFunc(nodes, func(n corev1.Node) bool {
		return n.Annotations[k4allv1alpha1.NodeUpgradeCordonedAnnotation] != "" && n.Annotations[UpgradeInProgressAnnotation] == ""
	})
}

// undone tells whether the spec of an object is what the operator put back, or
// the object goes, because nobody confirmed its change (c), and some nodes may
// still have that change.
func undone[S any](obj client.Object, c *k4allv1alpha1.NetworkConfirmation, spec *S) bool {
	return undoing(c) && (!obj.GetDeletionTimestamp().IsZero() ||
		sameSpec(obj.GetAnnotations()[k4allv1alpha1.NetworkLastConfirmedSpecAnnotation], spec))
}

// undoNote is the message of a bridge or of a network interface (name) on a node
// where its undo failed: what the node has, as nmstate last applied it, and why.
// The message of any other phase is as it is.
//
// A node that the operator cannot plan (its NIC is gone) keeps what it has, so
// its plan is no measure: there the NNCP says whether it has the change (base is
// the object's confirmedBase).
func (v networkView) undoNote(node, name, base, phase, message string) string {
	message = withoutAdvice(message)
	if phase != k4allv1alpha1.NetworkPhaseFailed && phase != k4allv1alpha1.NetworkPhaseRolledBack {
		return message
	}
	has := "this node still has it"
	if nncp, p := v.world.nncps[node], v.plan.nodes[node]; nncp != nil && p != nil {
		switch {
		case nncp.state == nncpProgressing:
			has = "k4all cannot tell whether this node still has it"
		case nncp.carries(name, base):
		case !slices.Contains(changedNames(nncp.applied, p.intent), name):
			has = "nmstate last applied the confirmed configuration here"
		}
	}
	return "the change nobody confirmed was not taken back here, and " + has + ": " + message
}

// undoReach is where the undo of the object's change is on the nodes; deleted: the
// object goes.
func (o networkObject[S]) undoReach(deleted bool) undoReach {
	failed := o.phase == k4allv1alpha1.NetworkPhaseFailed || o.phase == k4allv1alpha1.NetworkPhaseRolledBack
	return undoReach{deleted: deleted,
		// (What is kept because something uses it has not failed.)
		failed:  failed && o.settled && o.inUse == "",
		refused: o.onlyRefused(),
		working: o.phase == k4allv1alpha1.NetworkPhaseApplying}
}

// onlyRefused tells whether the object is Applying for the writes alone that the
// API server refuses: no node is at work.
func (o networkObject[S]) onlyRefused() bool {
	refused := false
	for name, n := range o.nodes {
		if n.phase == k4allv1alpha1.NetworkPhaseApplying {
			if !slices.Contains(o.refused, name) {
				return false
			}
			refused = true
		}
	}
	return refused
}
