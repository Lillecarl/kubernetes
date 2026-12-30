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

package aggregator

import (
	"bytes"
	"encoding/json/jsontext"
	jsonv2 "encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"maps"
	"reflect"
	"slices"
	"strings"
	"sync"

	"k8s.io/kube-openapi/pkg/validation/spec"
)

// RawSpec is an OpenAPI v2 document whose paths, definitions and parameters
// are not parsed. Merging RawSpecs copies the serialized members of the
// documents, which costs a fraction of the time and memory of merging
// spec.Swagger objects and serializing the result.
//
// Members are expected in the form in which spec.Swagger marshals them, with
// references of the form #/definitions/NAME and #/parameters/NAME. Members in
// another form are served as they are.
type RawSpec struct {
	// Root holds the other members of the document. Its paths, definitions and
	// parameters are ignored.
	Root spec.Swagger

	// Paths is nil if the document has none. Extensions of the paths object
	// are not kept.
	Paths       map[string]jsontext.Value
	Definitions map[string]jsontext.Value
	Parameters  map[string]jsontext.Value
}

// NewRawSpec serializes a document.
func NewRawSpec(s *spec.Swagger) (*RawSpec, error) {
	data, err := s.MarshalJSON()
	if err != nil {
		return nil, err
	}
	return ParseRawSpec(data)
}

// ParseRawSpec splits a serialized document. The result references data, which
// must not be modified afterwards.
//
// It does not find out if a path, definition or parameter is valid. Such a member
// is served as it is, or makes a merge fail. So parse a document of an untrusted
// source into a spec.Swagger first.
func ParseRawSpec(data []byte) (*RawSpec, error) {
	s := &RawSpec{}
	root := []byte{'{'}
	dec := jsontext.NewDecoder(bytes.NewBuffer(data))
	err := readMembers(dec, func(name string) (err error) {
		switch name {
		case "paths":
			s.Paths, err = readRawMembers(dec, data)
			maps.DeleteFunc(s.Paths, func(path string, _ jsontext.Value) bool {
				return !strings.HasPrefix(path, "/")
			})
		case "definitions":
			s.Definitions, err = readRawMembers(dec, data)
		case "parameters":
			s.Parameters, err = readRawMembers(dec, data)
		default:
			var value jsontext.Value
			if value, err = dec.ReadValue(); err == nil {
				root, err = appendMember(root, name, value)
			}
		}
		return err
	})
	if err != nil {
		return nil, err
	}
	if _, err := dec.ReadToken(); !errors.Is(err, io.EOF) {
		return nil, fmt.Errorf("unexpected data after the OpenAPI spec: %v", err)
	}
	if err := s.Root.UnmarshalJSON(append(root, '}')); err != nil {
		return nil, err
	}
	return s, nil
}

// MarshalJSON serializes the document in the same way as spec.Swagger.
func (s *RawSpec) MarshalJSON() ([]byte, error) {
	root := s.Root
	root.Paths, root.Definitions, root.Parameters = nil, nil, nil
	envelope, err := root.MarshalJSON()
	if err != nil {
		return nil, err
	}
	// spec.Swagger always has a paths member. Definitions and parameters
	// follow it, and are left out if empty.
	pathsStart, pathsEnd := 0, 0
	dec := jsontext.NewDecoder(bytes.NewBuffer(envelope))
	if err := readMembers(dec, func(name string) error {
		value, err := dec.ReadValue()
		if name == "paths" {
			pathsEnd = int(dec.InputOffset())
			pathsStart = pathsEnd - len(value)
		}
		return err
	}); err != nil {
		return nil, err
	}

	size := len(envelope) + 64
	for _, members := range []map[string]jsontext.Value{s.Paths, s.Definitions, s.Parameters} {
		for name, value := range members {
			size += len(name) + len(value) + 4
		}
	}
	out := append(make([]byte, 0, size), envelope[:pathsStart]...)
	if s.Paths == nil {
		out = append(out, "null"...)
	} else if out, err = appendObject(out, s.Paths); err != nil {
		return nil, err
	}
	if len(s.Definitions) > 0 {
		if out, err = appendObject(append(out, `,"definitions":`...), s.Definitions); err != nil {
			return nil, err
		}
	}
	if len(s.Parameters) > 0 {
		if out, err = appendObject(append(out, `,"parameters":`...), s.Parameters); err != nil {
			return nil, err
		}
	}
	return append(out, envelope[pathsEnd:]...), nil
}

// WithoutMembersOf returns s without the definitions and parameters that base
// has too. Merging the result into base gives the same document as merging s.
// Use it to keep a document that is merged into base again and again.
//
// A member is only left out if base also has everything that it references. The
// merge compares parameters after it renames the definitions that they reference.
// And if a path is in both documents, the merge follows the references to find
// the definitions that only this path uses.
//
// The result still references all bytes of s. Marshal it to release them.
func (s *RawSpec) WithoutMembersOf(base *RawSpec) *RawSpec {
	shared := map[string]bool{}
	referencedBy := map[string][]string{}
	var different []string
	compare := func(prefix string, members, baseMembers map[string]jsontext.Value) {
		for name, value := range members {
			member := prefix + name
			if !bytes.Equal(baseMembers[name], value) {
				different = append(different, member)
				continue
			}
			shared[member] = true
			forEachRawRef(value, func(ref string) {
				referencedBy[ref] = append(referencedBy[ref], member)
			})
		}
	}
	compare(definitionPrefix, s.Definitions, base.Definitions)
	compare(parameterPrefix, s.Parameters, base.Parameters)
	for len(different) > 0 {
		last := len(different) - 1
		member := different[last]
		different = different[:last]
		for _, user := range referencedBy[member] {
			if shared[user] {
				delete(shared, user)
				different = append(different, user)
			}
		}
	}

	remaining := func(prefix string, members map[string]jsontext.Value) map[string]jsontext.Value {
		ret := map[string]jsontext.Value{}
		for name, value := range members {
			if !shared[prefix+name] {
				ret[name] = value
			}
		}
		return ret
	}
	return &RawSpec{
		Root:        s.Root,
		Paths:       s.Paths,
		Definitions: remaining(definitionPrefix, s.Definitions),
		Parameters:  remaining(parameterPrefix, s.Parameters),
	}
}

// readMembers reads a JSON object or null. It calls fn after each name, and fn
// must read the value.
func readMembers(dec *jsontext.Decoder, fn func(name string) error) error {
	begin, err := dec.ReadToken()
	if err != nil {
		return err
	}
	switch begin.Kind() {
	case 'n':
		return nil
	case '{':
	default:
		return fmt.Errorf("expected a JSON object, got %v", begin.Kind())
	}
	for dec.PeekKind() != '}' {
		name, err := dec.ReadToken()
		if err != nil {
			return err
		}
		if err := fn(name.String()); err != nil {
			return err
		}
	}
	_, err = dec.ReadToken()
	return err
}

// readRawMembers reads a JSON object from dec. data is the whole input of dec,
// and the result references it.
func readRawMembers(dec *jsontext.Decoder, data []byte) (map[string]jsontext.Value, error) {
	if dec.PeekKind() == 'n' {
		_, err := dec.ReadToken()
		return nil, err
	}
	members := map[string]jsontext.Value{}
	err := readMembers(dec, func(name string) error {
		value, err := dec.ReadValue()
		end := int(dec.InputOffset())
		members[name] = data[end-len(value) : end : end]
		return err
	})
	return members, err
}

func appendObject(out []byte, members map[string]jsontext.Value) ([]byte, error) {
	out = append(out, '{')
	var err error
	for _, name := range slices.Sorted(maps.Keys(members)) {
		if out, err = appendMember(out, name, members[name]); err != nil {
			return nil, err
		}
	}
	return append(out, '}'), nil
}

func appendMember(out []byte, name string, value jsontext.Value) ([]byte, error) {
	if out[len(out)-1] != '{' {
		out = append(out, ',')
	}
	out, err := jsontext.AppendQuote(out, name)
	if err != nil {
		return nil, err
	}
	return append(append(out, ':'), value...), nil
}

// MergeRawSpecs does the same as
// MergeSpecsIgnorePathConflictRenamingDefinitionsAndParameters. It parses only
// definitions and parameters that have the same name but are not the same bytes
// in both documents, and the whole source if one of them gets a new name. So it
// accepts an invalid x-kubernetes-group-version-kind if both have the same.
//
// The destination is mutated, the source is not. After an error the destination
// can have a part of the source.
func MergeRawSpecs(dest, source *RawSpec) error {
	if source.Paths == nil {
		return nil
	}
	if dest.Paths == nil {
		dest.Paths = map[string]jsontext.Value{}
	}
	keepPaths := map[string]jsontext.Value{}
	for path, item := range source.Paths {
		if _, found := dest.Paths[path]; !found {
			keepPaths[path] = item
		}
	}
	if len(keepPaths) == 0 {
		return nil
	}
	if len(keepPaths) < len(source.Paths) {
		source = replaceRawPaths(source, keepPaths)
	}

	var parseErr error
	renames := conflictRenames(dest.Definitions, source.Definitions, func(name string, member *jsontext.Value) func(*jsontext.Value) bool {
		return equalToRaw("definition "+name, *member, deepEqualDefinitionsModuloGVKs, &parseErr)
	})
	if parseErr != nil {
		return parseErr
	}
	source, err := renameRaw(source, renames, renameDefinitions)
	if err != nil {
		return err
	}

	renames = conflictRenames(dest.Parameters, source.Parameters, func(name string, member *jsontext.Value) func(*jsontext.Value) bool {
		return equalToRaw("parameter "+name, *member, func(a, b *spec.Parameter) bool { return reflect.DeepEqual(a, b) }, &parseErr)
	})
	if parseErr != nil {
		return parseErr
	}
	if source, err = renameRaw(source, renames, renameParameters); err != nil {
		return err
	}

	for name, definition := range source.Definitions {
		existing, found := dest.Definitions[name]
		if !found {
			if dest.Definitions == nil {
				dest.Definitions = make(map[string]jsontext.Value, len(source.Definitions))
			}
			dest.Definitions[name] = definition
		} else if !bytes.Equal(existing, definition) {
			merged, err := mergeRawGVKs(existing, definition)
			if err != nil {
				return err
			}
			dest.Definitions[name] = merged
		}
	}
	for name, parameter := range source.Parameters {
		if _, found := dest.Parameters[name]; !found {
			if dest.Parameters == nil {
				dest.Parameters = make(map[string]jsontext.Value, len(source.Parameters))
			}
			dest.Parameters[name] = parameter
		}
	}
	for path, item := range source.Paths {
		dest.Paths[path] = item
	}
	return nil
}

// equalToRaw returns a function that compares other members with member, which
// is parsed at most once. If a member cannot be parsed, the function sets
// parseErr and returns true, which ends a search.
func equalToRaw[T any](name string, member jsontext.Value, equal func(a, b *T) bool, parseErr *error) func(*jsontext.Value) bool {
	parse := func(value jsontext.Value) *T {
		parsed := new(T)
		if err := jsonv2.Unmarshal(value, parsed); err != nil {
			*parseErr = fmt.Errorf("invalid %s: %w", name, err)
		}
		return parsed
	}
	parsedMember := sync.OnceValue(func() *T { return parse(member) })
	return func(other *jsontext.Value) bool {
		if bytes.Equal(member, *other) {
			return true
		}
		a, b := parse(*other), parsedMember()
		return *parseErr != nil || equal(a, b)
	}
}

func mergeRawGVKs(a, b jsontext.Value) (jsontext.Value, error) {
	var parsedA, parsedB spec.Schema
	if err := jsonv2.Unmarshal(a, &parsedA); err != nil {
		return nil, err
	}
	if err := jsonv2.Unmarshal(b, &parsedB); err != nil {
		return nil, err
	}
	merged, changed, err := mergedGVKs(&parsedA, &parsedB)
	if err != nil || !changed {
		return a, err
	}
	if parsedA.Extensions == nil {
		parsedA.Extensions = spec.Extensions{}
	}
	parsedA.Extensions[gvkKey] = merged
	return parsedA.MarshalJSON()
}

// replaceRawPaths returns s with a subset of its paths, and without the
// definitions that only the other paths use.
func replaceRawPaths(s *RawSpec, paths map[string]jsontext.Value) *RawSpec {
	initialUsedDefinitions := usedRawDefinitions(s)

	ret := *s
	ret.Paths = paths
	usedDefinitions := usedRawDefinitions(&ret)
	ret.Definitions = map[string]jsontext.Value{}
	for name, definition := range s.Definitions {
		if usedDefinitions[name] || !initialUsedDefinitions[name] {
			ret.Definitions[name] = definition
		}
	}
	return &ret
}

// usedRawDefinitions returns the names of the definitions that the paths use,
// also through other definitions and parameters.
func usedRawDefinitions(s *RawSpec) map[string]bool {
	used, visited := map[string]bool{}, map[string]bool{}
	var visit func(ref string)
	visit = func(ref string) {
		if visited[ref] {
			return
		}
		visited[ref] = true
		if name, ok := strings.CutPrefix(ref, definitionPrefix); ok {
			used[name] = true
			forEachRawRef(s.Definitions[name], visit)
		} else if name, ok := strings.CutPrefix(ref, parameterPrefix); ok {
			forEachRawRef(s.Parameters[name], visit)
		}
	}
	for _, item := range s.Paths {
		forEachRawRef(item, visit)
	}
	return used
}

// forEachRawRef calls fn for the value of each "$ref" member at any depth. It
// finds each reference that a walk over the parsed value finds, and more: a
// "$ref" in an example, in an extension or in the dependencies of a schema. So a
// definition that a path uses is never left out. Only a definition that no path
// uses can reference one that is left out.
func forEachRawRef(value jsontext.Value, fn func(ref string)) {
	dec := jsontext.NewDecoder(bytes.NewBuffer(value))
	for {
		token, err := dec.ReadToken()
		if err != nil {
			return
		}
		parent, length := dec.StackIndex(dec.StackDepth())
		isName := parent == '{' && length%2 == 1
		if !isName || token.String() != "$ref" || dec.PeekKind() != '"' {
			continue
		}
		if token, err = dec.ReadToken(); err != nil {
			return
		}
		fn(token.String())
	}
}

func renameRaw(s *RawSpec, renames map[string]string, rename func(*spec.Swagger, map[string]string) *spec.Swagger) (*RawSpec, error) {
	if len(renames) == 0 {
		return s, nil
	}
	data, err := s.MarshalJSON()
	if err != nil {
		return nil, err
	}
	parsed := &spec.Swagger{}
	if err := parsed.UnmarshalJSON(data); err != nil {
		return nil, err
	}
	return NewRawSpec(rename(parsed, renames))
}
