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

// Equal replaces equal maps, and equal structs behind pointers, below each root
// with one of them. The roots are pointers, and share with each other. A
// schema of a CustomResourceDefinition repeats large parts, for example the
// fields of a pod.
//
// Nothing may modify the values afterwards, not even one that has no other
// reader: a write to one part, or a decode into it, also changes the parts that
// are equal to it. Modify a deep copy.
func Equal(roots ...interface{}) {
	s := &sharer{seed: maphash.MakeSeed(), values: map[key][]reflect.Value{}}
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
	seed   maphash.Seed
	values map[key][]reflect.Value
}

// visit shares everything below v and returns a hash of v. Equal values have
// equal hashes. Different values with the same hash are compared with each
// other, so the hash covers everything that a schema can have many of. Children
// come first, so a comparison of two values stops at the children that they
// share.
func (s *sharer) visit(v reflect.Value) uint64 {
	if !v.CanSet() {
		return 0
	}
	if v.CanFloat() {
		// Before IsZero, for which -0 is 0. A comparison does not tell them apart either.
		return math.Float64bits(v.Float())
	}
	if v.IsZero() {
		return 0
	}
	switch v.Kind() {
	case reflect.String:
		return maphash.String(s.seed, v.String())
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
		hash := s.mix(1, s.visit(v.Elem()))
		if v.Elem().Kind() == reflect.Struct {
			s.share(v, hash)
		}
		return hash
	case reflect.Slice:
		// The list can be in a map that is shared. Without space behind it, an
		// append to it makes a new list.
		v.Set(v.Slice3(0, v.Len(), v.Len()))
		if v.Type().Elem().Kind() == reflect.Uint8 {
			return maphash.Bytes(s.seed, v.Bytes())
		}
		// Not 0, which is the hash of nil.
		hash := uint64(v.Len()) + 1
		for i := range v.Len() {
			hash = s.mix(hash, s.visit(v.Index(i)))
		}
		return hash
	case reflect.Map:
		hash := uint64(v.Len()) + 1
		name, value := reflect.New(v.Type().Key()).Elem(), reflect.New(v.Type().Elem()).Elem()
		for entries := v.MapRange(); entries.Next(); {
			name.SetIterKey(entries)
			value.SetIterValue(entries)
			// The order of a map is random, so the sum must not depend on it.
			hash += s.mix(s.visit(name), s.visit(value))
			v.SetMapIndex(name, value)
		}
		s.share(v, hash)
		return hash
	case reflect.Interface:
		// The value of an interface cannot be set, a copy can.
		held := reflect.New(v.Elem().Type()).Elem()
		held.Set(v.Elem())
		hash := s.visit(held)
		if kind := held.Kind(); kind == reflect.Map || kind == reflect.Slice || kind == reflect.Pointer {
			v.Set(held)
		}
		// With the type, because 1, true and "" are different values.
		return maphash.Comparable(s.seed, key{held.Type(), hash})
	default:
		return 1
	}
}

// share sets v to the first value that is equal to it.
func (s *sharer) share(v reflect.Value, hash uint64) {
	k := key{v.Type(), hash}
	for _, known := range s.values[k] {
		if reflect.DeepEqual(known.Interface(), v.Interface()) {
			v.Set(known)
			return
		}
	}
	// v itself is a field that can change; keep what it holds now.
	held := reflect.New(v.Type()).Elem()
	held.Set(v)
	s.values[k] = append(s.values[k], held)
}

// mix depends on the seed, so nobody can write a schema whose parts all have the same hash.
func (s *sharer) mix(hash, next uint64) uint64 {
	return maphash.Comparable(s.seed, [2]uint64{hash, next})
}
