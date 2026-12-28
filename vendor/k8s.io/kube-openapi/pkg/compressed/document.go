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

var writers = sync.Pool{New: func() any { return gzip.NewWriter(nil) }}

// New compresses data. It does not keep data.
func New(data []byte) Document {
	var buffer bytes.Buffer
	writer := writers.Get().(*gzip.Writer)
	defer writers.Put(writer)
	writer.Reset(&buffer)
	// Writes to a bytes.Buffer do not fail.
	_, _ = writer.Write(data)
	_ = writer.Close()
	return Document{
		gzip: slices.Clone(buffer.Bytes()),
		size: int64(len(data)),
		sum:  fmt.Sprintf("%X", sha512.Sum512(data)),
	}
}

// FromGzip returns the document that data is the gzip form of. It reads all of
// it once, to check it and to hash the content. It keeps data.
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
// If-None-Match and Range work as in http.ServeContent.
func (d Document) Serve(w http.ResponseWriter, r *http.Request, lastModified time.Time) {
	w.Header().Add("Vary", "Accept-Encoding")
	// The etag names the uncompressed content, so a range has to be one of that.
	if d.size < gziphandler.DefaultMinSize || r.Header.Get("Range") != "" || !gziphandler.AcceptsGzip(r) {
		http.ServeContent(w, r, "", lastModified, &reader{document: d})
		return
	}
	w.Header().Set("Content-Encoding", "gzip")
	http.ServeContent(w, r, "", lastModified, bytes.NewReader(d.gzip))
}

// reader reads the uncompressed content without holding all of it.
type reader struct {
	document Document
	// offset is where the next Read starts, position is where gzip is.
	offset, position int64
	gzip             *gzip.Reader
}

func (r *reader) Seek(offset int64, whence int) (int64, error) {
	switch whence {
	case io.SeekCurrent:
		offset += r.offset
	case io.SeekEnd:
		offset += r.document.size
	}
	if offset < 0 {
		return 0, errors.New("negative position")
	}
	r.offset = offset
	return offset, nil
}

func (r *reader) Read(p []byte) (int, error) {
	if r.offset >= r.document.size {
		return 0, io.EOF
	}
	if r.gzip == nil || r.offset < r.position {
		reader, err := gzip.NewReader(bytes.NewReader(r.document.gzip))
		if err != nil {
			return 0, err
		}
		r.gzip, r.position = reader, 0
	}
	if r.offset > r.position {
		skipped, err := io.CopyN(io.Discard, r.gzip, r.offset-r.position)
		r.position += skipped
		if err != nil {
			return 0, err
		}
	}
	n, err := r.gzip.Read(p)
	r.position += int64(n)
	r.offset = r.position
	return n, err
}
