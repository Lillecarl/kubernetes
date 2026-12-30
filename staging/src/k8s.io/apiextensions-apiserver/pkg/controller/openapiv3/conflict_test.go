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
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	apiextensionsv1 "k8s.io/apiextensions-api/pkg/apis/apiextensions/v1"
	informers "k8s.io/apiextensions-api/pkg/client/informers/externalversions"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/kube-openapi/pkg/handler3"
)

// The naming controller refuses a name that another CRD has, but the name stays
// in the spec of the CRD, from which the OpenAPI spec is built.
func TestConflictKeepsPublishedSpec(t *testing.T) {
	t.Run("requested before", func(t *testing.T) { testConflict(t, true) })
	t.Run("not requested before", func(t *testing.T) { testConflict(t, false) })
}

func testConflict(t *testing.T, requestBefore bool) {
	informer := informers.NewSharedInformerFactory(nil, 0).Apiextensions().V1().CustomResourceDefinitions()
	c := NewController(informer)
	defer c.queue.ShutDown()
	c.openAPIV3Service = handler3.NewOpenAPIService()

	generation := int64(0)
	set := func(kind, listKind string) {
		t.Helper()
		generation++
		plural := strings.ToLower(kind) + "s"
		crd := &apiextensionsv1.CustomResourceDefinition{
			ObjectMeta: metav1.ObjectMeta{Name: plural + ".example.com", UID: "uid", Generation: generation},
			Spec: apiextensionsv1.CustomResourceDefinitionSpec{
				Group:    "example.com",
				Scope:    apiextensionsv1.NamespaceScoped,
				Names:    apiextensionsv1.CustomResourceDefinitionNames{Plural: plural, Singular: strings.ToLower(kind), Kind: kind, ListKind: listKind},
				Versions: []apiextensionsv1.CustomResourceDefinitionVersion{{Name: "v1", Served: true, Storage: true}},
			},
			Status: apiextensionsv1.CustomResourceDefinitionStatus{
				Conditions: []apiextensionsv1.CustomResourceDefinitionCondition{{Type: apiextensionsv1.Established, Status: apiextensionsv1.ConditionTrue}},
			},
		}
		if err := informer.Informer().GetIndexer().Update(crd); err != nil {
			t.Fatal(err)
		}
		if err := c.sync(crd.Name); err != nil {
			t.Fatal(err)
		}
	}
	expect := func(step string, kinds ...string) {
		t.Helper()
		w := httptest.NewRecorder()
		c.openAPIV3Service.HandleGroupVersion(w, httptest.NewRequest(http.MethodGet, "/openapi/v3/apis/example.com/v1", nil))
		for _, kind := range kinds {
			if !strings.Contains(w.Body.String(), `"com.example.v1.`+kind+`":`) {
				t.Errorf("%s: %s is not in the published spec, status %d", step, kind, w.Code)
			}
		}
	}

	set("Beta", "BetaList")
	set("Alpha", "AlphaList")
	if requestBefore {
		expect("two CRDs", "Alpha", "AlphaList", "Beta", "BetaList")
	}
	set("Alpha", "BetaList")
	expect("conflict", "Alpha", "AlphaList", "Beta", "BetaList")
	set("Alpha", "AlphasList")
	expect("conflict solved", "Alpha", "AlphasList", "Beta", "BetaList")
}
