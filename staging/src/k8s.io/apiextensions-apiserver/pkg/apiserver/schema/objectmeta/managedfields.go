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

package objectmeta

import (
	"maps"
	"unicode/utf8"
)

// DetachFieldsV1 returns the metadata of obj without the fieldsV1 of its
// managed fields, and these separately. The conversion to ObjectMeta and back
// serializes fieldsV1 and parses it again, although the result is the same.
//
// The result is for GetObjectMetaWithOptions; obj does not change. After
// SetObjectMeta, AttachFieldsV1 adds the fields again.
func DetachFieldsV1(obj map[string]interface{}) (map[string]interface{}, []map[string]interface{}) {
	metadata, ok := obj["metadata"].(map[string]interface{})
	if !ok {
		return obj, nil
	}
	entries, ok := metadata["managedFields"].([]interface{})
	if !ok || len(entries) == 0 {
		return obj, nil
	}
	fields := make([]map[string]interface{}, len(entries))
	others := make([]interface{}, len(entries))
	for i := range entries {
		others[i] = entries[i]
		entry, ok := entries[i].(map[string]interface{})
		if !ok {
			continue
		}
		if set, ok := entry["fieldsV1"].(map[string]interface{}); ok && set != nil && onlyMaps(set) {
			fields[i] = set
			other := maps.Clone(entry)
			delete(other, "fieldsV1")
			others[i] = other
		}
	}
	metadata = maps.Clone(metadata)
	metadata["managedFields"] = others
	return map[string]interface{}{"metadata": metadata}, fields
}

// AttachFieldsV1 adds what DetachFieldsV1 returned to the managed fields of obj.
// It does nothing if the managed fields were dropped because they are malformed.
func AttachFieldsV1(obj map[string]interface{}, fields []map[string]interface{}) {
	metadata, _ := obj["metadata"].(map[string]interface{})
	entries, _ := metadata["managedFields"].([]interface{})
	if len(entries) != len(fields) {
		return
	}
	for i, set := range fields {
		if entry, ok := entries[i].(map[string]interface{}); ok && set != nil {
			entry["fieldsV1"] = set
		}
	}
}

// onlyMaps tells if nothing in the set changes when it is serialized and parsed.
// A number can change its type. A field manager writes nothing but maps.
func onlyMaps(set map[string]interface{}) bool {
	for name, value := range set {
		children, ok := value.(map[string]interface{})
		if !ok || children == nil || !utf8.ValidString(name) || !onlyMaps(children) {
			return false
		}
	}
	return true
}
