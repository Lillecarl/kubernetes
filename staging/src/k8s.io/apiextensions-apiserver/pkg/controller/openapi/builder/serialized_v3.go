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

package builder

import (
	"bytes"
	"encoding/json"
	"fmt"
	"maps"
	"strings"

	utilruntime "k8s.io/apimachinery/pkg/util/runtime"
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
// and copies their paths and schemas without parsing them. It leaves out a spec
// that conflicts with the ones before it, so that a conflict does not make the
// other CRDs of a group version unavailable.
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
				utilruntime.HandleError(fmt.Errorf("OpenAPI V3 merge schema conflict on %s", conflict))
				continue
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
		if _, exists := a[k]; exists && !strings.HasPrefix(k, metadataGV) && !strings.HasPrefix(k, autoscalingGV) {
			return k
		}
	}
	return ""
}
