// Package testcrd takes CRDs away from an envtest API server that tests
// share. Only tests import it.
package testcrd

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/client-go/rest"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/envtest"
)

const (
	// NudgeAnnotation is the annotation Uninstall changes on a CRD that is
	// slow to go.
	NudgeAnnotation = "k4all.magesgate.com/test-nudge"

	pollInterval  = 100 * time.Millisecond
	nudgeInterval = 2 * time.Second
)

// Uninstall deletes the CRDs of opts and waits until every one of them is
// gone, for at most timeout. The error names the CRDs that are still there
// and what their Terminating condition says.
//
// The wait alone is not enough. When a CRD is deleted right after it was
// created, the API server's CRD finalizer can fail to list its objects
// ("storage is (re)initializing"). It records that in the CRD's status, and
// its next try can meet a conflict on that same status. It then drops the
// CRD from its queue and counts on a later change of the CRD to look again;
// a change of the Terminating condition alone does not count as one. The CRD
// stays, with nothing holding it. So Uninstall changes an annotation on a CRD
// that is still there every two seconds, which makes the finalizer look
// again. The finalizer still decides: a CRD that something really holds
// stays, and Uninstall fails.
func Uninstall(t testing.TB, cfg *rest.Config, opts envtest.CRDInstallOptions, timeout time.Duration) error {
	t.Helper()
	if err := envtest.ReadCRDFiles(&opts); err != nil {
		return fmt.Errorf("read the CRDs: %w", err)
	}
	opts.Paths = nil
	if err := envtest.UninstallCRDs(cfg, opts); err != nil {
		return err
	}
	// UninstallCRDs uses the same scheme: envtest adds the CRD kind to it.
	c, err := client.New(cfg, client.Options{})
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	left := opts.CRDs
	lastNudge := time.Now()
	for nudge := 1; ; {
		var still []*apiextensionsv1.CustomResourceDefinition
		var states []string
		for _, crd := range left {
			live := &apiextensionsv1.CustomResourceDefinition{}
			err := c.Get(ctx, client.ObjectKeyFromObject(crd), live)
			if apierrors.IsNotFound(err) {
				continue
			}
			still = append(still, crd)
			states = append(states, crd.Name+" ("+terminating(live, err)+")")
		}
		left = still
		if len(left) == 0 {
			return nil
		}
		if time.Since(lastNudge) >= nudgeInterval {
			t.Logf("CRDs still there, nudge %d: %s", nudge, strings.Join(states, ", "))
			// The value is new each time: a patch that changes nothing makes
			// no event.
			patch := client.RawPatch("application/merge-patch+json",
				fmt.Appendf(nil, `{"metadata":{"annotations":{%q:"%d"}}}`, NudgeAnnotation, nudge))
			for _, crd := range left {
				err := c.Patch(ctx, &apiextensionsv1.CustomResourceDefinition{ObjectMeta: crd.ObjectMeta}, patch)
				if err != nil && !apierrors.IsNotFound(err) {
					t.Logf("nudge CRD %s: %v", crd.Name, err)
				}
			}
			nudge++
			lastNudge = time.Now()
		}
		select {
		case <-ctx.Done():
			return fmt.Errorf("still there after %s: %s", timeout, strings.Join(states, ", "))
		case <-time.After(pollInterval):
		}
	}
}

// terminating says what the Terminating condition of a CRD says, or the
// error of the read.
func terminating(crd *apiextensionsv1.CustomResourceDefinition, err error) string {
	if err != nil {
		return err.Error()
	}
	for _, cond := range crd.Status.Conditions {
		if cond.Type == apiextensionsv1.Terminating {
			return cond.Reason + ": " + cond.Message
		}
	}
	return "no Terminating condition"
}
