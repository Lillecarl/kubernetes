/*
Copyright The Kubernetes Authors.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package builder

import (
	"bytes"
	"fmt"
	"testing"

	apiextensionsv1 "k8s.io/apiextensions-api/pkg/apis/apiextensions/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/kube-openapi/pkg/aggregator"
	"k8s.io/kube-openapi/pkg/handler"
	"k8s.io/kube-openapi/pkg/validation/spec"
)

func widgetCRD(i, fields int) *apiextensionsv1.CustomResourceDefinition {
	properties := map[string]apiextensionsv1.JSONSchemaProps{}
	for f := range fields {
		maxLength := int64(64)
		properties[fmt.Sprintf("field%d", f)] = apiextensionsv1.JSONSchemaProps{
			Type:        "string",
			Description: fmt.Sprintf("Field %d of widget %d is < 64 characters & \"quoted\" \u2028.", f, i),
			MaxLength:   &maxLength,
			XValidations: apiextensionsv1.ValidationRules{
				{Rule: "self != ''", Message: "must not be empty", FieldPath: "."},
			},
		}
	}
	return &apiextensionsv1.CustomResourceDefinition{
		ObjectMeta: metav1.ObjectMeta{Name: fmt.Sprintf("widgets%d.example.com", i)},
		Spec: apiextensionsv1.CustomResourceDefinitionSpec{
			Group: "example.com",
			Scope: apiextensionsv1.NamespaceScoped,
			Names: apiextensionsv1.CustomResourceDefinitionNames{
				Plural: fmt.Sprintf("widgets%d", i), Singular: fmt.Sprintf("widget%d", i),
				Kind: fmt.Sprintf("Widget%d", i), ListKind: fmt.Sprintf("Widget%dList", i),
			},
			Versions: []apiextensionsv1.CustomResourceDefinitionVersion{{
				Name: "v1", Served: true, Storage: true,
				Subresources: &apiextensionsv1.CustomResourceSubresources{Status: &apiextensionsv1.CustomResourceSubresourceStatus{}},
				Schema: &apiextensionsv1.CustomResourceValidation{OpenAPIV3Schema: &apiextensionsv1.JSONSchemaProps{
					Type:       "object",
					Properties: map[string]apiextensionsv1.JSONSchemaProps{"spec": {Type: "object", Properties: properties}},
				}},
			}},
		},
	}
}

func buildV2(t testing.TB, crd *apiextensionsv1.CustomResourceDefinition) *spec.Swagger {
	t.Helper()
	s, err := BuildOpenAPIV2(crd, "v1", Options{V2: true})
	if err != nil {
		t.Fatal(err)
	}
	s.Definitions = handler.PruneDefaults(s.Definitions)
	return s
}

// normalize returns a serialized form in which the members of all objects are sorted.
func normalize(t testing.TB, s *spec.Swagger) []byte {
	t.Helper()
	data, err := s.MarshalJSON()
	if err != nil {
		t.Fatal(err)
	}
	parsed := &spec.Swagger{}
	if err := parsed.UnmarshalJSON(data); err != nil {
		t.Fatal(err)
	}
	if data, err = parsed.MarshalJSON(); err != nil {
		t.Fatal(err)
	}
	return data
}

func TestMergeSerializedSpecs(t *testing.T) {
	var specs []*spec.Swagger
	for i := range 4 {
		specs = append(specs, buildV2(t, widgetCRD(i, 3)))
	}
	conflicting := buildV2(t, widgetCRD(0, 1))
	conflicting.Host = "static"
	different := *conflicting
	different.Definitions = spec.Definitions{}
	for name, definition := range conflicting.Definitions {
		definition.Description += " changed"
		different.Definitions[name] = definition
	}
	different.Paths = &spec.Paths{Paths: map[string]spec.PathItem{}}
	noVersions := &spec.Swagger{}

	for _, tc := range []struct {
		name   string
		static *spec.Swagger
		crds   []*spec.Swagger
	}{
		{"empty static spec", &spec.Swagger{}, specs},
		{"static spec with the same meta types", buildV2(t, widgetCRD(9, 1)), specs},
		{"static spec with other meta types", &different, specs},
		{"CRD that conflicts with the static spec", conflicting, specs},
		{"CRD without served versions", conflicting, []*spec.Swagger{noVersions, specs[1]}},
		{"no CRDs", conflicting, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			expected, err := MergeSpecs(tc.static, tc.crds...)
			if err != nil {
				t.Fatal(err)
			}
			static, err := aggregator.ParseRawSpec(normalize(t, tc.static))
			if err != nil {
				t.Fatal(err)
			}
			var serialized [][]byte
			for _, s := range tc.crds {
				data, err := SerializeSpec(static, s)
				if err != nil {
					t.Fatal(err)
				}
				serialized = append(serialized, data)
			}
			got, err := MergeSerializedSpecs(static, serialized...)
			if err != nil {
				t.Fatal(err)
			}
			parsed := &spec.Swagger{}
			if err := parsed.UnmarshalJSON(got); err != nil {
				t.Fatal(err)
			}
			got = normalize(t, parsed)
			if after, err := static.MarshalJSON(); err != nil || !bytes.Equal(after, normalize(t, tc.static)) {
				t.Errorf("the merge changed the static spec: %v", err)
			}
			if want := normalize(t, expected); !bytes.Equal(got, want) {
				i := 0
				for i < min(len(got), len(want)) && got[i] == want[i] {
					i++
				}
				t.Errorf("specs differ at byte %d:\nexpected ...%.300s\ngot      ...%.300s", i, want[max(0, i-150):], got[max(0, i-150):])
			}
		})
	}
}

func TestSerializeSpecKeepsIntegers(t *testing.T) {
	const enum = `"enum":[9007199254740993,9007199254740992]`
	crd := widgetCRD(0, 1)
	crd.Spec.Versions[0].Schema.OpenAPIV3Schema.Properties["large"] = apiextensionsv1.JSONSchemaProps{
		Type: "integer",
		Enum: []apiextensionsv1.JSON{{Raw: []byte("9007199254740993")}, {Raw: []byte("9007199254740992")}},
	}
	static, err := aggregator.NewRawSpec(buildV2(t, widgetCRD(1, 1)))
	if err != nil {
		t.Fatal(err)
	}
	serialized, err := SerializeSpec(static, buildV2(t, crd))
	if err != nil {
		t.Fatal(err)
	}
	merged, err := MergeSerializedSpecs(static, serialized)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Contains(merged, []byte(enum)) {
		t.Errorf("the spec does not have %s", enum)
	}
}

func TestSerializeSpecLeavesOutSharedMembers(t *testing.T) {
	static, err := aggregator.NewRawSpec(buildV2(t, widgetCRD(0, 1)))
	if err != nil {
		t.Fatal(err)
	}
	data, err := SerializeSpec(static, buildV2(t, widgetCRD(1, 1)))
	if err != nil {
		t.Fatal(err)
	}
	raw, err := aggregator.ParseRawSpec(data)
	if err != nil {
		t.Fatal(err)
	}
	if len(raw.Definitions) != 2 || raw.Definitions["com.example.v1.Widget1"] == nil || raw.Definitions["com.example.v1.Widget1List"] == nil {
		t.Errorf("expected only the definitions of the CRD, got %d", len(raw.Definitions))
	}
}

// BenchmarkCRDChange measures the work after one of 100 CRDs changed, up to the
// serialized spec.
func BenchmarkCRDChange(b *testing.B) {
	static := buildV2(b, widgetCRD(1000, 1))
	specs := make([]*spec.Swagger, 100)
	for i := range specs {
		specs[i] = buildV2(b, widgetCRD(i, 200))
	}
	b.Run("parsed", func(b *testing.B) {
		b.ReportAllocs()
		for b.Loop() {
			specs[0] = buildV2(b, widgetCRD(0, 200))
			merged, err := MergeSpecs(static, specs...)
			if err != nil {
				b.Fatal(err)
			}
			if _, err := merged.MarshalJSON(); err != nil {
				b.Fatal(err)
			}
		}
	})
	b.Run("serialized", func(b *testing.B) {
		raw, err := aggregator.NewRawSpec(static)
		if err != nil {
			b.Fatal(err)
		}
		serialized := make([][]byte, len(specs))
		for i := range specs {
			if serialized[i], err = SerializeSpec(raw, specs[i]); err != nil {
				b.Fatal(err)
			}
		}
		b.ReportAllocs()
		for b.Loop() {
			if serialized[0], err = SerializeSpec(raw, buildV2(b, widgetCRD(0, 200))); err != nil {
				b.Fatal(err)
			}
			if _, err := MergeSerializedSpecs(raw, serialized...); err != nil {
				b.Fatal(err)
			}
		}
	})
}
