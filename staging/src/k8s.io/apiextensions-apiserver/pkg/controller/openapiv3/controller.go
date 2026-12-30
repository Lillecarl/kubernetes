/*
Copyright 2021 The Kubernetes Authors.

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
	"encoding/json"
	"fmt"
	"maps"
	"slices"
	"sync"
	"time"

	"github.com/google/uuid"

	"k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/runtime/schema"
	utilruntime "k8s.io/apimachinery/pkg/util/runtime"
	"k8s.io/apimachinery/pkg/util/sets"
	"k8s.io/apimachinery/pkg/util/wait"
	"k8s.io/client-go/tools/cache"
	"k8s.io/client-go/util/workqueue"
	"k8s.io/klog/v2"
	"k8s.io/kube-openapi/pkg/cached"
	"k8s.io/kube-openapi/pkg/compressed"
	"k8s.io/kube-openapi/pkg/handler3"

	apiextensionsv1 "k8s.io/apiextensions-api/pkg/apis/apiextensions/v1"
	informers "k8s.io/apiextensions-api/pkg/client/informers/externalversions/apiextensions/v1"
	listers "k8s.io/apiextensions-api/pkg/client/listers/apiextensions/v1"
	apiextensionshelpers "k8s.io/apiextensions-apiserver/pkg/apihelpers"
	"k8s.io/apiextensions-apiserver/pkg/controller/openapi/builder"
)

// Controller watches CustomResourceDefinitions and publishes OpenAPI v3
type Controller struct {
	crdLister  listers.CustomResourceDefinitionLister
	crdsSynced cache.InformerSynced

	// To allow injection for testing.
	syncFn func(string) error

	queue workqueue.TypedRateLimitingInterface[string]

	openAPIV3Service *handler3.OpenAPIService

	// specs per version and per CRD name
	lock             sync.Mutex
	specsByGVandName map[schema.GroupVersion]map[string]crdSpec
	// builtByName maps the name of a CRD to the UID and generation that its
	// specs were built from.
	builtByName map[string]string
}

// crdSpec is the spec of one version of a CRD.
type crdSpec struct {
	// document is the serialized spec. A parsed spec takes far more memory.
	document compressed.Document
	// schemas are the names of the schemas that only this CRD defines.
	schemas []string
}

// NewController creates a new Controller with input CustomResourceDefinition informer
func NewController(crdInformer informers.CustomResourceDefinitionInformer) *Controller {
	c := &Controller{
		crdLister:  crdInformer.Lister(),
		crdsSynced: crdInformer.Informer().HasSynced,
		queue: workqueue.NewTypedRateLimitingQueueWithConfig(
			workqueue.DefaultTypedControllerRateLimiter[string](),
			workqueue.TypedRateLimitingQueueConfig[string]{Name: "crd_openapi_v3_controller"},
		),
		specsByGVandName: map[schema.GroupVersion]map[string]crdSpec{},
		builtByName:      map[string]string{},
	}

	crdInformer.Informer().AddEventHandler(cache.ResourceEventHandlerFuncs{
		AddFunc:    c.addCustomResourceDefinition,
		UpdateFunc: c.updateCustomResourceDefinition,
		DeleteFunc: c.deleteCustomResourceDefinition,
	})

	c.syncFn = c.sync
	return c
}

// Run sets openAPIAggregationManager and starts workers
func (c *Controller) Run(openAPIV3Service *handler3.OpenAPIService, stopCh <-chan struct{}) {
	defer utilruntime.HandleCrash()
	defer c.queue.ShutDown()
	defer klog.Infof("Shutting down OpenAPI V3 controller")

	klog.Infof("Starting OpenAPI V3 controller")

	c.openAPIV3Service = openAPIV3Service

	if !cache.WaitForCacheSync(stopCh, c.crdsSynced) {
		utilruntime.HandleError(fmt.Errorf("timed out waiting for caches to sync"))
		return
	}

	crds, err := c.crdLister.List(labels.Everything())
	if err != nil {
		utilruntime.HandleError(fmt.Errorf("failed to initially list all CRDs: %v", err))
		return
	}
	for _, crd := range crds {
		if !apiextensionshelpers.IsCRDConditionTrue(crd, apiextensionsv1.Established) {
			continue
		}
		c.buildV3Specs(crd)
	}

	// only start one worker thread since its a slow moving API
	go wait.Until(c.runWorker, time.Second, stopCh)

	<-stopCh
}

func (c *Controller) runWorker() {
	for c.processNextWorkItem() {
	}
}

func (c *Controller) processNextWorkItem() bool {
	key, quit := c.queue.Get()
	if quit {
		return false
	}
	defer c.queue.Done(key)

	// log slow aggregations
	start := time.Now()
	defer func() {
		elapsed := time.Since(start)
		if elapsed > time.Second {
			klog.Warningf("slow openapi aggregation of %q: %s", key, elapsed)
		}
	}()

	err := c.syncFn(key)
	if err == nil {
		c.queue.Forget(key)
		return true
	}

	utilruntime.HandleError(fmt.Errorf("%v failed with: %v", key, err))
	c.queue.AddRateLimited(key)
	return true
}

func (c *Controller) sync(name string) error {
	c.lock.Lock()
	defer c.lock.Unlock()

	crd, err := c.crdLister.Get(name)
	if err != nil && !errors.IsNotFound(err) {
		return err
	}

	if errors.IsNotFound(err) || !apiextensionshelpers.IsCRDConditionTrue(crd, apiextensionsv1.Established) {
		c.deleteCRD(name)
		return nil
	}

	c.buildV3Specs(crd)
	return nil
}

func (c *Controller) deleteCRD(name string) {
	delete(c.builtByName, name)
	for gv, crdListForGV := range c.specsByGVandName {
		_, needOpenAPIUpdate := crdListForGV[name]
		if needOpenAPIUpdate {
			delete(crdListForGV, name)
			if len(crdListForGV) == 0 {
				delete(c.specsByGVandName, gv)
			}
			regenerationCounter.With(map[string]string{"group": gv.Group, "version": gv.Version, "crd": name, "reason": "remove"})
			c.updateGroupVersion(gv)
		}
	}
}

func (c *Controller) updateGroupVersion(gv schema.GroupVersion) error {
	if _, ok := c.specsByGVandName[gv]; !ok {
		c.openAPIV3Service.DeleteGroupVersion(groupVersionToOpenAPIV3Path(gv))
		return nil
	}

	schemaNames := sets.New[string]()
	specs := make([]compressed.Document, 0, len(c.specsByGVandName[gv]))
	for _, name := range slices.Sorted(maps.Keys(c.specsByGVandName[gv])) {
		spec := c.specsByGVandName[gv][name]
		for _, schemaName := range spec.schemas {
			if schemaNames.Has(schemaName) {
				// The published spec stays.
				err := fmt.Errorf("failed to merge the OpenAPI v3 specs of %s: more than one CRD defines schema %s", gv, schemaName)
				utilruntime.HandleError(err)
				return err
			}
			schemaNames.Insert(schemaName)
		}
		specs = append(specs, spec.document)
	}

	// Merge on the first request: at startup this is called for each CRD.
	c.openAPIV3Service.UpdateGroupVersionDocumentLazy(groupVersionToOpenAPIV3Path(gv), cached.Once(cached.Func(func() (compressed.Document, string, error) {
		merged, err := mergeSpecs(specs)
		return merged, uuid.New().String(), err
	})))
	return nil
}

func mergeSpecs(specs []compressed.Document) (compressed.Document, error) {
	if len(specs) == 1 {
		// Most group versions have one CRD. Do not hold its spec twice.
		return specs[0], nil
	}
	serialized := make([][]byte, 0, len(specs))
	for _, spec := range specs {
		data, err := spec.Bytes()
		if err != nil {
			return compressed.Document{}, err
		}
		serialized = append(serialized, data)
	}
	merged, err := builder.MergeSerializedSpecsV3(serialized...)
	if err != nil {
		return compressed.Document{}, err
	}
	return compressed.New(merged), nil
}

func (c *Controller) updateCRDSpec(crd *apiextensionsv1.CustomResourceDefinition, name, versionName string, v3 crdSpec) error {
	gv := schema.GroupVersion{
		Group:   crd.Spec.Group,
		Version: versionName,
	}

	_, ok := c.specsByGVandName[gv]
	reason := "update"
	if !ok {
		reason = "add"
		c.specsByGVandName[gv] = map[string]crdSpec{}
	}

	oldSpec, ok := c.specsByGVandName[gv][name]
	if ok {
		if oldSpec.document.SHA512() == v3.document.SHA512() {
			// no changes to CRD
			return nil
		}
	}
	c.specsByGVandName[gv][name] = v3
	regenerationCounter.With(map[string]string{"crd": name, "group": gv.Group, "version": gv.Version, "reason": reason})
	return c.updateGroupVersion(gv)
}

// buildV3Specs builds the specs of all served versions of the CRD. It does
// nothing if they were built from this UID and generation before: the specs
// depend on crd.Spec only, and the informer resync and every status update
// queue the CRD again.
func (c *Controller) buildV3Specs(crd *apiextensionsv1.CustomResourceDefinition) {
	built := fmt.Sprintf("%s,%d", crd.UID, crd.Generation)
	if c.builtByName[crd.Name] == built {
		return
	}
	for _, v := range crd.Spec.Versions {
		if !v.Served {
			continue
		}
		if err := c.buildV3Spec(crd, crd.Name, v.Name); err != nil {
			utilruntime.HandleError(fmt.Errorf("failed to build the OpenAPI v3 spec of CRD %s, version %s: %w", crd.Name, v.Name, err))
			built = ""
		}
	}
	c.builtByName[crd.Name] = built
}

func (c *Controller) buildV3Spec(crd *apiextensionsv1.CustomResourceDefinition, name, versionName string) error {
	v3, err := builder.BuildOpenAPIV3(crd, versionName, builder.Options{
		V2: false,
	})

	if err != nil {
		return err
	}

	serialized, err := json.Marshal(v3)
	if err != nil {
		return err
	}

	c.updateCRDSpec(crd, name, versionName, crdSpec{document: compressed.New(serialized), schemas: builder.OwnSchemasV3(v3)})
	return nil
}

func (c *Controller) addCustomResourceDefinition(obj interface{}) {
	castObj := obj.(*apiextensionsv1.CustomResourceDefinition)
	klog.V(4).Infof("Adding customresourcedefinition %s", castObj.Name)
	c.enqueue(castObj)
}

func (c *Controller) updateCustomResourceDefinition(oldObj, newObj interface{}) {
	castNewObj := newObj.(*apiextensionsv1.CustomResourceDefinition)
	klog.V(4).Infof("Updating customresourcedefinition %s", castNewObj.Name)
	c.enqueue(castNewObj)
}

func (c *Controller) deleteCustomResourceDefinition(obj interface{}) {
	castObj, ok := obj.(*apiextensionsv1.CustomResourceDefinition)
	if !ok {
		tombstone, ok := obj.(cache.DeletedFinalStateUnknown)
		if !ok {
			klog.Errorf("Couldn't get object from tombstone %#v", obj)
			return
		}
		castObj, ok = tombstone.Obj.(*apiextensionsv1.CustomResourceDefinition)
		if !ok {
			klog.Errorf("Tombstone contained object that is not expected %#v", obj)
			return
		}
	}
	klog.V(4).Infof("Deleting customresourcedefinition %q", castObj.Name)
	c.enqueue(castObj)
}

func (c *Controller) enqueue(obj *apiextensionsv1.CustomResourceDefinition) {
	c.queue.Add(obj.Name)
}
