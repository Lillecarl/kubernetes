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
	"fmt"
	"math/rand"
	"strings"
	"testing"

	"github.com/google/go-cmp/cmp"

	schemaobjectmeta "k8s.io/apiextensions-apiserver/pkg/apiserver/schema/objectmeta"
	"k8s.io/apimachinery/pkg/api/apitesting/fuzzer"
	metafuzzer "k8s.io/apimachinery/pkg/apis/meta/fuzzer"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/serializer"
	utiljson "k8s.io/apimachinery/pkg/util/json"
)

type roundTripResult struct {
	Object  map[string]interface{}
	Unknown []string
	Error   string
}

func roundTrip(obj map[string]interface{}, detach bool, opts schemaobjectmeta.ObjectMetaOptions) roundTripResult {
	source, fields := obj, []map[string]interface{}(nil)
	if detach {
		source, fields = detachFieldsV1(obj)
	}
	meta, _, unknown, err := schemaobjectmeta.GetObjectMetaWithOptions(source, opts)
	if err != nil {
		return roundTripResult{Error: err.Error()}
	}
	result := map[string]interface{}{}
	if err := schemaobjectmeta.SetObjectMeta(result, meta); err != nil {
		return roundTripResult{Error: err.Error()}
	}
	if detach {
		attachFieldsV1(result, fields)
	}
	return roundTripResult{Object: result, Unknown: unknown}
}

func checkDetached(t *testing.T, obj map[string]interface{}) {
	t.Helper()
	before := runtime.DeepCopyJSON(obj)
	for _, opts := range []schemaobjectmeta.ObjectMetaOptions{{}, {DropMalformedFields: true}, {ReturnUnknownFieldPaths: true}, {DropMalformedFields: true, ReturnUnknownFieldPaths: true}} {
		want, got := roundTrip(obj, false, opts), roundTrip(obj, true, opts)
		if diff := cmp.Diff(want, got); diff != "" {
			t.Errorf("%+v: unexpected difference to the round trip of all fields:\n%s", opts, diff)
		}
		if diff := cmp.Diff(before, obj); diff != "" {
			t.Errorf("%+v: the object changed:\n%s", opts, diff)
		}
	}
}

func TestDetachFieldsV1(t *testing.T) {
	const set = `{"f:metadata":{"f:labels":{".":{},"f:a<b":{}}},"f:spec":{"k:{\"name\":\"x\"}":{"v:1":{}}}}`
	for name, metadata := range map[string]string{
		"no managed fields":     `{"name":"a"}`,
		"empty managed fields":  `{"managedFields":[]}`,
		"null managed fields":   `{"managedFields":null}`,
		"wrong managed fields":  `{"managedFields":"a"}`,
		"no metadata object":    `"a"`,
		"set":                   `{"name":"a","managedFields":[{"manager":"m","operation":"Update","apiVersion":"v1","fieldsType":"FieldsV1","time":"2026-01-01T00:00:00Z","fieldsV1":` + set + `}]}`,
		"empty set":             `{"managedFields":[{"manager":"m","fieldsV1":{}}]}`,
		"null set":              `{"managedFields":[{"manager":"m","fieldsV1":null}]}`,
		"no set":                `{"managedFields":[{"manager":"m"},{"manager":"n","fieldsV1":` + set + `}]}`,
		"text for a set":        `{"managedFields":[{"manager":"m","fieldsV1":"a"}]}`,
		"values in a set":       `{"managedFields":[{"manager":"m","fieldsV1":{"a":1.0,"b":[1,null,"x"],"c":{"d":null}}}]}`,
		"wrong entry":           `{"managedFields":["a",{"manager":"n","fieldsV1":` + set + `}]}`,
		"null entry":            `{"managedFields":[null,{"manager":"n","fieldsV1":` + set + `}]}`,
		"malformed entry":       `{"name":"a","managedFields":[{"manager":1,"fieldsV1":` + set + `}]}`,
		"unknown field":         `{"managedFields":[{"manager":"m","other":1,"fieldsV1":` + set + `}]}`,
		"malformed other field": `{"name":1,"managedFields":[{"manager":"m","fieldsV1":` + set + `}]}`,
	} {
		t.Run(name, func(t *testing.T) {
			obj := map[string]interface{}{}
			if err := utiljson.Unmarshal([]byte(`{"metadata":`+metadata+`}`), &obj); err != nil {
				t.Fatal(err)
			}
			checkDetached(t, obj)
		})
	}
	t.Run("nil map in a set", func(t *testing.T) {
		checkDetached(t, map[string]interface{}{"metadata": map[string]interface{}{"managedFields": []interface{}{
			map[string]interface{}{"fieldsV1": map[string]interface{}{"f:spec": map[string]interface{}(nil)}},
		}}})
	})
	t.Run("invalid text", func(t *testing.T) {
		checkDetached(t, map[string]interface{}{"metadata": map[string]interface{}{"managedFields": []interface{}{
			map[string]interface{}{"fieldsV1": map[string]interface{}{"f:\xff": map[string]interface{}{}}},
		}}})
	})
}

// randomSet returns what a field manager writes, and now and then a value that is no map.
func randomSet(r *rand.Rand, depth int) map[string]interface{} {
	set := map[string]interface{}{}
	for range r.Intn(4) {
		name := fmt.Sprintf("f:%d", r.Intn(100))
		switch {
		case r.Intn(40) == 0:
			set[name] = []interface{}{nil, "a", int64(1), 1.5, true, []interface{}{}}[r.Intn(6)]
		case depth > 0:
			set[name] = randomSet(r, depth-1)
		default:
			set[name] = map[string]interface{}{}
		}
	}
	return set
}

func TestDetachFieldsV1Fuzz(t *testing.T) {
	seed := rand.Int63()
	t.Logf("seed %d", seed)
	r := rand.New(rand.NewSource(seed))
	detached, kept := 0, 0
	f := fuzzer.FuzzerFor(metafuzzer.Funcs, r, serializer.NewCodecFactory(runtime.NewScheme()))
	for range 1000 {
		meta, obj := &metav1.ObjectMeta{}, map[string]interface{}{}
		f.Fill(meta)
		if err := schemaobjectmeta.SetObjectMeta(obj, meta); err != nil {
			t.Fatal(err)
		}
		// The fuzzer leaves fieldsV1 empty.
		entries, _ := obj["metadata"].(map[string]interface{})["managedFields"].([]interface{})
		for _, entry := range entries {
			entry.(map[string]interface{})["fieldsV1"] = randomSet(r, 3)
		}
		checkDetached(t, obj)
		_, fields := detachFieldsV1(obj)
		for _, set := range fields {
			if set != nil {
				detached++
			} else {
				kept++
			}
		}
	}
	if detached == 0 || kept == 0 {
		t.Errorf("expected both kinds of fieldsV1, got %d detached and %d kept", detached, kept)
	}
}

func managed(count int) map[string]interface{} {
	fields := make([]string, count)
	for i := range fields {
		fields[i] = fmt.Sprintf(`"f:field%d":{}`, i)
	}
	obj := map[string]interface{}{}
	text := `{"metadata":{"name":"a","managedFields":[{"manager":"m","operation":"Update","fieldsV1":{"f:spec":{` + strings.Join(fields, ",") + `}}}]}}`
	if err := utiljson.Unmarshal([]byte(text), &obj); err != nil {
		panic(err)
	}
	return obj
}

func BenchmarkRoundTrip(b *testing.B) {
	obj := managed(200)
	for name, detach := range map[string]bool{"all": false, "detached": true} {
		b.Run(name, func(b *testing.B) {
			b.ReportAllocs()
			for range b.N {
				roundTrip(obj, detach, schemaobjectmeta.ObjectMetaOptions{})
			}
		})
	}
}
