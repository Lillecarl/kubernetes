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
	// json is the serialized spec, compressed. A parsed spec takes far more
	// memory, and the specs are merged without parsing them.
	json compressed.Document
	// pathPrefixes limits the spec of a remote apiservice. It is empty for the
	// local delegates.
	pathPrefixes []string
}

// NewCacheableDownloader creates a downloader that also returns the etag, making it useful to use as a cached dependency.
// With pathPrefixes, the spec is limited to the paths with these prefixes and the definitions that they use, and is
// serialized again: a remote server can send any valid JSON. Without them the spec is returned as the handler sends it.
func NewCacheableDownloader(apiServiceName string, downloader *Downloader, handler http.Handler, pathPrefixes ...string) CacheableDownloader {
	c := &cacheableDownloader{
		name:         apiServiceName,
		downloader:   downloader,
		pathPrefixes: pathPrefixes,
	}
	c.handler.Store(&handler)
	return c
}
func (d *cacheableDownloader) UpdateHandler(handler http.Handler) {
	d.handler.Store(&handler)
}

func (d *cacheableDownloader) Get() (compressed.Document, string, error) {
	json, etag, err := d.get()
	if err != nil {
		return json, etag, fmt.Errorf("failed to download %v: %v", d.name, err)
	}
	return json, etag, err
}

func (d *cacheableDownloader) get() (compressed.Document, string, error) {
	h := *d.handler.Load()
	json, etag, status, err := d.downloader.downloadJSON(h, d.etag, len(d.pathPrefixes) == 0)
	if err != nil {
		return compressed.Document{}, "", err
	}
	switch status {
	case http.StatusNotModified:
		// Nothing has changed, do nothing.
	case http.StatusOK:
		if len(d.pathPrefixes) > 0 {
			if json, err = filterJSON(json, d.pathPrefixes); err != nil {
				return compressed.Document{}, "", err
			}
		} else if err := checkRaw(json); err != nil {
			// The caller keeps the last valid spec.
			return compressed.Document{}, "", err
		}
		d.etag = etag
		d.json = json
	case http.StatusNotFound:
		return compressed.Document{}, "", ErrAPIServiceNotFound
	default:
		return compressed.Document{}, "", fmt.Errorf("invalid status code: %v", status)
	}
	return d.json, d.etag, nil
}

// checkRaw returns an error if the document cannot be split for a merge. It does
// not check the members: a local delegate serializes parsed specs.
func checkRaw(document compressed.Document) error {
	json, err := document.Bytes()
	if err != nil {
		return err
	}
	_, err = aggregator.ParseRawSpec(json)
	return err
}

func filterJSON(document compressed.Document, pathPrefixes []string) (compressed.Document, error) {
	openAPISpec, err := parse(document)
	if err != nil {
		return compressed.Document{}, err
	}
	json, err := aggregator.FilterSpecByPathsWithoutSideEffects(openAPISpec, pathPrefixes).MarshalJSON()
	if err != nil {
		return compressed.Document{}, err
	}
	return compressed.New(json), nil
}

func parse(document compressed.Document) (*spec.Swagger, error) {
	json, err := document.Bytes()
	if err != nil {
		return nil, err
	}
	openAPISpec := &spec.Swagger{}
	return openAPISpec, openAPISpec.UnmarshalJSON(json)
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

func etagFor(document compressed.Document) string {
	return locallyGeneratedEtagPrefix + document.SHA512() + "\""
}

// Download downloads openAPI spec from /openapi/v2 endpoint of the given handler.
// httpStatus is only valid if err == nil
func (s *Downloader) Download(handler http.Handler, etag string) (returnSpec *spec.Swagger, newEtag string, httpStatus int, err error) {
	json, newEtag, httpStatus, err := s.downloadJSON(handler, etag, false)
	if err != nil || httpStatus != http.StatusOK {
		return nil, newEtag, httpStatus, err
	}
	openAPISpec, err := parse(json)
	if err != nil {
		return nil, "", 0, err
	}
	return openAPISpec, newEtag, httpStatus, nil
}

// downloadJSON is Download without parsing the spec. With gzip, it asks for the gzip form:
// a local delegate holds it already.
func (s *Downloader) downloadJSON(handler http.Handler, etag string, gzip bool) (json compressed.Document, newEtag string, httpStatus int, err error) {
	handler = s.handlerWithUser(handler, &user.DefaultInfo{Name: aggregatorUser})
	handler = http.TimeoutHandler(handler, specDownloadTimeout, "request timed out")

	req, err := http.NewRequest("GET", "/openapi/v2", nil)
	if err != nil {
		return compressed.Document{}, "", 0, err
	}
	req.Header.Add("Accept", "application/json")
	if gzip {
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
			return compressed.Document{}, etag, http.StatusNotModified, fmt.Errorf("http.StatusNotModified is not allowed in absence of etag")
		}
		return compressed.Document{}, etag, http.StatusNotModified, nil
	case http.StatusNotFound:
		// Gracefully skip 404, assuming the server won't provide any spec
		return compressed.Document{}, "", http.StatusNotFound, nil
	case http.StatusOK:
		// The transport to a remote server can ask for gzip itself, and then
		// gives the content.
		if gzip && writer.Header().Get("Content-Encoding") == "gzip" {
			// The buffer of the writer grows in steps and can be larger than its content.
			if json, err = compressed.FromGzip(bytes.Clone(writer.Data())); err != nil {
				return compressed.Document{}, "", 0, err
			}
		} else {
			json = compressed.New(writer.Data())
		}
		newEtag = writer.Header().Get("Etag")
		if len(newEtag) == 0 {
			newEtag = etagFor(json)
			if len(etag) > 0 && strings.HasPrefix(etag, locallyGeneratedEtagPrefix) {
				// The function call with an etag and server does not report an etag.
				// That means this server does not support etag and the etag that passed
				// to the function generated previously by us. Just compare etags and
				// return StatusNotModified if they are the same.
				if etag == newEtag {
					return compressed.Document{}, etag, http.StatusNotModified, nil
				}
			}
		}
		return json, newEtag, http.StatusOK, nil
	default:
		return compressed.Document{}, "", 0, fmt.Errorf("failed to retrieve openAPI spec, http error: %s", writer.String())
	}
}
