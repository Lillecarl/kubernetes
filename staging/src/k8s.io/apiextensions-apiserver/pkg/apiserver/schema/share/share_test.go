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

package share

import (
	"fmt"
	"math"
	"math/rand"
	"reflect"
	"testing"

	apiextensionsv1 "k8s.io/apiextensions-api/pkg/apis/apiextensions/v1"
	"k8s.io/apiextensions-apiserver/pkg/apis/apiextensions"
	"k8s.io/kube-openapi/pkg/validation/spec"
	"k8s.io/utils/ptr"
)

type props = apiextensionsv1.JSONSchemaProps

func address(m map[string]props) uintptr {
	return reflect.ValueOf(m).Pointer()
}

func pod(image string) props {
	return props{Type: "object", Properties: map[string]props{
		"name": {Type: "string", MaxLength: ptr.To[int64](63)},
		"containers": {Type: "array", Items: &apiextensionsv1.JSONSchemaPropsOrArray{Schema: &props{
			Type:       "object",
			Properties: map[string]props{"image": {Type: "string", Description: image}},
		}}},
	}}
}

func TestEqualSharesWhatIsEqual(t *testing.T) {
	first, second, other := pod("an image"), pod("an image"), pod("another image")
	Equal(&first, &second, &other)

	if address(first.Properties) != address(second.Properties) {
		t.Error("equal properties are not shared")
	}
	if address(first.Properties) == address(other.Properties) {
		t.Error("different properties are shared")
	}
	if first.Properties["name"].MaxLength != other.Properties["name"].MaxLength {
		t.Error("equal pointer targets are not shared")
	}
	for _, test := range []struct {
		got  props
		want props
	}{{first, pod("an image")}, {second, pod("an image")}, {other, pod("another image")}} {
		if !reflect.DeepEqual(test.got, test.want) {
			t.Errorf("expected %v, got %v", test.want, test.got)
		}
	}
}

// Every field takes part in the comparison, also one that the hash ignores.
func TestEqualComparesEveryField(t *testing.T) {
	kind := reflect.TypeFor[apiextensions.JSONSchemaProps]()
	object := apiextensions.JSON(map[string]interface{}{"a": "b"})
	values := []reflect.Value{
		reflect.ValueOf("text"), reflect.ValueOf(true), reflect.ValueOf(ptr.To(true)), reflect.ValueOf(ptr.To("text")),
		reflect.ValueOf(ptr.To[int64](1)), reflect.ValueOf(ptr.To(1.5)), reflect.ValueOf(&object),
		reflect.ValueOf([]string{"a"}), reflect.ValueOf([]apiextensions.JSON{object}),
		reflect.ValueOf([]apiextensions.JSONSchemaProps{{Type: "string"}}),
		reflect.ValueOf(map[string]apiextensions.JSONSchemaProps{"a": {}}),
	}
	for i := range kind.NumField() {
		changed := reflect.New(kind)
		field := changed.Elem().Field(i)
		for _, value := range values {
			if value.CanConvert(field.Type()) && value.Kind() == field.Kind() {
				field.Set(value.Convert(field.Type()))
			}
		}
		if field.IsZero() {
			if field.Kind() != reflect.Pointer && field.Kind() != reflect.Map && field.Kind() != reflect.Slice {
				t.Errorf("no value for field %s", kind.Field(i).Name)
				continue
			}
			switch field.Kind() {
			case reflect.Pointer:
				field.Set(reflect.New(field.Type().Elem()))
			case reflect.Map:
				field.Set(reflect.MakeMap(field.Type()))
			case reflect.Slice:
				field.Set(reflect.MakeSlice(field.Type(), 0, 0))
			}
		}
		empty := &apiextensions.JSONSchemaProps{Not: &apiextensions.JSONSchemaProps{}}
		filled := &apiextensions.JSONSchemaProps{Not: changed.Interface().(*apiextensions.JSONSchemaProps)}
		want := filled.DeepCopy()
		Equal(empty, filled)
		if empty.Not == filled.Not {
			t.Errorf("a difference in %s is lost", kind.Field(i).Name)
		}
		if !reflect.DeepEqual(filled, want) {
			t.Errorf("%s: expected %v, got %v", kind.Field(i).Name, want, filled)
		}
	}
}

// The target of a reference is in fields that reflection cannot set.
func TestEqualComparesReferences(t *testing.T) {
	schema := &spec.Schema{SchemaProps: spec.SchemaProps{Properties: map[string]spec.Schema{
		"a": {SchemaProps: spec.SchemaProps{Not: spec.RefSchema("#/definitions/a")}},
		"b": {SchemaProps: spec.SchemaProps{Not: spec.RefSchema("#/definitions/b")}},
		"c": {SchemaProps: spec.SchemaProps{Not: spec.RefSchema("#/definitions/b")}},
	}}}
	Equal(schema)
	if schema.Properties["b"].Not != schema.Properties["c"].Not {
		t.Error("equal references are not shared")
	}
	for name, want := range map[string]string{"a": "#/definitions/a", "b": "#/definitions/b"} {
		if got := schema.Properties[name].Not.Ref.String(); got != want {
			t.Errorf("%s: expected %s, got %s", name, want, got)
		}
	}
}

func random(r *rand.Rand, depth int) props {
	p := props{Type: "object", Description: fmt.Sprint("text ", r.Intn(3)), Nullable: r.Intn(4) == 0}
	if depth == 0 {
		return p
	}
	p.Properties = map[string]props{}
	for i := range r.Intn(4) {
		p.Properties[fmt.Sprint("field", i)] = random(r, depth-1)
	}
	switch r.Intn(4) {
	case 0:
		p.Items = &apiextensionsv1.JSONSchemaPropsOrArray{Schema: ptr.To(random(r, depth-1))}
	case 1:
		p.AnyOf = []props{random(r, depth-1), random(r, depth-1)}
	case 2:
		p.Default = &apiextensionsv1.JSON{Raw: []byte(fmt.Sprint(r.Intn(3)))}
	}
	return p
}

func TestEqualKeepsTheContent(t *testing.T) {
	r := rand.New(rand.NewSource(1))
	for range 200 {
		schema := random(r, 5)
		want := schema.DeepCopy()
		Equal(&schema)
		if !reflect.DeepEqual(&schema, want) {
			t.Fatalf("expected %v, got %v", want, schema)
		}
	}
}

// Each comparison with a value that is not equal costs time, so many different values need different hashes.
func TestEqualHashesLiterals(t *testing.T) {
	const count = 100
	literals := map[string]func(i int) interface{}{
		"string":  func(i int) interface{} { return fmt.Sprint(i) },
		"integer": func(i int) interface{} { return int64(i + 1) },
		"number":  func(i int) interface{} { return float64(i) + 0.5 },
		"array":   func(i int) interface{} { return []interface{}{int64(0), true, int64(i)} },
		"object":  func(i int) interface{} { return map[string]interface{}{"a": nil, "b": int64(i)} },
	}
	for name, literal := range literals {
		t.Run(name, func(t *testing.T) {
			s := newSharer()
			for i := range count {
				value := apiextensions.JSON(literal(i))
				schema := &apiextensions.JSONSchemaProps{Default: &value}
				s.visit(reflect.ValueOf(schema).Elem())
			}
			if len(s.values) != count {
				t.Errorf("expected %d hashes, got %d", count, len(s.values))
			}
		})
	}
}

// Defaults that differ only in the type of a value, or in nil and empty.
func TestEqualHashesTypes(t *testing.T) {
	bits := int64(math.Float64bits(0.5))
	literals := []interface{}{
		"", "a", false, true, int64(0), int64(1), int64(2), float64(1), 0.5, bits,
		[]interface{}{}, []interface{}{nil}, map[string]interface{}{}, map[string]interface{}{"a": nil},
	}
	s, seen := newSharer(), map[uint64]interface{}{}
	seen[s.literal(nil)] = nil
	for _, literal := range literals {
		hash := s.literal(literal)
		if other, ok := seen[hash]; ok {
			t.Errorf("%T %v and %T %v have the same hash", literal, literal, other, other)
		}
		seen[hash] = literal
	}

	missing, empty := apiextensions.JSONSchemaProps{Type: "string"}, apiextensions.JSONSchemaProps{Type: "string", Enum: []apiextensions.JSON{}}
	if s.visit(reflect.ValueOf(&missing).Elem()) == s.visit(reflect.ValueOf(&empty).Elem()) {
		t.Error("nil and an empty list have the same hash")
	}
}

func BenchmarkEqualDefaults(b *testing.B) {
	for _, count := range []int{100, 1000} {
		b.Run(fmt.Sprint(count), func(b *testing.B) {
			schema := &apiextensions.JSONSchemaProps{Properties: map[string]apiextensions.JSONSchemaProps{}}
			for i := range count {
				items := make([]interface{}, 128)
				for j := range items {
					items[j] = int64(0)
				}
				items[127] = int64(i)
				value := apiextensions.JSON(items)
				schema.Properties[fmt.Sprint("field", i)] = apiextensions.JSONSchemaProps{Type: "array", Default: &value}
			}
			for range b.N {
				b.StopTimer()
				copied := schema.DeepCopy()
				b.StartTimer()
				Equal(copied)
			}
		})
	}
}

func BenchmarkEqual(b *testing.B) {
	r := rand.New(rand.NewSource(1))
	schema := random(r, 9)
	b.ReportAllocs()
	for range b.N {
		b.StopTimer()
		copied := schema.DeepCopy()
		b.StartTimer()
		Equal(copied)
	}
}
