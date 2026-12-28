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

package routes

import (
	"testing"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/kube-openapi/pkg/validation/spec"
)

func TestNormalizeOperationGVKs(t *testing.T) {
	op := &spec.Operation{}
	op.AddExtension("x-kubernetes-action", "list")
	op.AddExtension("x-number", int64(9007199254740993))
	op.AddExtension("x-kubernetes-group-version-kind", metav1.GroupVersionKind{Group: "g", Version: "v1", Kind: "K"})
	s := &spec.Swagger{SwaggerProps: spec.SwaggerProps{Swagger: "2.0", Paths: &spec.Paths{Paths: map[string]spec.PathItem{
		"/a": {PathItemProps: spec.PathItemProps{Get: op}},
	}}}}
	if err := normalizeOperationGVKs(s); err != nil {
		t.Fatal(err)
	}
	got, err := s.MarshalJSON()
	if err != nil {
		t.Fatal(err)
	}
	const expected = `{"swagger":"2.0","paths":{"/a":{"get":{"x-kubernetes-action":"list","x-kubernetes-group-version-kind":{"group":"g","kind":"K","version":"v1"},"x-number":9007199254740993}}}}`
	if string(got) != expected {
		t.Errorf("expected %s\ngot %s", expected, got)
	}
}
