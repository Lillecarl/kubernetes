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

package aggregator

import (
	"bytes"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"regexp"
	"runtime"
	"testing"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	v1 "k8s.io/kube-aggregator/pkg/apis/apiregistration/v1"
	"k8s.io/kube-openapi/pkg/aggregator"
	"k8s.io/kube-openapi/pkg/cached"
	"k8s.io/kube-openapi/pkg/validation/spec"
)

// jsonHandler serves content and its etag, which can be replaced.
type jsonHandler struct {
	json []byte
	etag string
}

func (h *jsonHandler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if h.etag != "" {
		w.Header().Set("Etag", h.etag)
		if r.Header.Get("If-None-Match") == h.etag {
			w.WriteHeader(http.StatusNotModified)
			return
		}
	}
	w.Write(h.json)
}

// kindsJSON returns the spec of a server with a number of kinds in a group. The
// servers share a meta type, and the path /version/.
func kindsJSON(tb testing.TB, group string, kinds int, meta string) []byte {
	tb.Helper()
	b := &bytes.Buffer{}
	fmt.Fprintf(b, `{"swagger":"2.0","info":{"title":%q},"paths":{"/version/":{"get":{"description":%q,"responses":{"200":{"description":"OK","schema":{"$ref":"#/definitions/Version%s"}}}}}`, group, group, group)
	for i := range kinds {
		fmt.Fprintf(b, `,"/apis/%s/v1/kind%d":{"get":{"responses":{"200":{"description":"OK","schema":{"$ref":"#/definitions/%s.Kind%d"}}},"x-kubernetes-group-version-kind":{"version":"v1","kind":"Kind%d","group":%q}}}`, group, i, group, i, i, group)
	}
	fmt.Fprintf(b, `},"definitions":{"Meta":{"description":%q,"x-kubernetes-group-version-kind":[{"group":%q,"kind":"Meta","version":"v1"}]},"Version%s":{"type":"object"}`, meta, group, group)
	for i := range kinds {
		fmt.Fprintf(b, `,"%s.Kind%d":{"properties":{"metadata":{"$ref":"#/definitions/Meta"}`, group, i)
		for f := range 20 {
			fmt.Fprintf(b, `,"field%d":{"type":"string","description":"Field %d of kind %d is < 64 characters."}`, f, f, i)
		}
		b.WriteString(`}}`)
	}
	b.WriteString(`}}`)
	return normalizeJSON(tb, b.Bytes())
}

func parseJSON(tb testing.TB, json []byte) *spec.Swagger {
	tb.Helper()
	s := &spec.Swagger{}
	if err := s.UnmarshalJSON(json); err != nil {
		tb.Fatal(err)
	}
	return s
}

func normalizeJSON(tb testing.TB, json []byte) []byte {
	tb.Helper()
	json, err := parseJSON(tb, json).MarshalJSON()
	if err != nil {
		tb.Fatal(err)
	}
	return json
}

func getJSON(tb testing.TB, mux *http.ServeMux) []byte {
	tb.Helper()
	w := httptest.NewRecorder()
	mux.ServeHTTP(w, httptest.NewRequest("GET", "/openapi/v2", nil))
	if w.Code != http.StatusOK {
		tb.Fatalf("unexpected status %d", w.Code)
	}
	return w.Body.Bytes()
}

func TestServedSpecEqualsParsedMerge(t *testing.T) {
	static := &jsonHandler{kindsJSON(t, "static", 3, "Meta of all servers"), `"static"`}
	crds := &jsonHandler{kindsJSON(t, "crds", 3, "Meta of all servers"), `"crds"`}
	remote := &jsonHandler{kindsJSON(t, "remote", 2, "An older meta"), `"remote"`}

	mux := http.NewServeMux()
	s := buildAndRegisterSpecAggregator([]http.Handler{static, crds}, mux)
	if err := s.AddUpdateAPIService(newAPIService("remote", "v1"), remote); err != nil {
		t.Fatal(err)
	}

	check := func(t *testing.T) {
		t.Helper()
		if err := s.UpdateAPIServiceSpec("v1.remote"); err != nil {
			t.Fatal(err)
		}
		expected := parseJSON(t, []byte(`{"paths":{"/apis/apiregistration.k8s.io/v1/":{}}}`))
		for _, source := range []*spec.Swagger{
			parseJSON(t, static.json),
			parseJSON(t, crds.json),
			aggregator.FilterSpecByPathsWithoutSideEffects(parseJSON(t, remote.json), []string{"/apis/remote/v1/"}),
		} {
			if err := aggregator.MergeSpecsIgnorePathConflictRenamingDefinitionsAndParameters(expected, source); err != nil {
				t.Fatal(err)
			}
		}
		want, err := expected.MarshalJSON()
		if err != nil {
			t.Fatal(err)
		}
		if !bytes.Contains(want, []byte("Meta_v2")) || bytes.Contains(want, []byte("Versioncrds")) {
			t.Fatal("the specs do not cover a renamed and a dropped definition")
		}
		if got := getJSON(t, mux); !bytes.Equal(got, want) {
			t.Errorf("expected %s\ngot %s", want, got)
		}
	}
	t.Run("initial", check)

	crds.json, crds.etag = kindsJSON(t, "crds", 5, "Meta of all servers"), `"crds changed"`
	t.Run("changed local spec", check)

	// A remote server can send its members in any order and with whitespace.
	for pattern, replacement := range map[string]string{
		`("description":"Field[^"]*"),("type":"string")`: `$2 , $1`,
		`"\$ref":"#/`: `"$$ref" : "#\/`,
	} {
		changed := regexp.MustCompile(pattern).ReplaceAll(remote.json, []byte(replacement))
		if bytes.Equal(changed, remote.json) {
			t.Fatalf("%s is not in the spec", pattern)
		}
		remote.json = changed
	}
	remote.etag = `"remote changed"`
	t.Run("remote spec in another form", check)
}

func TestInvalidLocalSpecKeepsLastValid(t *testing.T) {
	static := &jsonHandler{kindsJSON(t, "static", 3, "Meta"), `"static"`}
	crds := &jsonHandler{kindsJSON(t, "crds", 3, "Meta"), `"valid"`}
	mux := http.NewServeMux()
	s := buildAndRegisterSpecAggregator([]http.Handler{static, crds}, mux)
	valid := getJSON(t, mux)

	kinds := 3
	for name, invalid := range map[string][]byte{
		"malformed": crds.json[:len(crds.json)/2],
		"empty":     {},
		"array":     []byte(`[]`),
	} {
		crds.json, crds.etag = invalid, `"`+name+`"`
		for range 2 {
			if got := getJSON(t, mux); !bytes.Equal(got, valid) {
				t.Errorf("%s: expected the last valid spec\ngot %s", name, got)
			}
		}

		// The other servers still publish their changes.
		kinds++
		static.json, static.etag = kindsJSON(t, "static", kinds, "Meta"), fmt.Sprintf(`"static %d"`, kinds)
		valid = getJSON(t, mux)
		expectPath(t, parseJSON(t, valid), fmt.Sprintf("/apis/static/v1/kind%d", kinds-1))
		expectPath(t, parseJSON(t, valid), "/apis/crds/v1/kind2")

		// A new API service replaces the merge function.
		if err := s.AddUpdateAPIService(newAPIService(name, "v1"), http.NotFoundHandler()); err != nil {
			t.Fatal(err)
		}
		if got := getJSON(t, mux); !bytes.Equal(got, valid) {
			t.Errorf("%s: expected the last valid spec after a new API service\ngot %s", name, got)
		}
	}

	crds.json, crds.etag = kindsJSON(t, "crds", 5, "Meta"), `"valid again"`
	if got := getJSON(t, mux); !bytes.Contains(got, []byte("crds.Kind4")) {
		t.Errorf("the new valid spec is not served\ngot %s", got)
	}
	crds.json, crds.etag = []byte(`{`), `"invalid again"`
	if got := getJSON(t, mux); !bytes.Contains(got, []byte("crds.Kind4")) {
		t.Errorf("expected the last valid spec, not the first\ngot %s", got)
	}
}

// The etag of the merged spec belongs to the last valid spec, not to the invalid one.
func TestLastValidSpecChangesDuringFailedMerge(t *testing.T) {
	static := &jsonHandler{kindsJSON(t, "static", 1, "Meta"), `"static"`}
	crds := &jsonHandler{kindsJSON(t, "crds", 1, "Meta"), `"crds 1"`}
	mux := http.NewServeMux()
	buildAndRegisterSpecAggregator([]http.Handler{crds, static}, mux)
	getJSON(t, mux)
	validStatic, invalid := *static, jsonHandler{[]byte(`{`), `"invalid"`}

	*crds = invalid
	getJSON(t, mux)

	*crds = jsonHandler{kindsJSON(t, "crds", 2, "Meta"), `"crds 2"`}
	*static = jsonHandler{[]byte(`{"paths":{"/b":{}},"definitions":{"Meta":[]}}`), `"conflict"`}
	expectNoPath(t, parseJSON(t, getJSON(t, mux)), "/apis/crds/v1/kind1")

	*crds, *static = invalid, validStatic
	expectPath(t, parseJSON(t, getJSON(t, mux)), "/apis/crds/v1/kind1")
}

func TestInvalidFirstLocalSpecIsLeftOut(t *testing.T) {
	for _, invalid := range []string{"", "{", "[]"} {
		static := &jsonHandler{kindsJSON(t, "static", 1, "Meta"), `"static"`}
		crds := &jsonHandler{[]byte(invalid), `"invalid"`}
		mux := http.NewServeMux()
		buildAndRegisterSpecAggregator([]http.Handler{static, crds}, mux)
		expectPath(t, parseJSON(t, getJSON(t, mux)), "/apis/static/v1/kind0")

		crds.json, crds.etag = kindsJSON(t, "crds", 1, "Meta"), `"valid"`
		expectPath(t, parseJSON(t, getJSON(t, mux)), "/apis/crds/v1/kind0")
	}
}

func newAPIService(group, version string) *v1.APIService {
	return &v1.APIService{
		ObjectMeta: metav1.ObjectMeta{Name: version + "." + group},
		Spec:       v1.APIServiceSpec{Group: group, Version: version, Service: &v1.ServiceReference{Name: group}},
	}
}

func TestFailedServiceDoesNotRepeatMerge(t *testing.T) {
	static := &jsonHandler{kindsJSON(t, "static", 3, "Meta"), `"static"`}
	s := buildAndRegisterSpecAggregator([]http.Handler{static}, http.NewServeMux())
	if err := s.AddUpdateAPIService(newAPIService("remote", "v1"), http.NotFoundHandler()); err != nil {
		t.Fatal(err)
	}
	if err := s.UpdateAPIServiceSpec("v1.remote"); err == nil {
		t.Fatal("expected an error")
	}
	merged := s.buildMergeSpecLocked()
	first, _, err := merged.Get()
	if err != nil {
		t.Fatal(err)
	}
	second, _, err := merged.Get()
	if err != nil {
		t.Fatal(err)
	}
	if &first[0] != &second[0] {
		t.Error("the specs were merged again without a change")
	}
}

func TestServicesOfOneServerWithOneEtag(t *testing.T) {
	json := parseJSON(t, kindsJSON(t, "g", 1, "Meta"))
	json.Paths.Paths["/apis/g/v2/kind0"] = json.Paths.Paths["/apis/g/v1/kind0"]
	data, err := json.MarshalJSON()
	if err != nil {
		t.Fatal(err)
	}
	server := &jsonHandler{data, `"one"`}
	mux := http.NewServeMux()
	s := buildAndRegisterSpecAggregator(nil, mux)
	add := func(version string) {
		t.Helper()
		if err := s.AddUpdateAPIService(newAPIService("g", version), server); err != nil {
			t.Fatal(err)
		}
		if err := s.UpdateAPIServiceSpec(version + ".g"); err != nil {
			t.Fatal(err)
		}
	}
	add("v1")
	expectPath(t, parseJSON(t, getJSON(t, mux)), "/apis/g/v1/kind0")
	s.RemoveAPIService("v1.g")
	add("v2")
	got := parseJSON(t, getJSON(t, mux))
	expectPath(t, got, "/apis/g/v2/kind0")
	expectNoPath(t, got, "/apis/g/v1/kind0")
}

func TestNoSpecIsAnError(t *testing.T) {
	failed := cached.Func(func() (*spec.Swagger, string, error) { return nil, "", errors.New("failed") })
	downloader := NewDownloader()
	s := buildAndRegisterSpecAggregatorForLocalServices(&downloader, failed, nil, http.NewServeMux())
	if _, _, err := s.buildMergeSpecLocked().Get(); err == nil {
		t.Error("expected an error")
	}
}

func TestDownloadOfRemoteSpec(t *testing.T) {
	downloader := NewDownloader()
	server := &jsonHandler{kindsJSON(t, "g", 1, "Meta"), ""}
	d := NewCacheableDownloader("v1.g", &downloader, server, "/apis/g/v1/")

	first, etag, err := d.Get()
	if err != nil {
		t.Fatal(err)
	}
	if second, secondEtag, err := d.Get(); err != nil || secondEtag != etag || &first[0] != &second[0] {
		t.Errorf("the spec of a server without etags was parsed again: %v", err)
	}

	server.json, server.etag = []byte(`{"paths":[]}`), `"invalid"`
	for range 2 {
		if _, _, err := d.Get(); err == nil {
			t.Error("expected an error for an invalid spec")
		}
	}
}

func TestSameEtagKeepsBytes(t *testing.T) {
	data := kindsJSON(t, "g", 1, "Meta")
	server := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Etag", `"one"`)
		w.Write(data)
	})
	downloader := NewDownloader()
	for name, d := range map[string]CacheableDownloader{
		"local":  newLocalDownloader("local", &downloader, server),
		"remote": NewCacheableDownloader("v1.g", &downloader, server, "/apis/g/v1/"),
	} {
		first, _, err := d.Get()
		if err != nil {
			t.Fatal(err)
		}
		second, _, err := d.Get()
		if err != nil {
			t.Fatal(err)
		}
		if &first[0] != &second[0] {
			t.Errorf("%s: a second copy of the same spec", name)
		}
	}
}

func TestLargeIntegersOfLocalSpec(t *testing.T) {
	const enum = `"enum":[9007199254740993,9007199254740992]`
	local := &jsonHandler{[]byte(`{"swagger":"2.0","paths":{"/a":{}},"definitions":{"A":{"type":"integer",` + enum + `}}}`), `"one"`}
	mux := http.NewServeMux()
	buildAndRegisterSpecAggregator([]http.Handler{local}, mux)
	if got := getJSON(t, mux); !bytes.Contains(got, []byte(enum)) {
		t.Errorf("the integers changed: %s", got)
	}
}

func TestFailedDownloadKeepsLastSpec(t *testing.T) {
	mux := http.NewServeMux()
	s := buildAndRegisterSpecAggregator(nil, mux)
	server := &jsonHandler{kindsJSON(t, "g", 1, "Meta"), `"valid"`}
	if err := s.AddUpdateAPIService(newAPIService("g", "v1"), server); err != nil {
		t.Fatal(err)
	}
	if err := s.UpdateAPIServiceSpec("v1.g"); err != nil {
		t.Fatal(err)
	}
	// Nobody requests the merged spec here.
	server.json, server.etag = []byte(`{`), `"invalid"`
	if err := s.UpdateAPIServiceSpec("v1.g"); err == nil {
		t.Fatal("expected an error")
	}
	expectPath(t, parseJSON(t, getJSON(t, mux)), "/apis/g/v1/kind0")
}

// BenchmarkLocalSpecChange measures a request after the spec of one of two
// local delegates changed, and the memory that is in use afterwards.
func BenchmarkLocalSpecChange(b *testing.B) {
	static := &jsonHandler{kindsJSON(b, "static", 500, "Meta"), `"static"`}
	crds := &jsonHandler{kindsJSON(b, "crds", 2000, "Meta"), `"0"`}

	inUse := func() float64 {
		runtime.GC()
		runtime.GC()
		m := runtime.MemStats{}
		runtime.ReadMemStats(&m)
		return float64(m.HeapAlloc) / (1 << 20)
	}
	before := inUse()
	mux := http.NewServeMux()
	s := buildAndRegisterSpecAggregator([]http.Handler{static, crds}, mux)
	size := len(getJSON(b, mux))

	b.ReportAllocs()
	i := 0
	for b.Loop() {
		i++
		crds.etag = fmt.Sprintf(`"%d"`, i)
		getJSON(b, mux)
	}
	b.ReportMetric(inUse()-before, "MB-in-use")
	b.ReportMetric(float64(size)/(1<<20), "MB-spec")
	runtime.KeepAlive(s)
}
