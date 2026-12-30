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
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/cache"
	"k8s.io/kube-openapi/pkg/handler3"
)

const widgetsPath = "/openapi/v3/apis/example.com/v1"

func newWidgets(uid string, generation int64, description string) *apiextensionsv1.CustomResourceDefinition {
	return &apiextensionsv1.CustomResourceDefinition{
		ObjectMeta: metav1.ObjectMeta{Name: "widgets.example.com", UID: types.UID(uid), Generation: generation},
		Spec: apiextensionsv1.CustomResourceDefinitionSpec{
			Group: "example.com",
			Scope: apiextensionsv1.NamespaceScoped,
			Names: apiextensionsv1.CustomResourceDefinitionNames{Plural: "widgets", Singular: "widget", Kind: "Widget", ListKind: "WidgetList"},
			Versions: []apiextensionsv1.CustomResourceDefinitionVersion{{
				Name: "v1", Served: true, Storage: true,
				Schema: &apiextensionsv1.CustomResourceValidation{OpenAPIV3Schema: &apiextensionsv1.JSONSchemaProps{
					Type: "object", Description: description,
				}},
			}},
		},
		Status: apiextensionsv1.CustomResourceDefinitionStatus{
			Conditions: []apiextensionsv1.CustomResourceDefinitionCondition{{Type: apiextensionsv1.Established, Status: apiextensionsv1.ConditionTrue}},
		},
	}
}

type testEnv struct {
	*Controller
	store cache.Indexer
	mux   *http.ServeMux
}

func newTestEnv(tb testing.TB) *testEnv {
	tb.Helper()
	informer := informers.NewSharedInformerFactory(nil, 0).Apiextensions().V1().CustomResourceDefinitions()
	env := &testEnv{Controller: NewController(informer), store: informer.Informer().GetIndexer(), mux: http.NewServeMux()}
	env.openAPIV3Service = handler3.NewOpenAPIService()
	env.mux.HandleFunc("/openapi/v3/", env.openAPIV3Service.HandleGroupVersion)
	return env
}

func (e *testEnv) set(tb testing.TB, crd *apiextensionsv1.CustomResourceDefinition) {
	tb.Helper()
	if err := e.store.Update(crd); err != nil {
		tb.Fatal(err)
	}
	if err := e.sync(crd.Name); err != nil {
		tb.Fatal(err)
	}
}

func (e *testEnv) published(path string) string {
	recorder := httptest.NewRecorder()
	e.mux.ServeHTTP(recorder, httptest.NewRequest(http.MethodGet, path, nil))
	return recorder.Body.String()
}

func TestSyncBuildsOncePerGeneration(t *testing.T) {
	env := newTestEnv(t)
	expect := func(step, description string) {
		t.Helper()
		if !strings.Contains(env.published(widgetsPath), description) {
			t.Errorf("%s: the published spec does not contain %q", step, description)
		}
	}

	env.set(t, newWidgets("uid1", 1, "widget-first"))
	expect("create", "widget-first")

	// The API server increments the generation with every change of the spec,
	// so this object cannot exist. It shows that nothing is built for it.
	env.set(t, newWidgets("uid1", 1, "widget-ignored"))
	expect("same generation", "widget-first")

	env.set(t, newWidgets("uid1", 2, "widget-second"))
	expect("new generation", "widget-second")

	// Deleted and created again between two syncs.
	env.set(t, newWidgets("uid2", 2, "widget-third"))
	expect("new UID", "widget-third")

	notEstablished := newWidgets("uid2", 2, "widget-third")
	notEstablished.Status.Conditions = nil
	env.set(t, notEstablished)
	if body := env.published(widgetsPath); body != "" {
		t.Errorf("not established: the spec is still published")
	}
	env.set(t, newWidgets("uid2", 2, "widget-third"))
	expect("established again", "widget-third")
}

func TestSyncRemovesVersions(t *testing.T) {
	e := newTestEnv(t)
	widgets := func(generation int64, served map[string]bool) *apiextensionsv1.CustomResourceDefinition {
		crd := newWidgets("uid", generation, "text")
		version := crd.Spec.Versions[0]
		crd.Spec.Versions = nil
		for _, name := range []string{"v1", "v2"} {
			if isServed, exists := served[name]; exists {
				v := *version.DeepCopy()
				v.Name, v.Served, v.Storage = name, isServed, name == "v1"
				crd.Spec.Versions = append(crd.Spec.Versions, v)
			}
		}
		return crd
	}
	for i, tc := range []struct {
		name   string
		served map[string]bool
		want   bool
	}{
		{"served", map[string]bool{"v1": true, "v2": true}, true},
		{"not served", map[string]bool{"v1": true, "v2": false}, false},
		{"served again", map[string]bool{"v1": true, "v2": true}, true},
		{"removed", map[string]bool{"v1": true}, false},
	} {
		e.set(t, widgets(int64(i+1), tc.served))
		if e.published("/openapi/v3/apis/example.com/v1") == "" {
			t.Errorf("%s: v1 is not published", tc.name)
		}
		if got := e.published("/openapi/v3/apis/example.com/v2") != ""; got != tc.want {
			t.Errorf("%s: v2 published: %v, want %v", tc.name, got, tc.want)
		}
	}
}

func TestSyncRepeatsFailedBuild(t *testing.T) {
	env := newTestEnv(t)
	env.set(t, newWidgets("uid", 1, "widget-first"))

	invalid := newWidgets("uid", 2, "widget-invalid")
	invalid.Spec.Versions[0].Schema.OpenAPIV3Schema.Default = &apiextensionsv1.JSON{Raw: []byte("{")}
	env.set(t, invalid)
	if !strings.Contains(env.published(widgetsPath), "widget-first") {
		t.Error("the last valid spec is not published")
	}

	env.set(t, newWidgets("uid", 2, "widget-second"))
	if !strings.Contains(env.published(widgetsPath), "widget-second") {
		t.Error("the spec was not built again after an error")
	}
}

func TestSyncRemovesVersionWhileAnotherFails(t *testing.T) {
	env := newTestEnv(t)
	first := newWidgets("uid", 1, "widget-first")
	v2 := *first.Spec.Versions[0].DeepCopy()
	v2.Name, v2.Storage = "v2", false
	first.Spec.Versions = append(first.Spec.Versions, v2)
	env.set(t, first)

	second := newWidgets("uid", 2, "widget-invalid")
	second.Spec.Versions[0].Schema.OpenAPIV3Schema.Default = &apiextensionsv1.JSON{Raw: []byte("{")}
	env.set(t, second)
	if !strings.Contains(env.published(widgetsPath), "widget-first") {
		t.Error("the last valid spec of v1 is not published")
	}
	if env.published("/openapi/v3/apis/example.com/v2") != "" {
		t.Error("the removed v2 is still published")
	}
}
