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

package apiserver

import (
	"reflect"
	"testing"

	apiextensionsv1 "k8s.io/apiextensions-api/pkg/apis/apiextensions/v1"
	"k8s.io/apiextensions-api/pkg/client/clientset/clientset/fake"
)

func TestInformersShareSchemas(t *testing.T) {
	crd := multiVersionFixture.DeepCopy()
	for i := range crd.Spec.Versions {
		crd.Spec.Versions[i].Schema.OpenAPIV3Schema.Properties = map[string]apiextensionsv1.JSONSchemaProps{"num": {Type: "integer"}}
	}
	informers := newInformers(fake.NewSimpleClientset(crd))
	lister := informers.Apiextensions().V1().CustomResourceDefinitions().Lister()
	informers.Start(t.Context().Done())
	informers.WaitForCacheSync(t.Context().Done())
	got, err := lister.Get(crd.Name)
	if err != nil {
		t.Fatal(err)
	}
	properties := func(version int) uintptr {
		return reflect.ValueOf(got.Spec.Versions[version].Schema.OpenAPIV3Schema.Properties).Pointer()
	}
	if properties(0) != properties(1) {
		t.Error("equal properties of two versions are not shared")
	}
}
