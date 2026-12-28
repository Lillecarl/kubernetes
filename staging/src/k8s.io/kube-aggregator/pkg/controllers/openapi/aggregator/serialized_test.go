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
	"fmt"
	"net/http"
	"net/http/httptest"
	"regexp"
	"runtime"
	"testing"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	v1 "k8s.io/kube-aggregator/pkg/apis/apiregistration/v1"
	"k8s.io/kube-openapi/pkg/aggregator"
	"k8s.io/kube-openapi/pkg/validation/spec"
)

// jsonHandler serves content and its etag, which can be replaced.
type jsonHandler struct {
	json []byte
	etag string
}

func (h *jsonHandler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Etag", h.etag)
	if r.Header.Get("If-None-Match") == h.etag {
		w.WriteHeader(http.StatusNotModified)
		return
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
	apiService := &v1.APIService{
		ObjectMeta: metav1.ObjectMeta{Name: "v1.remote"},
		Spec:       v1.APIServiceSpec{Group: "remote", Version: "v1", Service: &v1.ServiceReference{Name: "remote"}},
	}
	if err := s.AddUpdateAPIService(apiService, remote); err != nil {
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
	buildAndRegisterSpecAggregator([]http.Handler{static, crds}, mux)
	valid := getJSON(t, mux)

	crds.json, crds.etag = crds.json[:len(crds.json)/2], `"invalid"`
	for range 2 {
		if got := getJSON(t, mux); !bytes.Equal(got, valid) {
			t.Errorf("expected the last valid spec\ngot %s", got)
		}
	}

	crds.json, crds.etag = kindsJSON(t, "crds", 5, "Meta"), `"valid again"`
	if got := getJSON(t, mux); !bytes.Contains(got, []byte("crds.Kind4")) {
		t.Errorf("the new valid spec is not served\ngot %s", got)
	}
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
