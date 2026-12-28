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

package customresource

import (
	"testing"

	apiextensionsv1 "k8s.io/apiextensions-api/pkg/apis/apiextensions/v1"
	structuralschema "k8s.io/apiextensions-apiserver/pkg/apiserver/schema"
	"k8s.io/apimachinery/pkg/runtime/schema"
)

func TestStrategiesShareCELValidator(t *testing.T) {
	withRules := &structuralschema.Structural{Generic: structuralschema.Generic{Type: "object"}}
	strategy := NewStrategy(nil, true, schema.GroupVersionKind{}, nil, nil, withRules, nil, nil, nil)
	status := NewStatusStrategy(strategy)
	// Only a validator that is built after this line has the rule.
	withRules.XValidations = apiextensionsv1.ValidationRules{{Rule: "has(self.metadata)"}}
	first := strategy.getCELValidator()
	if first == nil {
		t.Fatal("the CEL validator is built before its first use")
	}
	if second := status.customResourceStrategy.getCELValidator(); second != first {
		t.Error("the CEL programs are compiled twice")
	}

	withoutRules := &structuralschema.Structural{Generic: structuralschema.Generic{Type: "object"}}
	if NewStrategy(nil, true, schema.GroupVersionKind{}, nil, nil, withoutRules, nil, nil, nil).getCELValidator() != nil {
		t.Error("expected no CEL validator for a schema without rules")
	}
}
