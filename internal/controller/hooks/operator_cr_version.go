package hooks

import (
	"context"
	"fmt"

	"github.com/gpillon/k4all-operator/internal/engine"
	"k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// operatorCRVersion reads the version a KubeVirt-style operator reports in
// its CR's status: observedField is the version it runs, targetField the one
// it is rolling out. It is ready once the two match and the CR is Available,
// neither Progressing nor Degraded. No CR, or no CRD, means not installed; a
// CR with no observed version is an error wrapping engine.ErrNoVersionYet, as
// nothing tells what runs (its operator is starting, or scaled to 0).
func operatorCRVersion(
	ctx context.Context, c client.Client, apiVersion, kind string, key types.NamespacedName, observedField, targetField string,
) (string, bool, error) {
	cr, found, err := getOperatorCR(ctx, c, apiVersion, kind, key)
	if err != nil || !found {
		return "", false, err
	}
	return crVersion(cr, kind, key, observedField, targetField)
}

// operatorCRTarget reads the version a KubeVirt-style operator is rolling out,
// or runs (targetField), "" without a CR.
func operatorCRTarget(
	ctx context.Context, c client.Client, apiVersion, kind string, key types.NamespacedName, targetField string,
) (string, error) {
	cr, found, err := getOperatorCR(ctx, c, apiVersion, kind, key)
	if err != nil || !found {
		return "", err
	}
	target, _, _ := unstructured.NestedString(cr.Object, "status", targetField)
	return target, nil
}

// crVersion is operatorCRVersion of a CR that was read.
func crVersion(
	cr *unstructured.Unstructured, kind string, key types.NamespacedName, observedField, targetField string,
) (string, bool, error) {
	observed, _, _ := unstructured.NestedString(cr.Object, "status", observedField)
	if observed == "" {
		return "", false, fmt.Errorf("%s %s %w: is its operator running?", kind, key, engine.ErrNoVersionYet)
	}
	target, _, _ := unstructured.NestedString(cr.Object, "status", targetField)
	ready := observed == target &&
		conditionIs(cr, "Available", "True") && !conditionIs(cr, "Progressing", "True") && !conditionIs(cr, "Degraded", "True")
	return observed, ready, nil
}

// operatorCRWaits says what a KubeVirt-style operator still has to do before
// version runs everywhere, "" when nothing: the version it runs is older, it
// is still rolling something out (ready of operatorCRVersion), or it has not
// finished with the CR as it is now. KubeVirt writes observedGeneration once
// all is ready; CDI has no such field. gone: the CR is not there.
//
// A person can pin another version of KubeVirt in the CR (spec.imageTag):
// then the version that was applied is not what comes, and it is not asked
// for.
func operatorCRWaits(
	ctx context.Context, c client.Reader, apiVersion, kind string, key types.NamespacedName, observedField, targetField, version string,
) (waits string, gone bool) {
	cr, found, err := getOperatorCR(ctx, c, apiVersion, kind, key)
	if err != nil {
		return err.Error(), false
	}
	if !found {
		return fmt.Sprintf("the %s resource %s is not in the cluster", kind, key.Name), true
	}
	running, ready, err := crVersion(cr, kind, key, observedField, targetField)
	if err != nil {
		return fmt.Sprintf("%s is being installed: its operator has not reported a version yet", kind), false
	}
	if order, ok := engine.CompareVersions(running, version); ok && order < 0 && pinnedVersion(cr) == "" {
		return fmt.Sprintf("%s runs %s, and its operator is rolling out %s", kind, running, version), false
	}
	if !ready {
		return fmt.Sprintf("the operator of %s is still rolling out its workloads", kind), false
	}
	if seen, has, _ := unstructured.NestedInt64(cr.Object, "status", "observedGeneration"); has && seen != cr.GetGeneration() {
		return fmt.Sprintf("the operator of %s has not finished with the last change of its resource", kind), false
	}
	return "", false
}

// pinnedVersion is the version that a person pinned in the CR, "" for none.
func pinnedVersion(cr *unstructured.Unstructured) string {
	pinned, _, _ := unstructured.NestedString(cr.Object, "spec", "imageTag")
	return pinned
}

// getOperatorCR reads an operator's CR; found is false when neither the CR
// nor its CRD exists yet.
func getOperatorCR(
	ctx context.Context, c client.Reader, apiVersion, kind string, key types.NamespacedName,
) (cr *unstructured.Unstructured, found bool, err error) {
	cr = &unstructured.Unstructured{}
	cr.SetAPIVersion(apiVersion)
	cr.SetKind(kind)
	if err := c.Get(ctx, key, cr); err != nil {
		if errors.IsNotFound(err) || meta.IsNoMatchError(err) {
			return nil, false, nil
		}
		return nil, false, fmt.Errorf("get %s %s: %w", kind, key, err)
	}
	return cr, true, nil
}

// conditionIs tells whether the CR's status has the condition typ at status.
func conditionIs(cr *unstructured.Unstructured, typ, status string) bool {
	conditions, _, _ := unstructured.NestedSlice(cr.Object, "status", "conditions")
	for _, c := range conditions {
		cond, ok := c.(map[string]interface{})
		if ok && cond["type"] == typ {
			return cond["status"] == status
		}
	}
	return false
}
