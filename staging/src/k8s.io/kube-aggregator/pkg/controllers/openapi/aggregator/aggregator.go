/*
Copyright 2017 The Kubernetes Authors.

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

package aggregator

import (
	"crypto/sha256"
	"errors"
	"fmt"
	"net/http"
	"sync"
	"sync/atomic"
	"time"

	restful "github.com/emicklei/go-restful/v3"

	"k8s.io/apiserver/pkg/endpoints/metrics"
	genericfeatures "k8s.io/apiserver/pkg/features"
	"k8s.io/apiserver/pkg/server"
	utilfeature "k8s.io/apiserver/pkg/util/feature"
	"k8s.io/klog/v2"
	v1 "k8s.io/kube-aggregator/pkg/apis/apiregistration/v1"
	"k8s.io/kube-openapi/pkg/aggregator"
	"k8s.io/kube-openapi/pkg/builder"
	"k8s.io/kube-openapi/pkg/cached"
	"k8s.io/kube-openapi/pkg/common"
	"k8s.io/kube-openapi/pkg/common/restfuladapter"
	"k8s.io/kube-openapi/pkg/handler"
	"k8s.io/kube-openapi/pkg/validation/spec"
)

var ErrAPIServiceNotFound = errors.New("resource not found")

// SpecAggregator calls out to http handlers of APIServices and merges specs. It keeps state of the last
// known specs including the http etag.
type SpecAggregator interface {
	AddUpdateAPIService(apiService *v1.APIService, handler http.Handler) error
	// UpdateAPIServiceSpec updates the APIService. It returns ErrAPIServiceNotFound if the APIService doesn't exist.
	UpdateAPIServiceSpec(apiServiceName string) error
	RemoveAPIService(apiServiceName string)
}

const (
	aggregatorUser                = "system:aggregator"
	specDownloadTimeout           = time.Minute
	localDelegateChainNamePattern = "k8s_internal_local_delegation_chain_%010d"

	// A randomly generated UUID to differentiate local and remote eTags.
	locallyGeneratedEtagPrefix = "\"6E8F849B434D4B98A569B9D7718876E9-"
)

// openAPISpecInfo is used to store OpenAPI specs.
// The apiService object is used to sort specs with their priorities.
type openAPISpecInfo struct {
	apiService v1.APIService
	// spec is the cached OpenAPI spec, serialized
	spec cached.LastSuccess[[]byte]
	// valid is the last spec that could be split for a merge, normally the
	// same bytes as spec.
	valid atomic.Pointer[cached.Result[[]byte]]

	// The downloader is used only for non-local apiservices to
	// re-update the spec every so often.
	// Calling Get() is not thread safe and should only be called by a single
	// thread via the openapi controller.
	downloader CacheableDownloader
}

// parse splits a serialized spec. The last valid one replaces an invalid one, so
// that the changes of other specs are still published. The etag is that of the
// spec that is used.
func (i *openAPISpecInfo) parse(name string, source cached.Result[[]byte]) (*aggregator.RawSpec, string, error) {
	parsed, err := aggregator.ParseRawSpec(source.Value)
	if err == nil {
		i.valid.Store(&source)
		return parsed, source.Etag, nil
	}
	klog.Errorf("Invalid OpenAPI spec of %s: %v", name, err)
	if valid := i.valid.Load(); valid != nil {
		parsed, err = aggregator.ParseRawSpec(valid.Value)
		return parsed, valid.Etag, err
	}
	return nil, "", err
}

type specAggregator struct {
	// mutex protects the specsByAPIServiceName map and its contents.
	mutex sync.Mutex

	// Map of API Services' OpenAPI specs by their name
	specsByAPIServiceName map[string]*openAPISpecInfo

	// provided for dynamic OpenAPI spec
	openAPIVersionedService *handler.OpenAPIService

	downloader *Downloader
}

func buildAndRegisterSpecAggregatorForLocalServices(downloader *Downloader, lazyAggregatorSpec cached.Value[*spec.Swagger], delegationHandlers []http.Handler, pathHandler common.PathHandler) *specAggregator {
	s := &specAggregator{
		downloader:            downloader,
		specsByAPIServiceName: map[string]*openAPISpecInfo{},
	}
	s.addLocalSpec(fmt.Sprintf(localDelegateChainNamePattern, 0), cached.Transform(func(s *spec.Swagger, etag string, err error) ([]byte, string, error) {
		if err != nil {
			return nil, "", err
		}
		json, err := s.MarshalJSON()
		return json, etag, err
	}, lazyAggregatorSpec))
	for i, handler := range delegationHandlers {
		name := fmt.Sprintf(localDelegateChainNamePattern, i+1)

		spec := newLocalDownloader(name, downloader, handler)
		s.addLocalSpec(name, spec)
	}

	s.openAPIVersionedService = handler.NewOpenAPIServiceJSONLazy(s.buildMergeSpecLocked())
	s.openAPIVersionedService.RegisterOpenAPIVersionedService("/openapi/v2", instrumentedPathHandler{delegate: pathHandler})
	return s
}

type instrumentedPathHandler struct {
	delegate common.PathHandler
}

// Handle is called once to register the handler, not per request.
func (i instrumentedPathHandler) Handle(path string, h http.Handler) {
	i.delegate.Handle(path, metrics.InstrumentHandlerFunc("GET",
		/* group = */ "",
		/* version = */ "",
		/* resource = */ "",
		/* subresource = */ "openapi/v2",
		/* scope = */ "",
		/* component = */ "",
		/* deprecated = */ false,
		/* removedRelease = */ "",
		h.ServeHTTP))
}

// BuildAndRegisterAggregator registered OpenAPI aggregator handler. This function is not thread safe as it only being called on startup.
func BuildAndRegisterAggregator(downloader *Downloader, delegationTarget server.DelegationTarget, webServices []*restful.WebService,
	config *common.Config, pathHandler common.PathHandler) (SpecAggregator, error) {

	cfg := *config
	lazyAggregatorSpec := cached.Once(cached.Func(func() (*spec.Swagger, string, error) {
		aggregatorOpenAPISpec, err := builder.BuildOpenAPISpecFromRoutes(restfuladapter.AdaptWebServices(webServices), &cfg)
		if err != nil {
			klog.Errorf("Failed to build OpenAPI v2 spec for aggregator: %v", err)
			return nil, "", err
		}
		aggregatorOpenAPISpec.Definitions = handler.PruneDefaults(aggregatorOpenAPISpec.Definitions)
		return aggregatorOpenAPISpec, "never-changes", nil
	}))
	if !utilfeature.DefaultFeatureGate.Enabled(genericfeatures.OpenAPIV2LazyBuild) {
		if _, _, err := lazyAggregatorSpec.Get(); err != nil {
			return nil, err
		}
	}

	var delegationHandlers []http.Handler

	for delegate := delegationTarget; delegate != nil; delegate = delegate.NextDelegate() {
		handler := delegate.UnprotectedHandler()
		if handler == nil {
			continue
		}
		// ignore errors for the empty delegate we attach at the end the chain
		// atm the empty delegate returns 503 when the server hasn't been fully initialized
		// and the spec downloader only silences 404s
		if len(delegate.ListedPaths()) == 0 && delegate.NextDelegate() == nil {
			continue
		}
		delegationHandlers = append(delegationHandlers, handler)
	}
	s := buildAndRegisterSpecAggregatorForLocalServices(downloader, lazyAggregatorSpec, delegationHandlers, pathHandler)
	return s, nil
}

func (s *specAggregator) addLocalSpec(name string, cachedSpec cached.Value[[]byte]) {
	service := v1.APIService{}
	service.Name = name
	info := &openAPISpecInfo{
		apiService: service,
	}
	info.spec.Store(cachedSpec)
	s.specsByAPIServiceName[name] = info
}

// buildMergeSpecLocked creates a new cached mergeSpec from the list of cached specs.
// It holds and returns serialized specs.
func (s *specAggregator) buildMergeSpecLocked() cached.Value[[]byte] {
	apiServices := make([]*v1.APIService, 0, len(s.specsByAPIServiceName))
	for k := range s.specsByAPIServiceName {
		apiServices = append(apiServices, &s.specsByAPIServiceName[k].apiService)
	}
	sortByPriority(apiServices)
	caches := make([]cached.Value[[]byte], len(apiServices))
	names := make([]string, len(apiServices))
	infos := make([]*openAPISpecInfo, len(apiServices))
	for i, apiService := range apiServices {
		infos[i] = s.specsByAPIServiceName[apiService.Name]
		caches[i] = skipFailed(&infos[i].spec)
		names[i] = apiService.Name
	}

	return cached.MergeList(func(results []cached.Result[[]byte]) ([]byte, string, error) {
		var merged *aggregator.RawSpec
		etags := make([]string, 0, len(results))
		for i, specInfo := range results {
			if len(specInfo.Value) == 0 {
				continue
			}
			result, etag, err := infos[i].parse(names[i], specInfo)
			if err != nil {
				continue
			}
			if merged == nil {
				// Paths, Definitions and parameters are set by MergeRawSpecs
				merged = &aggregator.RawSpec{Root: result.Root}
			}
			// Two API services of one server can have the same etag.
			etags = append(etags, names[i], etag)
			if err := aggregator.MergeRawSpecs(merged, result); err != nil {
				return nil, "", fmt.Errorf("failed to build merge specs: %v", err)
			}
		}
		if merged == nil {
			return nil, "", errors.New("no OpenAPI spec is available")
		}
		json, err := merged.MarshalJSON()
		if err != nil {
			return nil, "", fmt.Errorf("failed to serialize merged specs: %v", err)
		}
		// Printing the etags list is stable because it is sorted.
		return json, fmt.Sprintf("%x", sha256.Sum256([]byte(fmt.Sprintf("%#v", etags)))), nil
	}, caches)
}

// skipFailed replaces an error of the source by an empty spec. MergeList merges
// again at each request while a source has an error, and an API service without
// a spec can stay in this state.
func skipFailed(source cached.Value[[]byte]) cached.Value[[]byte] {
	return cached.Func(func() ([]byte, string, error) {
		json, etag, err := source.Get()
		if err != nil {
			// APIService name and err message will be included in
			// the error message as part of decorateError
			klog.Warning(err)
			return nil, "", nil
		}
		return json, etag, nil
	})
}

// updateServiceLocked updates the spec cache by downloading the latest
// version of the spec.
func (s *specAggregator) updateServiceLocked(name string) error {
	specInfo, exists := s.specsByAPIServiceName[name]
	if !exists {
		return ErrAPIServiceNotFound
	}
	result, etag, err := specInfo.downloader.Get()
	if err != nil {
		// The last spec stays.
		return err
	}
	specInfo.spec.Store(cached.Result[[]byte]{Value: result, Etag: etag})
	return nil
}

// UpdateAPIServiceSpec updates the api service. It is thread safe.
func (s *specAggregator) UpdateAPIServiceSpec(apiServiceName string) error {
	s.mutex.Lock()
	defer s.mutex.Unlock()
	return s.updateServiceLocked(apiServiceName)
}

// AddUpdateAPIService adds the api service. It is thread safe. If the
// apiservice already exists, it will be updated.
func (s *specAggregator) AddUpdateAPIService(apiService *v1.APIService, handler http.Handler) error {
	if apiService.Spec.Service == nil {
		return nil
	}
	s.mutex.Lock()
	defer s.mutex.Unlock()

	existingSpec, exists := s.specsByAPIServiceName[apiService.Name]
	if !exists {
		specInfo := &openAPISpecInfo{
			apiService: *apiService,
			downloader: NewCacheableDownloader(apiService.Name, s.downloader, handler, "/apis/"+apiService.Spec.Group+"/"+apiService.Spec.Version+"/"),
		}
		specInfo.spec.Store(cached.Result[[]byte]{Err: fmt.Errorf("spec for apiservice %s is not yet available", apiService.Name)})
		s.specsByAPIServiceName[apiService.Name] = specInfo
		s.openAPIVersionedService.UpdateJSONLazy(s.buildMergeSpecLocked())
	} else {
		existingSpec.apiService = *apiService
		existingSpec.downloader.UpdateHandler(handler)
	}

	return nil
}

// RemoveAPIService removes an api service from OpenAPI aggregation. If it does not exist, no error is returned.
// It is thread safe.
func (s *specAggregator) RemoveAPIService(apiServiceName string) {
	s.mutex.Lock()
	defer s.mutex.Unlock()

	if _, exists := s.specsByAPIServiceName[apiServiceName]; !exists {
		return
	}
	delete(s.specsByAPIServiceName, apiServiceName)
	// Re-create the mergeSpec for the new list of apiservices
	s.openAPIVersionedService.UpdateJSONLazy(s.buildMergeSpecLocked())
}
