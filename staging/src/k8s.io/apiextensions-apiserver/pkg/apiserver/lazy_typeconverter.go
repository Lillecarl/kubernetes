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

package apiserver

import (
	"sync"

	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/util/managedfields"
	"sigs.k8s.io/structured-merge-diff/v7/typed"
)

type lazyTypeConverter struct {
	build func() (managedfields.TypeConverter, error)
}

// newLazyTypeConverter returns a type converter that calls build once, on its
// first use. If build fails, every conversion returns the error.
func newLazyTypeConverter(build func() (managedfields.TypeConverter, error)) lazyTypeConverter {
	return lazyTypeConverter{build: sync.OnceValues(build)}
}

func (c lazyTypeConverter) ObjectToTyped(obj runtime.Object, opts ...typed.ValidationOptions) (*typed.TypedValue, error) {
	converter, err := c.build()
	if err != nil {
		return nil, err
	}
	return converter.ObjectToTyped(obj, opts...)
}

func (c lazyTypeConverter) TypedToObject(value *typed.TypedValue) (runtime.Object, error) {
	converter, err := c.build()
	if err != nil {
		return nil, err
	}
	return converter.TypedToObject(value)
}
