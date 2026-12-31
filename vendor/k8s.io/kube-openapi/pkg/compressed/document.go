/*
Copyright 2026 The Kubernetes Authors.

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

// Package compressed holds documents that are large, served often and changed
// rarely, in their gzip form.
package compressed

import (
	"bytes"
	"compress/gzip"
	"crypto/sha512"
	"errors"
	"fmt"
	"io"
	"net/http"
	"slices"
	"sync"
	"time"

	"k8s.io/kube-openapi/pkg/internal/third_party/gziphandler"
)

// Document is an immutable document in its gzip form. OpenAPI documents take
// about a tenth of their size that way. The zero value is an absent document.
type Document struct {
	gzip []byte
	size int64
	sum  string
}

// minSize is the size from which a response in gzip is worth it: less than that
// fits into one network packet anyway.
const minSize = 1400

var writers = sync.Pool{New: func() any { return gzip.NewWriter(nil) }}

// New compresses data. It does not keep data.
func New(data []byte) Document {
	var buffer bytes.Buffer
	writer := writers.Get().(*gzip.Writer)
	writer.Reset(&buffer)
	// Writes to a bytes.Buffer do not fail.
	_, _ = writer.Write(data)
	_ = writer.Close()
	// Otherwise the pool holds the buffer.
	writer.Reset(io.Discard)
	writers.Put(writer)
	return Document{
		gzip: slices.Clone(buffer.Bytes()),
		size: int64(len(data)),
		sum:  fmt.Sprintf("%X", sha512.Sum512(data)),
	}
}

// FromGzip returns the document that data is the gzip form of. It reads all of
// it once, to check it and to hash the content. It keeps data.
//
// Use it only for data of a server that is trusted: a small gzip form can have
// a very large content, and Bytes returns all of it.
func FromGzip(data []byte) (Document, error) {
	reader, err := gzip.NewReader(bytes.NewReader(data))
	if err != nil {
		return Document{}, err
	}
	hash := sha512.New()
	size, err := io.Copy(hash, reader)
	if err != nil {
		return Document{}, err
	}
	return Document{gzip: data, size: size, sum: fmt.Sprintf("%X", hash.Sum(nil))}, nil
}

// IsZero reports whether the document is absent. An empty document is not.
func (d Document) IsZero() bool {
	return d.gzip == nil
}

// SHA512 returns the upper case hexadecimal hash of the uncompressed content.
func (d Document) SHA512() string {
	return d.sum
}

// Bytes returns the uncompressed content, in a new slice.
func (d Document) Bytes() ([]byte, error) {
	if d.IsZero() {
		return nil, nil
	}
	reader, err := gzip.NewReader(bytes.NewReader(d.gzip))
	if err != nil {
		return nil, err
	}
	data := make([]byte, d.size)
	if _, err := io.ReadFull(reader, data); err != nil {
		return nil, err
	}
	return data, nil
}

// Serve answers a request for the document, with the gzip form if the client
// accepts it. The caller sets the headers Content-Type and Etag.
// If-None-Match works as in http.ServeContent. Range is ignored.
func (d Document) Serve(w http.ResponseWriter, r *http.Request, lastModified time.Time) {
	w.Header().Add("Vary", "Accept-Encoding")
	if r.Header.Get("Range") != "" {
		// Both forms have the same etag, so a client could join a part of one to
		// a part of the other. And each range would decompress from the start.
		whole := *r
		whole.Header = r.Header.Clone()
		whole.Header.Del("Range")
		r = &whole
	}
	if d.size < minSize || !gziphandler.AcceptsGzip(r) {
		http.ServeContent(w, r, "", lastModified, &reader{document: d})
		return
	}
	w.Header().Set("Content-Encoding", "gzip")
	http.ServeContent(w, r, "", lastModified, bytes.NewReader(d.gzip))
}

// reader reads the uncompressed content without holding all of it. It is for
// http.ServeContent, which seeks to the end for the size, and to the start.
type reader struct {
	document Document
	gzip     *gzip.Reader
}

func (r *reader) Seek(offset int64, whence int) (int64, error) {
	r.gzip = nil
	switch {
	case offset == 0 && whence == io.SeekStart:
		return 0, nil
	case offset == 0 && whence == io.SeekEnd:
		return r.document.size, nil
	}
	return 0, errors.New("only the start and the end are possible")
}

func (r *reader) Read(p []byte) (int, error) {
	// Not before the first Read: many clients have the document already.
	if r.gzip == nil {
		var err error
		if r.gzip, err = gzip.NewReader(bytes.NewReader(r.document.gzip)); err != nil {
			return 0, err
		}
	}
	return r.gzip.Read(p)
}
