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
	"errors"
	"sync"
	"sync/atomic"
	"testing"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/util/managedfields"
)

func TestLazyTypeConverterBuildsOnce(t *testing.T) {
	var builds atomic.Int32
	converter := newLazyTypeConverter(func() (managedfields.TypeConverter, error) {
		builds.Add(1)
		return managedfields.NewDeducedTypeConverter(), nil
	})
	if builds.Load() != 0 {
		t.Fatal("the converter was built before its first use")
	}
	object := &unstructured.Unstructured{Object: map[string]interface{}{"spec": "a"}}
	var wg sync.WaitGroup
	for range 10 {
		wg.Go(func() {
			value, err := converter.ObjectToTyped(object)
			if err != nil {
				t.Error(err)
				return
			}
			if _, err := converter.TypedToObject(value); err != nil {
				t.Error(err)
			}
		})
	}
	wg.Wait()
	if builds.Load() != 1 {
		t.Errorf("expected one build, got %d", builds.Load())
	}
}

func TestLazyTypeConverterBuildError(t *testing.T) {
	broken := errors.New("broken schema")
	converter := newLazyTypeConverter(func() (managedfields.TypeConverter, error) { return nil, broken })
	for range 2 {
		if _, err := converter.ObjectToTyped(&unstructured.Unstructured{}); !errors.Is(err, broken) {
			t.Errorf("expected the build error, got %v", err)
		}
		if _, err := converter.TypedToObject(nil); !errors.Is(err, broken) {
			t.Errorf("expected the build error, got %v", err)
		}
	}
}
