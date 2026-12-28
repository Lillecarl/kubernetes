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
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"slices"
	"sync"
	"testing"
	"time"

	apiextensionsv1 "k8s.io/apiextensions-api/pkg/apis/apiextensions/v1"
	"k8s.io/apiextensions-api/pkg/client/clientset/clientset/fake"
	informers "k8s.io/apiextensions-api/pkg/client/informers/externalversions"
	"k8s.io/apiextensions-apiserver/pkg/controller/establish"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/util/sets"
	"k8s.io/apimachinery/pkg/util/wait"
	apirequest "k8s.io/apiserver/pkg/endpoints/request"
	"k8s.io/apiserver/pkg/registry/generic"
	"k8s.io/apiserver/pkg/server/options"
	"k8s.io/apiserver/pkg/storage"
	etcd3testing "k8s.io/apiserver/pkg/storage/etcd3/testing"
	"k8s.io/apiserver/pkg/storage/storagebackend"
	"k8s.io/apiserver/pkg/storage/storagebackend/factory"
	"k8s.io/apiserver/pkg/util/webhook"
	"k8s.io/client-go/tools/cache"
)

// storageRecorder records the version of each storage that is created, and whether it is destroyed.
type storageRecorder struct {
	// onCreate is called before a storage is created.
	onCreate func(version string) error

	lock      sync.Mutex
	created   []string
	destroyed sets.Set[int]
}

func (r *storageRecorder) decorate(config *storagebackend.ConfigForResource, resourcePrefix string, cacheKeyFunc generic.CacheKeyFunc,
	reverseKeyFunc storage.ReverseKeyFunc, newFunc, newListFunc func() runtime.Object, getAttrsFunc storage.AttrFunc,
	trigger storage.IndexerFuncs, indexers *cache.Indexers) (storage.Interface, factory.DestroyFunc, error) {
	version := newFunc().GetObjectKind().GroupVersionKind().Version
	if r.onCreate != nil {
		if err := r.onCreate(version); err != nil {
			return nil, nil, err
		}
	}
	s, destroy, err := generic.UndecoratedStorage(config, resourcePrefix, cacheKeyFunc, reverseKeyFunc, newFunc, newListFunc, getAttrsFunc, trigger, indexers)
	if err != nil {
		return nil, nil, err
	}
	r.lock.Lock()
	defer r.lock.Unlock()
	id := len(r.created)
	r.created = append(r.created, version)
	return s, func() {
		r.lock.Lock()
		r.destroyed.Insert(id)
		r.lock.Unlock()
		destroy()
	}, nil
}

func (r *storageRecorder) expect(t *testing.T, step string, destroyed int, created ...string) {
	t.Helper()
	r.lock.Lock()
	defer r.lock.Unlock()
	if !slices.Equal(created, r.created) || len(r.destroyed) != destroyed {
		t.Errorf("%s: created %v and destroyed %d storages, expected %v and %d", step, r.created, len(r.destroyed), created, destroyed)
	}
}

type restOptionsGetterFunc func(schema.GroupResource, runtime.Object) (generic.RESTOptions, error)

func (f restOptionsGetterFunc) GetRESTOptions(resource schema.GroupResource, example runtime.Object) (generic.RESTOptions, error) {
	return f(resource, example)
}

func newStorageTestHandler(t *testing.T) (*crdHandler, *apiextensionsv1.CustomResourceDefinition, cache.Store, *storageRecorder) {
	server, storageConfig := etcd3testing.NewUnsecuredEtcd3TestClientServer(t)
	t.Cleanup(func() { server.Terminate(t) })

	crd := multiVersionFixture.DeepCopy()
	crd.Status.Conditions = []apiextensionsv1.CustomResourceDefinitionCondition{
		{Type: apiextensionsv1.NamesAccepted, Status: apiextensionsv1.ConditionTrue},
		{Type: apiextensionsv1.Established, Status: apiextensionsv1.ConditionTrue},
	}
	crdInformer := informers.NewSharedInformerFactory(fake.NewSimpleClientset(), 0).Apiextensions().V1().CustomResourceDefinitions()
	crds := crdInformer.Informer().GetStore()
	if err := crds.Add(crd); err != nil {
		t.Fatal(err)
	}

	recorder := &storageRecorder{destroyed: sets.New[int]()}
	etcdOptions := options.NewEtcdOptions(storageConfig)
	etcdOptions.StorageConfig.Codec = unstructured.UnstructuredJSONScheme
	handler, err := NewCustomResourceDefinitionHandler(
		&versionDiscoveryHandler{}, &groupDiscoveryHandler{},
		crdInformer,
		http.NotFoundHandler(),
		restOptionsGetterFunc(func(resource schema.GroupResource, _ runtime.Object) (generic.RESTOptions, error) {
			return generic.RESTOptions{
				// Each storage changes the codec of its config
				StorageConfig:  etcdOptions.StorageConfig.ForResource(resource),
				Decorator:      recorder.decorate,
				ResourcePrefix: resource.Group + "/" + resource.Resource,
			}, nil
		}),
		dummyAdmissionImpl{},
		&establish.EstablishingController{},
		dummyServiceResolverImpl{},
		func(r webhook.AuthenticationInfoResolver) webhook.AuthenticationInfoResolver { return r },
		1,
		dummyAuthorizerImpl{},
		time.Minute, time.Minute, nil, 3*1024*1024)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(handler.destroy)
	return handler, crd, crds, recorder
}

func listStatus(handler http.Handler, crd *apiextensionsv1.CustomResourceDefinition, version string) int {
	path := "/apis/" + crd.Spec.Group + "/" + version + "/" + crd.Spec.Names.Plural
	req := httptest.NewRequest(http.MethodGet, path, nil)
	req = req.WithContext(apirequest.WithRequestInfo(apirequest.NewContext(), &apirequest.RequestInfo{
		IsResourceRequest: true, Path: path, Verb: "list", APIPrefix: "apis",
		APIGroup: crd.Spec.Group, APIVersion: version, Resource: crd.Spec.Names.Plural,
	}))
	recorder := httptest.NewRecorder()
	handler.ServeHTTP(recorder, req)
	return recorder.Code
}

func TestStorageIsCreatedForRequestedVersion(t *testing.T) {
	handler, crd, _, recorder := newStorageTestHandler(t)
	recorder.onCreate = func(string) error { return errors.New("no connection") }
	if code := listStatus(handler, crd, "v1alpha1"); code != http.StatusInternalServerError {
		t.Errorf("unexpected status %d", code)
	}
	recorder.expect(t, "failed request", 0)
	recorder.onCreate = nil

	// The CRD can stop to serve the version after the handler looked at it.
	if _, storage, err := handler.getOrCreateServedStorageFor(crd.UID, crd.Name, "v1"); storage != nil || err != nil {
		t.Errorf("unexpected storage %v, error %v", storage, err)
	}
	recorder.expect(t, "request for an unknown version", 0)

	var wg sync.WaitGroup
	for range 10 {
		wg.Go(func() {
			if code := listStatus(handler, crd, "v1alpha1"); code != http.StatusOK {
				t.Errorf("unexpected status %d", code)
			}
		})
	}
	wg.Wait()
	recorder.expect(t, "requests for one version", 0, "v1alpha1")

	recorder.onCreate = func(string) error { return errors.New("no connection") }
	for version, status := range map[string]int{"v1alpha1": http.StatusOK, "v1beta1": http.StatusInternalServerError} {
		if code := listStatus(handler, crd, version); code != status {
			t.Errorf("%s: unexpected status %d", version, code)
		}
	}
	recorder.onCreate = nil

	handler.destroy()
	recorder.expect(t, "destroy", 1, "v1alpha1")
}

func TestFinalizerCreatesStorageVersion(t *testing.T) {
	handler, crd, _, recorder := newStorageTestHandler(t)
	crd.Spec.Versions[0].Served = false
	if _, err := handler.GetCustomResourceListerCollectionDeleter(crd); err != nil {
		t.Fatal(err)
	}
	recorder.expect(t, "finalizer", 0, "v1beta1")
}

func TestStorageIsNotCreatedAfterDestroy(t *testing.T) {
	handler, crd, _, recorder := newStorageTestHandler(t)
	if code := listStatus(handler, crd, "v1beta1"); code != http.StatusOK {
		t.Errorf("unexpected status %d", code)
	}
	handler.destroy()
	if code := listStatus(handler, crd, "v1alpha1"); code != http.StatusInternalServerError {
		t.Errorf("unexpected status %d", code)
	}
	recorder.expect(t, "request after destroy", 1, "v1beta1")
}

func TestStorageCreatedDuringChange(t *testing.T) {
	handler, crd, crds, recorder := newStorageTestHandler(t)
	if code := listStatus(handler, crd, "v1beta1"); code != http.StatusOK {
		t.Errorf("unexpected status %d", code)
	}

	started, finish := make(chan struct{}), make(chan struct{})
	recorder.onCreate = func(string) error {
		close(started)
		<-finish
		return nil
	}
	status := make(chan int, 1)
	go func() { status <- listStatus(handler, crd, "v1alpha1") }()
	<-started
	recorder.onCreate = nil

	changed := crd.DeepCopy()
	changed.Spec.Versions[0].Schema.OpenAPIV3Schema.Description = "changed"
	if err := crds.Update(changed); err != nil {
		t.Fatal(err)
	}
	updated := make(chan struct{})
	go func() {
		handler.updateCustomResourceDefinition(crd, changed)
		close(updated)
	}()
	select {
	case <-updated:
		t.Error("the serving info is removed while a storage of it is created")
	case <-time.After(100 * time.Millisecond):
	}
	close(finish)
	if code := <-status; code != http.StatusOK {
		t.Errorf("unexpected status %d", code)
	}
	<-updated

	if code := listStatus(handler, crd, "v1alpha1"); code != http.StatusOK {
		t.Errorf("unexpected status %d", code)
	}
	if err := wait.PollUntilContextTimeout(t.Context(), 50*time.Millisecond, wait.ForeverTestTimeout, true, func(context.Context) (bool, error) {
		recorder.lock.Lock()
		defer recorder.lock.Unlock()
		return len(recorder.destroyed) == 2, nil
	}); err != nil {
		t.Error(err)
	}
	recorder.expect(t, "after the change", 2, "v1beta1", "v1alpha1", "v1alpha1")
}
