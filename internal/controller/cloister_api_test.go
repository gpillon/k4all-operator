package controller

import (
	"context"
	"strings"
	"testing"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"sigs.k8s.io/controller-runtime/pkg/client"

	k4allv1alpha1 "github.com/gpillon/k4all-operator/api/v1alpha1"
)

var cloisterPath = []string{"spec", "features", "cloister"}

// spec.features.cloister reaches Go code as sent: on, off, and {} (off).
func TestCloisterAPI_Decodes(t *testing.T) {
	c := envtestClient(t)
	ctx := context.Background()
	for _, tc := range []struct {
		name string
		sent map[string]interface{}
		want bool
	}{
		{"on", map[string]interface{}{"enabled": true}, true},
		{"off", map[string]interface{}{"enabled": false}, false},
		{"empty", map[string]interface{}{}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			sent := minimalClusterConfig("")
			sent.SetGenerateName("cloister-api-")
			if err := unstructured.SetNestedMap(sent.Object, tc.sent, cloisterPath...); err != nil {
				t.Fatal(err)
			}
			createAll(t, c, sent)

			typed := &k4allv1alpha1.ClusterConfig{}
			if err := c.Get(ctx, client.ObjectKey{Name: sent.GetName()}, typed); err != nil {
				t.Fatal(err)
			}
			if got := typed.Spec.Features.Cloister; got == nil || got.Enabled != tc.want {
				t.Errorf("spec.features.cloister decoded %+v, want enabled %v", got, tc.want)
			}
		})
	}
}

// The v2.7.0 example, written back by a Go client, grows no cloister key: it
// is a pointer.
func TestCloisterAPI_GoClientAddsNoCloisterKey(t *testing.T) {
	c := envtestClient(t)
	ctx := context.Background()
	sent := clusterConfigFile(t, v270Example, "cloister-api-v270")
	createWithStatus(t, c, sent)
	typed := &k4allv1alpha1.ClusterConfig{}
	if err := c.Get(ctx, client.ObjectKey{Name: sent.GetName()}, typed); err != nil {
		t.Fatal(err)
	}
	if err := c.Update(ctx, typed); err != nil {
		t.Fatal(err)
	}
	got := readBack(t, c, sent)
	if v, found, _ := unstructured.NestedFieldNoCopy(got.Object, cloisterPath...); found {
		t.Errorf("a Go client update wrote %s: %v", strings.Join(cloisterPath, "."), v)
	}
}
