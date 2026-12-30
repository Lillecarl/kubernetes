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
	"bytes"
	"crypto/sha512"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"sync/atomic"

	"k8s.io/apiserver/pkg/authentication/user"
	"k8s.io/apiserver/pkg/endpoints/request"
	"k8s.io/apiserver/pkg/util/responsewriter"
	"k8s.io/klog/v2"
	"k8s.io/kube-openapi/pkg/aggregator"
	"k8s.io/kube-openapi/pkg/validation/spec"
)

type CacheableDownloader interface {
	UpdateHandler(http.Handler)
	// Get returns the serialized spec, its etag and an error.
	Get() ([]byte, string, error)
}

// cacheableDownloader is a downloader that will always return the data
// and the etag.
type cacheableDownloader struct {
	name       string
	downloader *Downloader
	// handler is the http Handler for the apiservice that can be replaced
	handler atomic.Pointer[http.Handler]
	etag    string
	// json is the serialized spec. A parsed spec takes several times the
	// memory, and the specs are merged without parsing them.
	json []byte
	// local is set for a delegate in this process. Its spec is used as it is.
	local bool
	// pathPrefix limits the spec of a remote apiservice.
	pathPrefix string
}

// NewCacheableDownloader creates a downloader that also returns the etag, making it useful to use as a cached dependency.
// It is for a remote apiservice: the spec is parsed, limited to the paths with the prefix and the definitions that they
// use, and serialized again.
func NewCacheableDownloader(apiServiceName string, downloader *Downloader, handler http.Handler, pathPrefix string) CacheableDownloader {
	c := &cacheableDownloader{
		name:       apiServiceName,
		downloader: downloader,
		pathPrefix: pathPrefix,
	}
	c.handler.Store(&handler)
	return c
}

// newLocalDownloader creates a downloader for a delegate in this process.
func newLocalDownloader(name string, downloader *Downloader, handler http.Handler) CacheableDownloader {
	c := &cacheableDownloader{
		name:       name,
		downloader: downloader,
		local:      true,
	}
	c.handler.Store(&handler)
	return c
}

func (d *cacheableDownloader) UpdateHandler(handler http.Handler) {
	d.handler.Store(&handler)
}

func (d *cacheableDownloader) Get() ([]byte, string, error) {
	json, etag, err := d.get()
	if err != nil {
		return json, etag, fmt.Errorf("failed to download %v: %v", d.name, err)
	}
	return json, etag, err
}

func (d *cacheableDownloader) get() ([]byte, string, error) {
	h := *d.handler.Load()
	json, etag, status, err := d.downloader.downloadJSON(h, d.etag)
	if err != nil {
		return nil, "", err
	}
	switch status {
	case http.StatusNotModified:
		// Nothing has changed, do nothing.
	case http.StatusOK:
		if len(json) == 0 {
			// The last spec hides the error from the merge.
			klog.Errorf("Empty OpenAPI spec of %s", d.name)
			return nil, "", errors.New("the OpenAPI spec is empty")
		}
		if etag == d.etag {
			// The server ignores If-None-Match. A new copy would stay next to
			// the one that the merge used.
			break
		}
		if !d.local {
			if json, err = filterJSON(json, d.pathPrefix); err != nil {
				return nil, "", err
			}
		}
		d.etag = etag
		d.json = json
	case http.StatusNotFound:
		return nil, "", ErrAPIServiceNotFound
	default:
		return nil, "", fmt.Errorf("invalid status code: %v", status)
	}
	return d.json, d.etag, nil
}

func filterJSON(json []byte, pathPrefix string) ([]byte, error) {
	openAPISpec := &spec.Swagger{}
	if err := openAPISpec.UnmarshalJSON(json); err != nil {
		return nil, err
	}
	return aggregator.FilterSpecByPathsWithoutSideEffects(openAPISpec, []string{pathPrefix}).MarshalJSON()
}

// Downloader is the OpenAPI downloader type. It will try to download spec from /openapi/v2 or /swagger.json endpoint.
type Downloader struct {
}

// NewDownloader creates a new OpenAPI Downloader.
func NewDownloader() Downloader {
	return Downloader{}
}

func (s *Downloader) handlerWithUser(handler http.Handler, info user.Info) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		req = req.WithContext(request.WithUser(req.Context(), info))
		handler.ServeHTTP(w, req)
	})
}

func etagFor(data []byte) string {
	return fmt.Sprintf("%s%X\"", locallyGeneratedEtagPrefix, sha512.Sum512(data))
}

// Download downloads openAPI spec from /openapi/v2 endpoint of the given handler.
// httpStatus is only valid if err == nil
func (s *Downloader) Download(handler http.Handler, etag string) (returnSpec *spec.Swagger, newEtag string, httpStatus int, err error) {
	json, newEtag, httpStatus, err := s.downloadJSON(handler, etag)
	if err != nil || httpStatus != http.StatusOK {
		return nil, newEtag, httpStatus, err
	}
	openAPISpec := &spec.Swagger{}
	if err := openAPISpec.UnmarshalJSON(json); err != nil {
		return nil, "", 0, err
	}
	return openAPISpec, newEtag, httpStatus, nil
}

// downloadJSON is Download without parsing the spec.
func (s *Downloader) downloadJSON(handler http.Handler, etag string) (json []byte, newEtag string, httpStatus int, err error) {
	handler = s.handlerWithUser(handler, &user.DefaultInfo{Name: aggregatorUser})
	handler = http.TimeoutHandler(handler, specDownloadTimeout, "request timed out")

	req, err := http.NewRequest("GET", "/openapi/v2", nil)
	if err != nil {
		return nil, "", 0, err
	}
	req.Header.Add("Accept", "application/json")

	// Only pass eTag if it is not generated locally
	if len(etag) > 0 && !strings.HasPrefix(etag, locallyGeneratedEtagPrefix) {
		req.Header.Add("If-None-Match", etag)
	}

	writer := responsewriter.NewInMemoryResponseWriter()
	handler.ServeHTTP(writer, req)

	switch writer.RespCode() {
	case http.StatusNotModified:
		if len(etag) == 0 {
			return nil, etag, http.StatusNotModified, fmt.Errorf("http.StatusNotModified is not allowed in absence of etag")
		}
		return nil, etag, http.StatusNotModified, nil
	case http.StatusNotFound:
		// Gracefully skip 404, assuming the server won't provide any spec
		return nil, "", http.StatusNotFound, nil
	case http.StatusOK:
		newEtag = writer.Header().Get("Etag")
		if len(newEtag) == 0 {
			newEtag = etagFor(writer.Data())
			if len(etag) > 0 && strings.HasPrefix(etag, locallyGeneratedEtagPrefix) {
				// The function call with an etag and server does not report an etag.
				// That means this server does not support etag and the etag that passed
				// to the function generated previously by us. Just compare etags and
				// return StatusNotModified if they are the same.
				if etag == newEtag {
					return nil, etag, http.StatusNotModified, nil
				}
			}
		}
		// The buffer of the writer grows in steps and can be larger than its content.
		return bytes.Clone(writer.Data()), newEtag, http.StatusOK, nil
	default:
		return nil, "", 0, fmt.Errorf("failed to retrieve openAPI spec, http error: %s", writer.String())
	}
}
