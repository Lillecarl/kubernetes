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

package builder

import (
	"bytes"
	"encoding/json"
	"fmt"
	"maps"
	"strings"

	"k8s.io/kube-openapi/pkg/spec3"
)

type serializedV3 struct {
	Version    string                     `json:"openapi"`
	Info       json.RawMessage            `json:"info"`
	Paths      map[string]json.RawMessage `json:"paths,omitzero"`
	Components *serializedComponents      `json:"components,omitzero"`
}

type serializedComponents struct {
	Schemas map[string]json.RawMessage `json:"schemas,omitempty"`
}

// MergeSerializedSpecsV3 does the same as MergeSpecsV3 with serialized specs,
// and copies their paths and schemas without parsing them.
func MergeSerializedSpecsV3(crdSpecs ...[]byte) ([]byte, error) {
	merged := serializedV3{}
	for i, data := range crdSpecs {
		s := serializedV3{}
		if err := json.Unmarshal(data, &s); err != nil {
			return nil, err
		}
		if i == 0 {
			merged.Version, merged.Info = s.Version, s.Info
		}
		if s.Paths == nil {
			continue
		}
		if s.Components != nil && len(s.Components.Schemas) > 0 {
			if merged.Components == nil {
				merged.Components = &serializedComponents{Schemas: map[string]json.RawMessage{}}
			}
			if conflict := conflictingSchema(merged.Components.Schemas, s.Components.Schemas); conflict != "" {
				return nil, fmt.Errorf("OpenAPI V3 merge schema conflict on %s", conflict)
			}
			for k, v := range s.Components.Schemas {
				if _, exists := merged.Components.Schemas[k]; !exists {
					merged.Components.Schemas[k] = v
				}
			}
		}
		if merged.Paths == nil {
			merged.Paths = map[string]json.RawMessage{}
		}
		maps.Copy(merged.Paths, s.Paths)
	}
	data, err := json.Marshal(merged)
	if err == nil && len(crdSpecs) == 1 && bytes.Equal(data, crdSpecs[0]) {
		// Most group versions have one CRD. Do not hold its spec twice.
		return crdSpecs[0], nil
	}
	return data, err
}

// conflictingSchema returns the name of a schema that is in both maps and that
// not all CRDs share, or an empty string.
func conflictingSchema(a, b map[string]json.RawMessage) string {
	for k := range b {
		if _, exists := a[k]; exists && !isSharedSchema(k) {
			return k
		}
	}
	return ""
}

func isSharedSchema(name string) bool {
	return strings.HasPrefix(name, metadataGV) || strings.HasPrefix(name, autoscalingGV)
}

// OwnSchemasV3 returns the names of the schemas that MergeSerializedSpecsV3
// accepts from one CRD only.
func OwnSchemasV3(s *spec3.OpenAPI) []string {
	if s.Components == nil {
		return nil
	}
	var names []string
	for name := range s.Components.Schemas {
		if !isSharedSchema(name) {
			names = append(names, name)
		}
	}
	return names
}
