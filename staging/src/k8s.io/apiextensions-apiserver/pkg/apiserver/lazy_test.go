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
	"testing"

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
