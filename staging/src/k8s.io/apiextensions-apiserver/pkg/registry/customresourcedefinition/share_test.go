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

package customresourcedefinition

import (
	"reflect"
	"testing"

	apiextensionsv1 "k8s.io/apiextensions-api/pkg/apis/apiextensions/v1"
	"k8s.io/apiextensions-apiserver/pkg/apis/apiextensions"
	"k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/install"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/runtime/serializer"
	"k8s.io/apiserver/pkg/registry/generic"
	"k8s.io/apiserver/pkg/storage/storagebackend"
)

type fakeRESTOptionsGetter struct{ config *storagebackend.ConfigForResource }

func (g fakeRESTOptionsGetter) GetRESTOptions(schema.GroupResource, runtime.Object) (generic.RESTOptions, error) {
	return generic.RESTOptions{StorageConfig: g.config, Decorator: generic.UndecoratedStorage}, nil
}

func TestStorageDecodesSharedSchemas(t *testing.T) {
	scheme := runtime.NewScheme()
	install.Install(scheme)
	plain := serializer.NewCodecFactory(scheme).LegacyCodec(apiextensionsv1.SchemeGroupVersion)
	getter := fakeRESTOptionsGetter{&storagebackend.ConfigForResource{Config: storagebackend.Config{Codec: plain}}}
	options, err := sharingRESTOptionsGetter{getter}.GetRESTOptions(schema.GroupResource{}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if getter.config.Codec != plain {
		t.Error("the configuration of other resources changed")
	}

	data := []byte(`{"apiVersion": "apiextensions.k8s.io/v1", "kind": "CustomResourceDefinition", "spec": {"versions": [
		{"name": "v1", "schema": {"openAPIV3Schema": {"type": "object", "description": "a", "properties": {"name": {"type": "string"}}}}},
		{"name": "v2", "schema": {"openAPIV3Schema": {"type": "object", "description": "b", "properties": {"name": {"type": "string"}}}}}]}}`)
	decode := func(codec runtime.Codec) *apiextensions.CustomResourceDefinition {
		into := &apiextensions.CustomResourceDefinition{}
		if _, _, err := codec.Decode(data, nil, into); err != nil {
			t.Fatal(err)
		}
		return into
	}
	shared, want := decode(options.StorageConfig.Codec), decode(plain)
	if !reflect.DeepEqual(shared, want) {
		t.Errorf("expected %v, got %v", want, shared)
	}
	properties := func(version int) uintptr {
		return reflect.ValueOf(shared.Spec.Versions[version].Schema.OpenAPIV3Schema.Properties).Pointer()
	}
	if properties(0) != properties(1) {
		t.Error("equal properties of two versions are not shared")
	}
}
