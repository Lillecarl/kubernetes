/*
Copyright 2026 The Kubernetes Authors.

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
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	apiextensionsv1 "k8s.io/apiextensions-api/pkg/apis/apiextensions/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/kube-openapi/pkg/spec3"
)

func buildGadgetV3(tb testing.TB, i, fields int) *spec3.OpenAPI {
	tb.Helper()
	properties := map[string]apiextensionsv1.JSONSchemaProps{}
	for f := range fields {
		properties[fmt.Sprintf("field%d", f)] = apiextensionsv1.JSONSchemaProps{
			Type:         "string",
			Description:  fmt.Sprintf("Field %d of gadget %d is < 64 characters & \"quoted\" \u2028.", f, i),
			XValidations: apiextensionsv1.ValidationRules{{Rule: "self != ''", Message: "must not be empty", FieldPath: "."}},
		}
	}
	s, err := BuildOpenAPIV3(&apiextensionsv1.CustomResourceDefinition{
		ObjectMeta: metav1.ObjectMeta{Name: fmt.Sprintf("gadgets%d.example.com", i)},
		Spec: apiextensionsv1.CustomResourceDefinitionSpec{
			Group: "example.com",
			Scope: apiextensionsv1.NamespaceScoped,
			Names: apiextensionsv1.CustomResourceDefinitionNames{
				Plural: fmt.Sprintf("gadgets%d", i), Singular: fmt.Sprintf("gadget%d", i),
				Kind: fmt.Sprintf("Gadget%d", i), ListKind: fmt.Sprintf("Gadget%dList", i),
			},
			Versions: []apiextensionsv1.CustomResourceDefinitionVersion{{
				Name: "v1", Served: true, Storage: true,
				Subresources: &apiextensionsv1.CustomResourceSubresources{Scale: &apiextensionsv1.CustomResourceSubresourceScale{
					SpecReplicasPath: ".spec.replicas", StatusReplicasPath: ".status.replicas",
				}},
				Schema: &apiextensionsv1.CustomResourceValidation{OpenAPIV3Schema: &apiextensionsv1.JSONSchemaProps{
					Type: "object", Properties: properties,
				}},
			}},
		},
	}, "v1", Options{V2: false})
	if err != nil {
		tb.Fatal(err)
	}
	return s
}

func marshalV3(tb testing.TB, specs ...*spec3.OpenAPI) [][]byte {
	tb.Helper()
	ret := make([][]byte, 0, len(specs))
	for _, s := range specs {
		data, err := json.Marshal(s)
		if err != nil {
			tb.Fatal(err)
		}
		ret = append(ret, data)
	}
	return ret
}

func TestMergeSerializedSpecsV3(t *testing.T) {
	gadgets := []*spec3.OpenAPI{buildGadgetV3(t, 0, 2), buildGadgetV3(t, 1, 2), buildGadgetV3(t, 2, 2)}
	for _, tc := range []struct {
		name  string
		specs []*spec3.OpenAPI
	}{
		{"no CRD", nil},
		{"one CRD", gadgets[:1]},
		{"CRDs with shared meta types", gadgets},
		{"spec without paths", []*spec3.OpenAPI{{Version: "3.0.0"}, gadgets[1]}},
		{"spec with empty members", []*spec3.OpenAPI{{Paths: &spec3.Paths{}, Components: &spec3.Components{}}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			merged, err := MergeSpecsV3(tc.specs...)
			if err != nil {
				t.Fatal(err)
			}
			want := marshalV3(t, merged)[0]
			got, err := MergeSerializedSpecsV3(marshalV3(t, tc.specs...)...)
			if err != nil {
				t.Fatal(err)
			}
			if !bytes.Equal(got, want) {
				t.Errorf("expected %s\ngot %s", want, got)
			}
		})
	}
}

func TestMergeSerializedSpecsV3Conflict(t *testing.T) {
	first, second := buildGadgetV3(t, 0, 1), buildGadgetV3(t, 1, 1)
	specs := marshalV3(t, first, buildGadgetV3(t, 0, 2), second)
	merged, err := MergeSpecsV3(first, second)
	if err != nil {
		t.Fatal(err)
	}
	got, err := MergeSerializedSpecsV3(specs...)
	if err != nil {
		t.Fatal(err)
	}
	if want := marshalV3(t, merged)[0]; !bytes.Equal(got, want) {
		t.Errorf("expected the spec without the conflicting CRD %s\ngot %s", want, got)
	}
}

func TestMergeSerializedSpecsV3SharesSingleSpec(t *testing.T) {
	spec := marshalV3(t, buildGadgetV3(t, 0, 1))[0]
	if !strings.Contains(string(spec), "\\u003c 64") {
		t.Fatal("the spec does not cover escaped characters")
	}
	got, err := MergeSerializedSpecsV3(spec)
	if err != nil {
		t.Fatal(err)
	}
	if &got[0] != &spec[0] {
		t.Error("a single spec is copied")
	}
}
