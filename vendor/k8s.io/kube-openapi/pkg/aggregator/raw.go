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

	"k8s.io/kube-openapi/pkg/schemamutation"
	"k8s.io/kube-openapi/pkg/validation/spec"
)

// RawSpec is an OpenAPI v2 document whose paths, definitions and parameters
// are not parsed. Merging RawSpecs copies the serialized members of the
// documents, which costs a fraction of the time and memory of merging
// spec.Swagger objects and serializing the result.
//
// Members are expected in the form in which spec.Swagger marshals them.
// Members in another form are merged correctly, but served as they are.
type RawSpec struct {
	// Root holds the document without its paths, definitions and parameters.
	Root spec.Swagger

	// Paths is nil if the document has none. Extensions of the paths object
	// are not kept, as in a merge of spec.Swagger objects.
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
// A member is only left out if base also has everything that it references:
// otherwise the merge can rename a definition that it references, and has to
// rename the member as well.
func (s *RawSpec) WithoutMembersOf(base *RawSpec) *RawSpec {
	shared := map[string]bool{}
	for name, value := range s.Definitions {
		shared[definitionPrefix+name] = bytes.Equal(base.Definitions[name], value)
	}
	for name, value := range s.Parameters {
		shared[parameterPrefix+name] = bytes.Equal(base.Parameters[name], value)
	}
	for changed := true; changed; {
		changed = false
		check := func(prefix string, members map[string]jsontext.Value) {
			for name, value := range members {
				if !shared[prefix+name] {
					continue
				}
				forEachRawRef(value, func(ref string) {
					if known, found := shared[ref]; found && !known {
						shared[prefix+name] = false
						changed = true
					}
				})
			}
		}
		check(definitionPrefix, s.Definitions)
		check(parameterPrefix, s.Parameters)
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

// MergeRawSpecsIgnorePathConflictRenamingDefinitionsAndParameters does the same
// as MergeSpecsIgnorePathConflictRenamingDefinitionsAndParameters. It parses
// only definitions and parameters that have the same name but are not the same
// bytes in both documents, and members that reference something renamed.
//
// The destination is mutated, the source is not.
func MergeRawSpecsIgnorePathConflictRenamingDefinitionsAndParameters(dest, source *RawSpec) error {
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
	renames := conflictRenames(dest.Definitions, source.Definitions, func(a, b *jsontext.Value) bool {
		return equalRaw(a, b, deepEqualDefinitionsModuloGVKs, &parseErr)
	})
	if parseErr != nil {
		return parseErr
	}
	source, err := renameRaw(source, definitionPrefix, renames)
	if err != nil {
		return err
	}

	renames = conflictRenames(dest.Parameters, source.Parameters, func(a, b *jsontext.Value) bool {
		return equalRaw(a, b, func(a, b *spec.Parameter) bool { return reflect.DeepEqual(a, b) }, &parseErr)
	})
	if parseErr != nil {
		return parseErr
	}
	if source, err = renameRaw(source, parameterPrefix, renames); err != nil {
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
			if dest.Definitions[name], err = mergeRawGVKs(existing, definition); err != nil {
				return err
			}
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

func equalRaw[T any](a, b *jsontext.Value, equal func(a, b *T) bool, parseErr *error) bool {
	if bytes.Equal(*a, *b) {
		return true
	}
	var parsedA, parsedB T
	if err := unmarshalBoth(*a, &parsedA, *b, &parsedB); err != nil {
		*parseErr = err
		return true
	}
	return equal(&parsedA, &parsedB)
}

func mergeRawGVKs(a, b jsontext.Value) (jsontext.Value, error) {
	var parsedA, parsedB spec.Schema
	if err := unmarshalBoth(a, &parsedA, b, &parsedB); err != nil {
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

func unmarshalBoth(a jsontext.Value, parsedA any, b jsontext.Value, parsedB any) error {
	if err := jsonv2.Unmarshal(a, parsedA); err != nil {
		return err
	}
	return jsonv2.Unmarshal(b, parsedB)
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

// forEachRawRef calls fn for the value of each "$ref" member at any depth. A
// JSON string cannot contain a match, because its quotes are escaped. Examples
// and extensions can: a "$ref" in them counts as a reference, so that at worst
// an unused definition is kept.
func forEachRawRef(value jsontext.Value, fn func(ref string)) {
	const name = `"$ref"`
	for {
		i := bytes.Index(value, []byte(name))
		if i < 0 {
			return
		}
		value = value[i+len(name):]
		quoted, ok := bytes.CutPrefix(bytes.TrimLeft(value, " \t\r\n"), []byte{':'})
		if !ok {
			continue
		}
		dec := jsontext.NewDecoder(bytes.NewBuffer(quoted))
		if token, err := dec.ReadToken(); err == nil && token.Kind() == '"' {
			fn(token.String())
		}
	}
}

// renameRaw renames definitions or parameters, and the references to them. It
// does not mutate its input.
func renameRaw(s *RawSpec, prefix string, renames map[string]string) (*RawSpec, error) {
	if len(renames) == 0 {
		return s, nil
	}
	affected := RawSpec{}
	collect := func(members map[string]jsontext.Value) map[string]jsontext.Value {
		ret := map[string]jsontext.Value{}
		for name, value := range members {
			forEachRawRef(value, func(ref string) {
				if target, ok := strings.CutPrefix(ref, prefix); ok && renames[target] != "" {
					ret[name] = value
				}
			})
		}
		return ret
	}
	affected.Paths = collect(s.Paths)
	affected.Definitions = collect(s.Definitions)
	affected.Parameters = collect(s.Parameters)

	data, err := affected.MarshalJSON()
	if err != nil {
		return nil, err
	}
	parsed := &spec.Swagger{}
	if err := parsed.UnmarshalJSON(data); err != nil {
		return nil, err
	}
	rewritten, err := NewRawSpec(schemamutation.ReplaceReferences(func(ref *spec.Ref) *spec.Ref {
		if target, ok := strings.CutPrefix(ref.String(), prefix); ok && renames[target] != "" {
			renamed := spec.MustCreateRef(prefix + renames[target])
			return &renamed
		}
		return ref
	}, parsed))
	if err != nil {
		return nil, err
	}

	overlay := func(members, rewritten map[string]jsontext.Value) map[string]jsontext.Value {
		ret := maps.Clone(members)
		maps.Copy(ret, rewritten)
		return ret
	}
	rename := func(members map[string]jsontext.Value) map[string]jsontext.Value {
		ret := make(map[string]jsontext.Value, len(members))
		for name, value := range members {
			if newName, ok := renames[name]; ok {
				name = newName
			}
			ret[name] = value
		}
		return ret
	}
	ret := &RawSpec{
		Root:        s.Root,
		Paths:       overlay(s.Paths, rewritten.Paths),
		Definitions: overlay(s.Definitions, rewritten.Definitions),
		Parameters:  overlay(s.Parameters, rewritten.Parameters),
	}
	if prefix == definitionPrefix {
		ret.Definitions = rename(ret.Definitions)
	} else {
		ret.Parameters = rename(ret.Parameters)
	}
	return ret, nil
}
