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
	apiservervalidation "k8s.io/apiextensions-apiserver/pkg/apiserver/validation"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/util/managedfields"
	"k8s.io/kube-openapi/pkg/validation/validate"
	"sigs.k8s.io/structured-merge-diff/v7/typed"
)

// lazyTypeConverter is a type converter that is built at its first use. The
// function builds it once, and returns the same result or error each time.
type lazyTypeConverter func() (managedfields.TypeConverter, error)

func (c lazyTypeConverter) ObjectToTyped(obj runtime.Object, opts ...typed.ValidationOptions) (*typed.TypedValue, error) {
	converter, err := c()
	if err != nil {
		return nil, err
	}
	return converter.ObjectToTyped(obj, opts...)
}

func (c lazyTypeConverter) TypedToObject(value *typed.TypedValue) (runtime.Object, error) {
	converter, err := c()
	if err != nil {
		return nil, err
	}
	return converter.TypedToObject(value)
}

// lazySchemaValidator is a validator that is built at its first use. The
// function builds it once, and returns the same result or error each time.
type lazySchemaValidator func() (apiservervalidation.SchemaValidator, error)

func (v lazySchemaValidator) Validate(value interface{}, options ...apiservervalidation.ValidationOption) *validate.Result {
	validator, err := v()
	if err != nil {
		return invalid(err)
	}
	return validator.Validate(value, options...)
}

func (v lazySchemaValidator) ValidateUpdate(value, old interface{}, options ...apiservervalidation.ValidationOption) *validate.Result {
	validator, err := v()
	if err != nil {
		return invalid(err)
	}
	return validator.ValidateUpdate(value, old, options...)
}

// invalid refuses a value that cannot be validated. A request does not get
// here: withWriteParts has answered it.
func invalid(err error) *validate.Result {
	result := &validate.Result{}
	result.AddErrors(err)
	return result
}
