package crdcompat

import (
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	"sigs.k8s.io/yaml"
)

// filter is the part of a column's path that picks an item of a list.
var filter = regexp.MustCompile(`\[[^\]]*\]`)

// The API server leaves a column of `kubectl get` empty when the field it
// points to has another type (k4all-operator#244), and says nothing.
func TestCRDs_ThePrintColumnsHaveTheTypeOfTheirField(t *testing.T) {
	files, err := filepath.Glob("../../config/crd/bases/*.yaml")
	if err != nil || len(files) == 0 {
		t.Fatalf("no CRDs: %v", err)
	}
	columns := 0
	for _, file := range files {
		data, err := os.ReadFile(file)
		if err != nil {
			t.Fatal(err)
		}
		crd := &apiextensionsv1.CustomResourceDefinition{}
		if err := yaml.Unmarshal(data, crd); err != nil {
			t.Fatalf("%s: %v", file, err)
		}
		for _, v := range crd.Spec.Versions {
			for _, col := range v.AdditionalPrinterColumns {
				columns++
				if strings.HasPrefix(col.JSONPath, ".metadata.") {
					continue // not in the CRD's schema
				}
				field := v.Schema.OpenAPIV3Schema
				for _, name := range strings.Split(strings.TrimPrefix(filter.ReplaceAllString(col.JSONPath, ""), "."), ".") {
					if field.Items != nil && field.Items.Schema != nil {
						field = field.Items.Schema
					}
					next, ok := field.Properties[name]
					if !ok {
						t.Fatalf("%s: column %s: no field %q in %s", crd.Spec.Names.Kind, col.Name, name, col.JSONPath)
					}
					field = &next
				}
				want := field.Type
				if field.Format == "date-time" && col.Type == "date" {
					want = "date"
				}
				if col.Type != want {
					t.Errorf("%s: column %s is of type %s, and %s is of type %s: kubectl shows nothing",
						crd.Spec.Names.Kind, col.Name, col.Type, col.JSONPath, field.Type)
				}
			}
		}
	}
	if columns < 20 {
		t.Errorf("only %d columns were checked", columns)
	}
}
