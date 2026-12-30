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
	"errors"
	"strings"
	"testing"

	apiextensionsv1 "k8s.io/apiextensions-api/pkg/apis/apiextensions/v1"
	apiservervalidation "k8s.io/apiextensions-apiserver/pkg/apiserver/validation"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/util/managedfields"
)

func TestLazyTypeConverterBuildError(t *testing.T) {
	broken := errors.New("broken schema")
	converter := lazyTypeConverter(func() (managedfields.TypeConverter, error) { return nil, broken })
	for range 2 {
		if _, err := converter.ObjectToTyped(&unstructured.Unstructured{}); !errors.Is(err, broken) {
			t.Errorf("expected the build error, got %v", err)
		}
		if _, err := converter.TypedToObject(nil); !errors.Is(err, broken) {
			t.Errorf("expected the build error, got %v", err)
		}
	}
}

func TestLazySchemaValidatorBuildsAtFirstUse(t *testing.T) {
	props := &apiextensionsv1.JSONSchemaProps{Type: "string"}
	validator := newLazySchemaValidator(props)
	// Only a validator that is built after this line refuses a string.
	props.Type = "integer"
	for range 2 {
		if errs := apiservervalidation.ValidateCustomResource(nil, "a", validator); len(errs) != 1 {
			t.Errorf("expected one error, got %v", errs)
		}
		// The first use has built it.
		props.Type = "string"
	}
}

func TestLazySchemaValidatorBuildError(t *testing.T) {
	validator := lazySchemaValidator(func() (apiservervalidation.SchemaValidator, error) { return nil, errors.New("broken schema") })
	if errs := apiservervalidation.ValidateCustomResource(nil, "a", validator); len(errs) != 1 || !strings.Contains(errs[0].Error(), "broken schema") {
		t.Errorf("expected the build error on create, got %v", errs)
	}
	if errs := apiservervalidation.ValidateCustomResourceUpdate(nil, "b", "a", validator); len(errs) != 1 || !strings.Contains(errs[0].Error(), "broken schema") {
		t.Errorf("expected the build error on update, got %v", errs)
	}
}
