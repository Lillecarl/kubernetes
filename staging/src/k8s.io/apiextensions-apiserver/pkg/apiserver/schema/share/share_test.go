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

package share

import (
	"fmt"
	"math"
	"math/rand"
	"reflect"
	"testing"

	apiextensionsv1 "k8s.io/apiextensions-api/pkg/apis/apiextensions/v1"
	"k8s.io/apiextensions-apiserver/pkg/apis/apiextensions"
	structuralschema "k8s.io/apiextensions-apiserver/pkg/apiserver/schema"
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

// fill sets v to a value that is not zero.
func fill(t *testing.T, v reflect.Value) {
	switch v.Kind() {
	case reflect.String:
		v.SetString("text")
	case reflect.Bool:
		v.SetBool(true)
	case reflect.Int64, reflect.Int:
		v.SetInt(1)
	case reflect.Float64:
		v.SetFloat(1.5)
	case reflect.Uint8:
		v.SetUint(1)
	case reflect.Interface:
		v.Set(reflect.ValueOf(map[string]interface{}{"a": "b"}))
	case reflect.Pointer:
		v.Set(reflect.New(v.Type().Elem()))
	case reflect.Slice:
		v.Set(reflect.MakeSlice(v.Type(), 1, 1))
	case reflect.Map:
		v.Set(reflect.MakeMap(v.Type()))
		v.SetMapIndex(reflect.New(v.Type().Key()).Elem(), reflect.New(v.Type().Elem()).Elem())
	case reflect.Struct:
		for i := range v.NumField() {
			if v.Field(i).CanSet() {
				fill(t, v.Field(i))
			}
		}
	default:
		t.Fatalf("no value for a %v", v.Type())
	}
}

// A difference in any field of a schema is kept.
func TestEqualComparesEveryField(t *testing.T) {
	for _, schema := range []reflect.Type{
		reflect.TypeFor[apiextensions.JSONSchemaProps](), reflect.TypeFor[apiextensionsv1.JSONSchemaProps](),
		reflect.TypeFor[structuralschema.Structural](), reflect.TypeFor[structuralschema.NestedValueValidation](), reflect.TypeFor[spec.Schema](),
	} {
		for _, field := range reflect.VisibleFields(schema) {
			if !field.IsExported() {
				continue
			}
			values := reflect.New(reflect.SliceOf(reflect.PointerTo(schema)))
			for range 3 {
				values.Elem().Set(reflect.Append(values.Elem(), reflect.New(schema)))
			}
			zero, first, second := values.Elem().Index(0), values.Elem().Index(1), values.Elem().Index(2)
			fill(t, first.Elem().FieldByIndex(field.Index))
			fill(t, second.Elem().FieldByIndex(field.Index))
			want := reflect.New(schema)
			fill(t, want.Elem().FieldByIndex(field.Index))

			Equal(values.Interface())
			if zero.Pointer() == first.Pointer() || !zero.Elem().IsZero() {
				t.Errorf("%v: a difference in %s is lost", schema, field.Name)
			}
			if first.Pointer() != second.Pointer() {
				t.Errorf("%v: equal %s are not shared", schema, field.Name)
			}
			if !reflect.DeepEqual(first.Interface(), want.Interface()) {
				t.Errorf("%v: expected %v in %s, got %v", schema, want, field.Name, first)
			}
		}
	}
}

// Reflection cannot set such a field, so the hash does not cover it.
func TestEqualComparesUnexportedFields(t *testing.T) {
	type hidden struct{ value int }
	values := []*hidden{{1}, {2}, {2}}
	Equal(&values)
	if values[0] == values[1] || values[1] != values[2] {
		t.Errorf("expected only the last two to be shared, got %v", values)
	}
}

// 0 and -0 are equal for a comparison, but a client gets one or the other.
func TestEqualKeepsNegativeZero(t *testing.T) {
	for range 10 {
		schemas := map[string]props{}
		for i := range 8 {
			minimum := 0.0
			if i%2 == 1 {
				minimum = math.Copysign(0, -1)
			}
			schemas[fmt.Sprint(i)] = props{Minimum: &minimum}
		}
		Equal(&schemas)
		for name, schema := range schemas {
			if negative := name == "1" || name == "3" || name == "5" || name == "7"; math.Signbit(*schema.Minimum) != negative {
				t.Fatalf("the minimum of %s changed its sign", name)
			}
		}
	}
}

// An append to one list must not write into memory of another.
func TestEqualSharesNoCapacity(t *testing.T) {
	list := func() []string { return append(make([]string, 0, 4), "a", "b") }
	schemas := []props{{Required: list()}, {Required: list()}}
	Equal(&schemas)
	first, second := append(schemas[0].Required, "c"), append(schemas[1].Required, "d")
	if first[2] != "c" || second[2] != "d" {
		t.Errorf("expected c and d, got %s and %s", first[2], second[2])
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
		// The extensions of an OpenAPI schema hold its validation rules like this.
		"rules": func(i int) interface{} {
			return []interface{}{apiextensionsv1.ValidationRule{Rule: "true", Message: fmt.Sprint(i)}}
		},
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
	fill := map[string]func(items []interface{}, i int){
		"integers": func(items []interface{}, i int) {
			for j := range items {
				items[j] = int64(0)
			}
			items[len(items)-1] = int64(i)
		},
		// The bits of i, each as one of two values that differ only in their type.
		"types": func(items []interface{}, i int) {
			for j := range items {
				items[j] = 0.5
				if i>>j&1 == 1 {
					items[j] = int64(math.Float64bits(0.5))
				}
			}
		},
	}
	for name, fill := range fill {
		for _, count := range []int{100, 1000} {
			b.Run(fmt.Sprint(name, "/", count), func(b *testing.B) {
				schema := &apiextensions.JSONSchemaProps{Properties: map[string]apiextensions.JSONSchemaProps{}}
				for i := range count {
					items := make([]interface{}, 128)
					fill(items, i)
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
}

func BenchmarkEqualRules(b *testing.B) {
	for _, count := range []int{1000, 10000} {
		b.Run(fmt.Sprint(count), func(b *testing.B) {
			for b.Loop() {
				schema := &spec.Schema{SchemaProps: spec.SchemaProps{Properties: map[string]spec.Schema{}}}
				for i := range count {
					rules := []interface{}{apiextensionsv1.ValidationRule{Rule: "true", Message: fmt.Sprint(i)}}
					schema.Properties[fmt.Sprint(i)] = spec.Schema{VendorExtensible: spec.VendorExtensible{Extensions: spec.Extensions{"x-kubernetes-validations": rules}}}
				}
				Equal(schema)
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
