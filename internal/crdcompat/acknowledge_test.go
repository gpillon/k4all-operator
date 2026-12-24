package crdcompat

import (
	"strings"
	"testing"

	"github.com/Masterminds/semver/v3"
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
)

const (
	widgets     = "widgets.example.com"
	enumRemoved = `v1alpha1 .spec.type: the enum value "old" is removed (or renamed)`
	fieldGone   = `v1alpha1 .spec.legacy: the field is removed`
)

// widgetCRD is a CRD with the enum values given on .spec.type, and with
// .spec.legacy when legacy is set.
func widgetCRD(legacy bool, values ...string) []apiextensionsv1.CustomResourceDefinition {
	enum := make([]apiextensionsv1.JSON, 0, len(values))
	for _, v := range values {
		enum = append(enum, apiextensionsv1.JSON{Raw: []byte(`"` + v + `"`)})
	}
	spec := map[string]apiextensionsv1.JSONSchemaProps{"type": {Type: "string", Enum: enum}}
	if legacy {
		spec["legacy"] = apiextensionsv1.JSONSchemaProps{Type: "string"}
	}
	crd := apiextensionsv1.CustomResourceDefinition{}
	crd.Name = widgets
	crd.Spec.Versions = []apiextensionsv1.CustomResourceDefinitionVersion{{
		Name: "v1alpha1", Served: true, Storage: true,
		Schema: &apiextensionsv1.CustomResourceValidation{OpenAPIV3Schema: &apiextensionsv1.JSONSchemaProps{
			Type:       "object",
			Properties: map[string]apiextensionsv1.JSONSchemaProps{"spec": {Type: "object", Properties: spec}},
		}},
	}}
	return []apiextensionsv1.CustomResourceDefinition{crd}
}

func ack(change string) Acknowledgement {
	return Acknowledgement{CRD: widgets, Release: "v0.8.0", Change: change, Reason: "r", DecidedBy: "#1"}
}

func TestJudge(t *testing.T) {
	before := widgetCRD(true, "new", "old")
	for _, tc := range []struct {
		name         string
		next         []apiextensionsv1.CustomResourceDefinition
		acks         []Acknowledgement
		previous     string
		building     string // "": HEAD has no tag
		acknowledged int
		problems     []string
	}{
		{name: "additive, nothing acknowledged", next: widgetCRD(true, "new", "old", "newer"), previous: "v0.7.5"},
		{name: "not acknowledged", next: widgetCRD(true, "new"), previous: "v0.7.5",
			problems: []string{"not additive since v0.7.5: " + widgets + " " + enumRemoved}},
		{name: "acknowledged for the next minor", next: widgetCRD(true, "new"), previous: "v0.7.5",
			acks: []Acknowledgement{ack(enumRemoved)}, acknowledged: 1},
		{name: "in a release candidate of the minor", next: widgetCRD(true, "new"), previous: "v0.7.5", building: "v0.8.0-rc.1",
			acks: []Acknowledgement{ack(enumRemoved)}, acknowledged: 1},
		{name: "in the minor", next: widgetCRD(true, "new"), previous: "v0.7.5", building: "v0.8.0",
			acks: []Acknowledgement{ack(enumRemoved)}, acknowledged: 1},
		{name: "in a patch before the minor", next: widgetCRD(true, "new"), previous: "v0.7.5", building: "v0.7.6",
			acks:     []Acknowledgement{ack(enumRemoved)},
			problems: []string{"acknowledged for v0.8.0 only, and this is v0.7.6"}},
		{name: "only one of two changes", next: widgetCRD(false, "new"), previous: "v0.7.5",
			acks: []Acknowledgement{ack(enumRemoved)}, acknowledged: 1,
			problems: []string{widgets + " " + fieldGone}},
		{name: "both", next: widgetCRD(false, "new"), previous: "v0.7.5",
			acks: []Acknowledgement{ack(enumRemoved), ack(fieldGone)}, acknowledged: 2},
		{name: "another value of the same enum", next: widgetCRD(true, "old"), previous: "v0.7.5",
			acks:     []Acknowledgement{ack(enumRemoved)},
			problems: []string{`the enum value "new" is removed`, "is stale: the CRDs have no such change since v0.7.5"}},
		{name: "a change the CRDs do not have", next: before, previous: "v0.7.5",
			acks:     []Acknowledgement{ack(fieldGone)},
			problems: []string{"is stale: the CRDs have no such change since v0.7.5: remove it"}},
		{name: "the same change of another CRD", next: before, previous: "v0.7.5",
			acks: []Acknowledgement{{CRD: "gadgets.example.com", Release: "v0.8.0", Change: enumRemoved, Reason: "r",
				DecidedBy: "#1"}},
			problems: []string{"is stale"}},
		{name: "after the release", next: before, previous: "v0.8.0",
			acks:     []Acknowledgement{ack(enumRemoved)},
			problems: []string{"is stale: v0.8.0 is released: remove it"}},
		{name: "the change again after the release", next: widgetCRD(true, "new"), previous: "v0.8.0",
			acks:     []Acknowledgement{ack(enumRemoved)},
			problems: []string{"not additive since v0.8.0"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var building *semver.Version
			if tc.building != "" {
				building = semver.MustParse(tc.building)
			}
			acknowledged, problems := Judge(Compare(before, tc.next), tc.acks, semver.MustParse(tc.previous), building)
			if len(acknowledged) != tc.acknowledged {
				t.Errorf("acknowledged %v, want %d", acknowledged, tc.acknowledged)
			}
			if len(problems) != len(tc.problems) {
				t.Fatalf("problems %q, want %d", problems, len(tc.problems))
			}
			for i, want := range tc.problems {
				if !strings.Contains(problems[i], want) {
					t.Errorf("problem %q, want one with %q", problems[i], want)
				}
			}
		})
	}
}

func TestParseAcknowledgements(t *testing.T) {
	const entry = `acknowledgements:
  - crd: widgets.example.com
    release: v0.8.0
    change: 'v1alpha1 .spec.legacy: the field is removed'
    reason: nobody sets it
    decidedBy: "#1"
`
	got, err := parseAcknowledgements([]byte(entry))
	if err != nil || len(got) != 1 || got[0].Change != fieldGone || got[0].DecidedBy != "#1" {
		t.Fatalf("%+v, %v", got, err)
	}
	if got, err := parseAcknowledgements([]byte("# none\nacknowledgements: []\n")); err != nil || len(got) != 0 {
		t.Fatalf("empty: %+v, %v", got, err)
	}
	for name, tc := range map[string]struct{ from, to, want string }{
		"no reason":          {"    reason: nobody sets it\n", "", "acknowledgement 1 has no reason"},
		"a bare #":           {`"#1"`, "#1", "has no decidedBy"},
		"a patch":            {"v0.8.0", "v0.8.1", "is no minor"},
		"a prerelease":       {"v0.8.0", "v0.8.0-rc.1", "is no minor"},
		"not a version":      {"v0.8.0", "next", "is no minor"},
		"no v":               {"v0.8.0", "0.8.0", "is no minor"},
		"an unknown field":   {"reason:", "because: x\n    reason:", "because"},
		"the same one twice": {entry, entry + strings.TrimPrefix(entry, "acknowledgements:\n"), "is there twice"},
	} {
		t.Run(name, func(t *testing.T) {
			_, err := parseAcknowledgements([]byte(strings.Replace(entry, tc.from, tc.to, 1)))
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Errorf("error %v, want one with %q", err, tc.want)
			}
		})
	}
}
