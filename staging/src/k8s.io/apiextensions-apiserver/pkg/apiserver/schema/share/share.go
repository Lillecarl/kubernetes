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

// Package share reduces the memory of schemas that repeat themselves.
package share

import (
	"hash/maphash"
	"math"
	"reflect"
)

// Equal replaces equal maps, slices, strings and pointer targets below each root
// with one of them. The roots are pointers, and share with each other. Nothing
// may modify them afterwards; a deep copy shares nothing.
//
// A schema of a CustomResourceDefinition repeats large parts, for example the
// fields of a pod, and its versions are mostly the same.
func Equal(roots ...interface{}) {
	s := newSharer()
	for _, root := range roots {
		if v := reflect.ValueOf(root); !v.IsNil() {
			s.visit(v.Elem())
		}
	}
}

type key struct {
	typ  reflect.Type
	hash uint64
}

type sharer struct {
	seed    maphash.Seed
	strings map[string]string
	values  map[key][]reflect.Value
}

func newSharer() *sharer {
	return &sharer{
		seed:    maphash.MakeSeed(),
		strings: map[string]string{},
		values:  map[key][]reflect.Value{},
	}
}

// visit shares everything below v and returns a hash of v. Equal values have
// equal hashes. Children come first, so a comparison of two values stops at
// the children that they share.
func (s *sharer) visit(v reflect.Value) uint64 {
	if !v.CanSet() {
		return 0
	}
	if v.CanFloat() {
		// Before IsZero, for which -0 is 0. The hash is all that tells them apart.
		return math.Float64bits(v.Float())
	}
	if v.IsZero() {
		return 0
	}
	switch v.Kind() {
	case reflect.String:
		text := v.String()
		if known, ok := s.strings[text]; ok {
			v.SetString(known)
		} else {
			s.strings[text] = text
		}
		return maphash.String(s.seed, text)
	case reflect.Bool:
		return 1
	case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64:
		return uint64(v.Int())
	case reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64:
		return v.Uint()
	case reflect.Struct:
		hash := uint64(1)
		for i := range v.NumField() {
			hash = s.mix(hash, s.visit(v.Field(i)))
		}
		return hash
	case reflect.Pointer:
		return s.share(v, s.mix(1, s.visit(v.Elem())))
	case reflect.Slice:
		if v.Type().Elem().Kind() == reflect.Uint8 {
			return s.share(v, maphash.Bytes(s.seed, v.Bytes()))
		}
		// Not 0, which is the hash of nil.
		hash := uint64(v.Len()) + 1
		for i := range v.Len() {
			hash = s.mix(hash, s.visit(v.Index(i)))
		}
		// Without space behind it, an append to one list cannot write into another.
		v.Set(v.Slice3(0, v.Len(), v.Len()))
		return s.share(v, hash)
	case reflect.Map:
		// Not 0, which is the hash of nil.
		hash := uint64(v.Len()) + 1
		name, value := reflect.New(v.Type().Key()).Elem(), reflect.New(v.Type().Elem()).Elem()
		for entries := v.MapRange(); entries.Next(); {
			name.SetIterKey(entries)
			value.SetIterValue(entries)
			// The order of a map is random, so the sum must not depend on it.
			hash += s.mix(s.visit(name), s.visit(value))
			v.SetMapIndex(name, value)
		}
		return s.share(v, hash)
	case reflect.Interface:
		return s.literal(v.Interface())
	default:
		return 1
	}
}

// literal returns a hash of the value of an interface: a JSON value such as a
// default, or validation rules. A schema can have many different ones, and each
// is compared with all others that have the same hash. The hash covers the
// type, because 1, true and "" are different values.
func (s *sharer) literal(value interface{}) uint64 {
	switch value := value.(type) {
	case string:
		return s.mix(1, maphash.String(s.seed, value))
	case bool:
		if value {
			return s.mix(2, 1)
		}
		return s.mix(2, 0)
	case int64:
		return s.mix(3, uint64(value))
	case float64:
		return s.mix(4, math.Float64bits(value))
	case []interface{}:
		hash := s.mix(5, uint64(len(value)))
		for _, item := range value {
			hash = s.mix(hash, s.literal(item))
		}
		return hash
	case map[string]interface{}:
		hash := s.mix(6, uint64(len(value)))
		for name, item := range value {
			hash += s.mix(maphash.String(s.seed, name), s.literal(item))
		}
		return hash
	case nil:
		return 0
	default:
		// The value of an interface cannot be set, a copy can.
		held := reflect.New(reflect.TypeOf(value)).Elem()
		held.Set(reflect.ValueOf(value))
		return s.mix(7, s.visit(held))
	}
}

// share sets v to the first value that is equal to it.
func (s *sharer) share(v reflect.Value, hash uint64) uint64 {
	k := key{v.Type(), hash}
	for _, known := range s.values[k] {
		if reflect.DeepEqual(known.Interface(), v.Interface()) {
			v.Set(known)
			return hash
		}
	}
	// v itself is a field that can change; keep what it holds now.
	held := reflect.New(v.Type()).Elem()
	held.Set(v)
	s.values[k] = append(s.values[k], held)
	return hash
}

// mix depends on the seed, so nobody can write a schema whose parts all have the same hash.
func (s *sharer) mix(hash, next uint64) uint64 {
	return maphash.Comparable(s.seed, [2]uint64{hash, next})
}
