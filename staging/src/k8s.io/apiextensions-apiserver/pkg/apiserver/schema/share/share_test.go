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
	"hash/maphash"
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
	node := func(minimum float64) props {
		return props{Properties: map[string]props{"a": {Minimum: &minimum}}}
	}
	for range 10 {
		schema := props{Properties: map[string]props{"zero": node(0), "negative": node(math.Copysign(0, -1))}}
		Equal(&schema)
		for name, negative := range map[string]bool{"zero": false, "negative": true} {
			if math.Signbit(*schema.Properties[name].Properties["a"].Minimum) != negative {
				t.Fatalf("%s changed its sign", name)
			}
		}
	}
}

// An append to a list in a shared part must not write into memory of another.
func TestEqualSharesNoCapacity(t *testing.T) {
	node := func() props {
		return props{Properties: map[string]props{"a": {
			Required: append(make([]string, 0, 4), "a", "b"), Default: &apiextensionsv1.JSON{Raw: append(make([]byte, 0, 4), "1"...)},
		}}}
	}
	schemas := []props{node(), node()}
	Equal(&schemas)
	first, second := schemas[0].Properties["a"], schemas[1].Properties["a"]
	if first.Default != second.Default {
		t.Fatal("expected shared parts")
	}
	if first, second := append(first.Required, "c"), append(second.Required, "d"); first[2] != "c" || second[2] != "d" {
		t.Errorf("expected c and d, got %s and %s", first[2], second[2])
	}
	if first, second := append(first.Default.Raw, '2'), append(second.Default.Raw, '3'); string(first) != "12" || string(second) != "13" {
		t.Errorf("expected 12 and 13, got %s and %s", first, second)
	}
}

func nested(depth int) interface{} {
	var value interface{} = append(make([]interface{}, 0, 4), "a")
	for range depth {
		value = map[string]interface{}{"a": value}
	}
	return value
}

// A default holds maps and lists in interfaces.
func TestEqualSharesInsideAnInterface(t *testing.T) {
	values := []interface{}{nested(2), nested(2)}
	Equal(&values)
	if !reflect.DeepEqual(values, []interface{}{nested(2), nested(2)}) {
		t.Errorf("the content changed: %v", values)
	}
	for depth := range 2 {
		first, second := values[0].(map[string]interface{}), values[1].(map[string]interface{})
		if reflect.ValueOf(first).Pointer() != reflect.ValueOf(second).Pointer() {
			t.Errorf("equal maps at depth %d are not shared", depth)
		}
		values[0], values[1] = first["a"], second["a"]
	}
	if list := values[0].([]interface{}); cap(list) != len(list) {
		t.Errorf("expected no space behind the list, got %d", cap(list)-len(list))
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
		// An informer does it twice for its first objects.
		Equal(&schema)
		if !reflect.DeepEqual(&schema, want) {
			t.Fatalf("the second time: expected %v, got %v", want, schema)
		}
	}
}

// Different values with the same hash are compared with each other. A schema
// can have many of these, so each needs its own hash.
func TestEqualHashesLiterals(t *testing.T) {
	literals := []interface{}{
		nil, "", "a", false, true, int64(0), int64(1), float64(0), float64(1), 0.5, int64(math.Float64bits(0.5)),
		[]interface{}{}, []interface{}{nil}, []interface{}{int64(0), true, "a"}, []interface{}{int64(0), true, "b"},
		map[string]interface{}{}, map[string]interface{}{"a": nil}, map[string]interface{}{"b": nil}, map[string]interface{}{"b": int64(1)},
		// The extensions of an OpenAPI schema hold its validation rules like this.
		[]interface{}{apiextensionsv1.ValidationRule{Rule: "true"}}, []interface{}{apiextensionsv1.ValidationRule{Rule: "true", Message: "a"}},
	}
	s := &sharer{seed: maphash.MakeSeed(), values: map[key][]reflect.Value{}}
	seen := map[uint64]interface{}{}
	for _, literal := range literals {
		hash := s.visit(reflect.ValueOf(&literal).Elem())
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

// The time is linear in the depth of equal values.
func BenchmarkEqualNested(b *testing.B) {
	for _, depth := range []int{1000, 10000} {
		b.Run(fmt.Sprint(depth), func(b *testing.B) {
			for b.Loop() {
				values := []interface{}{nested(depth), nested(depth), nested(depth), nested(depth)}
				Equal(&values)
			}
		})
	}
}

// The time is linear in the number of different rules.
func BenchmarkEqualRules(b *testing.B) {
	for _, count := range []int{1000, 10000} {
		b.Run(fmt.Sprint(count), func(b *testing.B) {
			for b.Loop() {
				schema := &spec.Schema{SchemaProps: spec.SchemaProps{Properties: map[string]spec.Schema{}}}
				for i := range count {
					rules := []interface{}{apiextensionsv1.ValidationRule{Rule: "true", Message: fmt.Sprint(i)}}
					schema.Properties[fmt.Sprint(i)] = spec.Schema{SchemaProps: spec.SchemaProps{Not: &spec.Schema{VendorExtensible: spec.VendorExtensible{Extensions: spec.Extensions{"x-kubernetes-validations": rules}}}}}
				}
				Equal(schema)
			}
		})
	}
}
