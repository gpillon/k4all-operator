package v1alpha1

import (
	"os"
	"slices"
	"testing"

	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	"sigs.k8s.io/yaml"
)

// A reason the operator writes that the CRD's enum lacks fails the whole
// status write: the enum of every node status is the list of its reasons,
// each once.
func TestNodeReasons_AreTheCRDsEnum(t *testing.T) {
	cases := []struct {
		crd     string
		reasons []string
	}{
		{"k4all.magesgate.com_networkbridges.yaml", NetworkNodeReasons},
		{"k4all.magesgate.com_clusternetworks.yaml", NetworkNodeReasons},
		{"k4all.magesgate.com_firewallrules.yaml", FirewallNodeReasons},
	}
	for _, c := range cases {
		t.Run(c.crd, func(t *testing.T) {
			raw, err := os.ReadFile("../../config/crd/bases/" + c.crd)
			if err != nil {
				t.Fatal(err)
			}
			crd := &apiextensionsv1.CustomResourceDefinition{}
			if err := yaml.Unmarshal(raw, crd); err != nil {
				t.Fatal(err)
			}
			reason := crd.Spec.Versions[0].Schema.OpenAPIV3Schema.Properties["status"].Properties["nodes"].Items.Schema.Properties["reason"]
			enum := make([]string, 0, len(reason.Enum))
			for _, v := range reason.Enum {
				var s string
				if err := yaml.Unmarshal(v.Raw, &s); err != nil {
					t.Fatal(err)
				}
				enum = append(enum, s)
			}
			want := slices.Clone(c.reasons)
			slices.Sort(want)
			slices.Sort(enum)
			if !slices.Equal(enum, want) {
				t.Errorf("the enum of status.nodes[].reason is %v, the reasons are %v", enum, want)
			}
			if len(slices.Compact(want)) != len(c.reasons) {
				t.Errorf("a reason is listed twice: %v", c.reasons)
			}
		})
	}
}
