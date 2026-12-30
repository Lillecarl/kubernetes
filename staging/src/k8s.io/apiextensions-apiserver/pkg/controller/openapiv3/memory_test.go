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

package openapiv3

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"runtime"
	"testing"

	apiextensionsv1 "k8s.io/apiextensions-api/pkg/apis/apiextensions/v1"
	informers "k8s.io/apiextensions-api/pkg/client/informers/externalversions"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/kube-openapi/pkg/handler3"
)

// BenchmarkPublish publishes the specs of 100 CRDs in 50 groups and requests
// the discovery document, which needs the etag of each group version. It
// reports the memory that the specs use afterwards.
func BenchmarkPublish(b *testing.B) {
	crds := make([]*apiextensionsv1.CustomResourceDefinition, 100)
	for i := range crds {
		group := fmt.Sprintf("group%d.example.com", i/2)
		properties := map[string]apiextensionsv1.JSONSchemaProps{}
		for f := range 200 {
			properties[fmt.Sprintf("field%d", f)] = apiextensionsv1.JSONSchemaProps{Type: "string", Description: fmt.Sprintf("Field %d of CRD %d.", f, i)}
		}
		crds[i] = &apiextensionsv1.CustomResourceDefinition{
			ObjectMeta: metav1.ObjectMeta{Name: fmt.Sprintf("things%d.%s", i, group), UID: "uid", Generation: 1},
			Spec: apiextensionsv1.CustomResourceDefinitionSpec{
				Group: group,
				Scope: apiextensionsv1.NamespaceScoped,
				Names: apiextensionsv1.CustomResourceDefinitionNames{
					Plural: fmt.Sprintf("things%d", i), Singular: fmt.Sprintf("thing%d", i),
					Kind: fmt.Sprintf("Thing%d", i), ListKind: fmt.Sprintf("Thing%dList", i),
				},
				Versions: []apiextensionsv1.CustomResourceDefinitionVersion{{
					Name: "v1", Served: true, Storage: true,
					Schema: &apiextensionsv1.CustomResourceValidation{OpenAPIV3Schema: &apiextensionsv1.JSONSchemaProps{Type: "object", Properties: properties}},
				}},
			},
			Status: apiextensionsv1.CustomResourceDefinitionStatus{
				Conditions: []apiextensionsv1.CustomResourceDefinitionCondition{{Type: apiextensionsv1.Established, Status: apiextensionsv1.ConditionTrue}},
			},
		}
	}
	inUse := func() float64 {
		runtime.GC()
		runtime.GC()
		m := runtime.MemStats{}
		runtime.ReadMemStats(&m)
		return float64(m.HeapAlloc) / (1 << 20)
	}

	b.ReportAllocs()
	var used float64
	for b.Loop() {
		informer := informers.NewSharedInformerFactory(nil, 0).Apiextensions().V1().CustomResourceDefinitions()
		c := NewController(informer)
		c.openAPIV3Service = handler3.NewOpenAPIService()
		b.StopTimer()
		before := inUse()
		b.StartTimer()
		for _, crd := range crds {
			if err := informer.Informer().GetIndexer().Add(crd); err != nil {
				b.Fatal(err)
			}
			if err := c.sync(crd.Name); err != nil {
				b.Fatal(err)
			}
		}
		w := httptest.NewRecorder()
		c.openAPIV3Service.HandleDiscovery(w, httptest.NewRequest(http.MethodGet, "/openapi/v3", nil))
		if w.Code != http.StatusOK {
			b.Fatalf("unexpected status %d", w.Code)
		}
		b.StopTimer()
		used = inUse() - before
		runtime.KeepAlive(c)
		c.queue.ShutDown()
		b.StartTimer()
	}
	b.ReportMetric(used, "MB-in-use")
}
