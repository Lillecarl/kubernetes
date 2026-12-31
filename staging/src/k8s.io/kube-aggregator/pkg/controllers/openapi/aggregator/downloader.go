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
	"fmt"
	"net/http"
	"strings"
	"sync/atomic"

	"k8s.io/apiserver/pkg/authentication/user"
	"k8s.io/apiserver/pkg/endpoints/request"
	"k8s.io/apiserver/pkg/util/responsewriter"
	"k8s.io/kube-openapi/pkg/aggregator"
	"k8s.io/kube-openapi/pkg/compressed"
	"k8s.io/kube-openapi/pkg/validation/spec"
)

type CacheableDownloader interface {
	UpdateHandler(http.Handler)
	// Get returns the serialized spec, its etag and an error.
	Get() (compressed.Document, string, error)
}

// cacheableDownloader is a downloader that will always return the data
// and the etag.
type cacheableDownloader struct {
	name       string
	downloader *Downloader
	// handler is the http Handler for the apiservice that can be replaced
	handler atomic.Pointer[http.Handler]
	etag    string
	// document is the serialized spec, compressed. A parsed spec takes far
	// more memory, and the specs are merged without parsing them.
	document compressed.Document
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

func (d *cacheableDownloader) Get() (compressed.Document, string, error) {
	document, etag, err := d.get()
	if err != nil {
		return document, etag, fmt.Errorf("failed to download %v: %v", d.name, err)
	}
	return document, etag, err
}

func (d *cacheableDownloader) get() (compressed.Document, string, error) {
	h := *d.handler.Load()
	body, isGzip, etag, status, err := d.downloader.download(h, d.etag, d.local)
	if err != nil {
		return compressed.Document{}, "", err
	}
	switch status {
	case http.StatusNotModified:
		// Nothing has changed, do nothing.
	case http.StatusOK:
		var document compressed.Document
		if isGzip {
			// The buffer of the response can be larger than its content.
			if document, err = compressed.FromGzip(bytes.Clone(body)); err != nil {
				return compressed.Document{}, "", err
			}
		} else {
			if !d.local {
				if body, err = filterJSON(body, d.pathPrefix); err != nil {
					return compressed.Document{}, "", err
				}
			}
			document = compressed.New(body)
		}
		d.document, d.etag = document, etag
	case http.StatusNotFound:
		return compressed.Document{}, "", ErrAPIServiceNotFound
	default:
		return compressed.Document{}, "", fmt.Errorf("invalid status code: %v", status)
	}
	return d.document, d.etag, nil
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
	json, _, newEtag, httpStatus, err := s.download(handler, etag, false)
	if err != nil || httpStatus != http.StatusOK {
		return nil, newEtag, httpStatus, err
	}
	openAPISpec := &spec.Swagger{}
	if err := openAPISpec.UnmarshalJSON(json); err != nil {
		return nil, "", 0, err
	}
	return openAPISpec, newEtag, httpStatus, nil
}

// download is Download without parsing the spec. With acceptGzip, the body can be in gzip: a local
// delegate holds that form already.
func (s *Downloader) download(handler http.Handler, etag string, acceptGzip bool) (body []byte, isGzip bool, newEtag string, httpStatus int, err error) {
	handler = s.handlerWithUser(handler, &user.DefaultInfo{Name: aggregatorUser})
	handler = http.TimeoutHandler(handler, specDownloadTimeout, "request timed out")

	req, err := http.NewRequest("GET", "/openapi/v2", nil)
	if err != nil {
		return nil, false, "", 0, err
	}
	req.Header.Add("Accept", "application/json")
	if acceptGzip {
		req.Header.Add("Accept-Encoding", "gzip")
	}

	// Only pass eTag if it is not generated locally
	if len(etag) > 0 && !strings.HasPrefix(etag, locallyGeneratedEtagPrefix) {
		req.Header.Add("If-None-Match", etag)
	}

	writer := responsewriter.NewInMemoryResponseWriter()
	handler.ServeHTTP(writer, req)

	switch writer.RespCode() {
	case http.StatusNotModified:
		if len(etag) == 0 {
			return nil, false, etag, http.StatusNotModified, fmt.Errorf("http.StatusNotModified is not allowed in absence of etag")
		}
		return nil, false, etag, http.StatusNotModified, nil
	case http.StatusNotFound:
		// Gracefully skip 404, assuming the server won't provide any spec
		return nil, false, "", http.StatusNotFound, nil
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
					return nil, false, etag, http.StatusNotModified, nil
				}
			}
		}
		isGzip = acceptGzip && writer.Header().Get("Content-Encoding") == "gzip"
		return writer.Data(), isGzip, newEtag, http.StatusOK, nil
	default:
		return nil, false, "", 0, fmt.Errorf("failed to retrieve openAPI spec, http error: %s", writer.String())
	}
}
