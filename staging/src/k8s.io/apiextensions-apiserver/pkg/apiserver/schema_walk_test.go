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

package apiserver

import (
	"context"
	"fmt"
	"testing"

	structuralschema "k8s.io/apiextensions-apiserver/pkg/apiserver/schema"
	"k8s.io/apiextensions-apiserver/pkg/apiserver/schema/defaulting"
	"k8s.io/apiextensions-apiserver/pkg/apiserver/schema/listtype"
	"k8s.io/apiextensions-apiserver/pkg/apiserver/schema/objectmeta"
	"k8s.io/apiextensions-apiserver/pkg/apiserver/schema/pruning"
)

// nested returns a schema with four fields per level, and an object that has all of them.
func nested(depth int) (structuralschema.Structural, interface{}) {
	if depth == 0 {
		return structuralschema.Structural{Generic: structuralschema.Generic{Type: "string"}}, "value"
	}
	schema := structuralschema.Structural{
		Generic:    structuralschema.Generic{Type: "object"},
		Properties: map[string]structuralschema.Structural{},
	}
	object := map[string]interface{}{}
	for i := range 4 {
		name := fmt.Sprintf("field%d", i)
		schema.Properties[name], object[name] = nested(depth - 1)
	}
	return schema, object
}

var schemaWalks = []struct {
	name string
	walk func(object map[string]interface{}, schema *structuralschema.Structural)
	// perField says that the walk builds the path of each field.
	perField bool
}{
	{"coerce", func(object map[string]interface{}, schema *structuralschema.Structural) {
		objectmeta.Coerce(nil, object, schema, false, false)
	}, true},
	{"validate metadata", func(object map[string]interface{}, schema *structuralschema.Structural) {
		objectmeta.Validate(context.Background(), nil, object, schema, false)
	}, true},
	{"validate lists", func(object map[string]interface{}, schema *structuralschema.Structural) {
		listtype.ValidateListSetsAndMaps(nil, schema, object)
	}, true},
	{"prune", func(object map[string]interface{}, schema *structuralschema.Structural) {
		pruning.Prune(object, schema, false)
	}, false},
	{"prune nulls", func(object map[string]interface{}, schema *structuralschema.Structural) {
		defaulting.PruneNonNullableNullsWithoutDefaults(object, schema)
	}, false},
	{"default", func(object map[string]interface{}, schema *structuralschema.Structural) {
		defaulting.Default(object, schema)
	}, false},
}

// A walk must not allocate a copy of the schema for each field of the object.
//
// The walks call themselves with the address of a variable that holds the
// schema of the field. In the loop, the compiler puts this variable on the heap
// for each field. Before the loop, one variable on the stack serves all fields,
// so a walk must not keep the address after it returns.
func TestSchemaWalksDoNotAllocatePerField(t *testing.T) {
	const fields = 4 + 16 + 64
	schema, object := nested(3)
	for _, test := range schemaWalks {
		t.Run(test.name, func(t *testing.T) {
			limit := 10.0
			if test.perField {
				limit += fields
			}
			if allocs := testing.AllocsPerRun(10, func() {
				test.walk(object.(map[string]interface{}), &schema)
			}); allocs > limit {
				t.Errorf("%v allocations for %d fields", allocs, fields)
			}
		})
	}
}
