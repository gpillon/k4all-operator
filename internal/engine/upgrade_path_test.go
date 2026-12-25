package engine

import (
	"testing"

	k4allv1alpha1 "github.com/gpillon/k4all-operator/api/v1alpha1"
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
)

// certManager mirrors the cert-manager entry of k4all-release.yaml with an
// upgradePath one minor at a time, as cert-manager recommends upstream.
func certManager() k4allv1alpha1.ComponentSpec {
	return k4allv1alpha1.ComponentSpec{
		Type:     k4allv1alpha1.ComponentTypeHelm,
		Version:  "v1.17.4",
		HelmArgs: []string{"--set crds.enabled=true"},
		UpgradePath: []k4allv1alpha1.UpgradeStep{
			{Version: "v1.15.5"},
			{Version: "v1.16.5"},
		},
	}
}

// StepAt gives a step of the path again: the one a component was moved to.
// The release's own version is no step, and neither is a version the path
// does not list.
func TestStepAt(t *testing.T) {
	spec := certManager()
	spec.UpgradePath[1].HelmArgs = []string{"--set installCRDs=true"}
	spec.UpgradePath[1].Values = &apiextensionsv1.JSON{Raw: []byte(`{"a":"b"}`)}
	// The version asked for, and the step's version ("": no step).
	for version, want := range map[string]string{
		"v1.15.5": "v1.15.5",
		"1.16.5":  "v1.16.5", // the same version, written another way
		"v1.17.4": "",
		"v1.16.0": "",
		"v1.18.0": "",
		"":        "",
		"latest":  "",
	} {
		got, ok := StepAt(spec, version)
		if ok != (want != "") || (ok && got.Version != want) {
			t.Errorf("%q: a step %t at %q, want %q", version, ok, got.Version, want)
		}
	}
	// The step's own arguments and values, as UpgradeStep gives them.
	next, _ := UpgradeStep(spec, "v1.15.5")
	again, _ := StepAt(spec, "v1.16.5")
	if again.Version != "v1.16.5" || len(again.HelmArgs) != 1 || again.HelmArgs[0] != next.HelmArgs[0] ||
		again.Values == nil || string(again.Values.Raw) != string(next.Values.Raw) {
		t.Errorf("the step at v1.16.5: %+v, want what UpgradeStep gave for it: %+v", again, next)
	}
	// A release at a version of its own path has no step there.
	spec.Version = "v1.16.5"
	if _, ok := StepAt(spec, "v1.16.5"); ok {
		t.Error("the release's version is on its path: taken as a step")
	}
	spec.Version = "latest"
	if _, ok := StepAt(spec, "v1.15.5"); ok {
		t.Error("a release version that is no semver: a step found")
	}
}

func TestUpgradeStep_PicksTheNextVersionOnThePath(t *testing.T) {
	cases := []struct {
		installed string
		want      string
		step      bool
	}{
		{installed: "v1.14.5", want: "v1.15.5", step: true},
		{installed: "v1.15.5", want: "v1.16.5", step: true},
		{installed: "v1.16.5", want: "v1.17.4", step: false},
		{installed: "", want: "v1.17.4", step: false},        // fresh install: straight to version
		{installed: "v1.17.4", want: "v1.17.4", step: false}, // already there
		{installed: "v1.18.0", want: "v1.17.4", step: false}, // downgrade: never through the path
	}
	for _, tc := range cases {
		got, step := UpgradeStep(certManager(), tc.installed)
		if got.Version != tc.want || step != tc.step {
			t.Errorf("installed %q: got version %q (step %v), want %q (step %v)",
				tc.installed, got.Version, step, tc.want, tc.step)
		}
	}
}

func TestUpgradeStep_StepArgumentsReplaceTheComponentOnes(t *testing.T) {
	spec := certManager()
	spec.Values = &apiextensionsv1.JSON{Raw: []byte(`{"crds":{"keep":true}}`)}
	spec.UpgradePath[0].HelmArgs = []string{"--set installCRDs=true"}
	spec.UpgradePath[0].Values = &apiextensionsv1.JSON{Raw: []byte(`{}`)}

	withArgs, _ := UpgradeStep(spec, "v1.14.5")
	if len(withArgs.HelmArgs) != 1 || withArgs.HelmArgs[0] != "--set installCRDs=true" {
		t.Errorf("step with helmArgs: got %v, want the step's [--set installCRDs=true]", withArgs.HelmArgs)
	}

	if string(withArgs.Values.Raw) != `{}` {
		t.Errorf("step with values: got %s, want the step's {}", withArgs.Values.Raw)
	}

	inherited, _ := UpgradeStep(spec, "v1.15.5")
	if string(inherited.Values.Raw) != `{"crds":{"keep":true}}` {
		t.Errorf("step without values: got %s, want the component's", inherited.Values.Raw)
	}
	if len(inherited.HelmArgs) != 1 || inherited.HelmArgs[0] != "--set crds.enabled=true" {
		t.Errorf("step without helmArgs: got %v, want the component's [--set crds.enabled=true]", inherited.HelmArgs)
	}
}
