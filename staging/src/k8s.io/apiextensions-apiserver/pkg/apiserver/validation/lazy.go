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

package validation

import (
	"fmt"
	"sync"

	"k8s.io/kube-openapi/pkg/validation/validate"
)

type lazySchemaValidator struct {
	build func() (SchemaValidator, error)
}

// NewLazySchemaValidator returns a validator that calls build once, on its first
// use. If build fails, every value is invalid.
func NewLazySchemaValidator(build func() (SchemaValidator, error)) SchemaValidator {
	return lazySchemaValidator{build: sync.OnceValues(build)}
}

func (v lazySchemaValidator) Validate(value interface{}, options ...ValidationOption) *validate.Result {
	validator, err := v.build()
	if err != nil {
		return buildFailed(err)
	}
	return validator.Validate(value, options...)
}

func (v lazySchemaValidator) ValidateUpdate(new, old interface{}, options ...ValidationOption) *validate.Result {
	validator, err := v.build()
	if err != nil {
		return buildFailed(err)
	}
	return validator.ValidateUpdate(new, old, options...)
}

func buildFailed(err error) *validate.Result {
	result := &validate.Result{}
	result.AddErrors(fmt.Errorf("the schema of the custom resource could not be loaded: %w", err))
	return result
}
