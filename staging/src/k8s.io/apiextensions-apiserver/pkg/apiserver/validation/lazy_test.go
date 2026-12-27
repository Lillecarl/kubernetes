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
	"errors"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"k8s.io/apiextensions-apiserver/pkg/apis/apiextensions"
)

func TestLazySchemaValidatorBuildsOnce(t *testing.T) {
	var builds atomic.Int32
	validator := NewLazySchemaValidator(func() (SchemaValidator, error) {
		builds.Add(1)
		v, _, err := NewSchemaValidator(&apiextensions.JSONSchemaProps{Type: "string"})
		return v, err
	})
	if builds.Load() != 0 {
		t.Fatal("the validator was built before its first use")
	}
	var wg sync.WaitGroup
	for range 10 {
		wg.Go(func() {
			if errs := ValidateCustomResource(nil, "a", validator); len(errs) != 0 {
				t.Errorf("unexpected errors: %v", errs)
			}
			if errs := ValidateCustomResourceUpdate(nil, 1, "a", validator); len(errs) != 1 {
				t.Errorf("expected one error, got %v", errs)
			}
		})
	}
	wg.Wait()
	if builds.Load() != 1 {
		t.Errorf("expected one build, got %d", builds.Load())
	}
}

func TestLazySchemaValidatorBuildError(t *testing.T) {
	validator := NewLazySchemaValidator(func() (SchemaValidator, error) { return nil, errors.New("broken schema") })
	for range 2 {
		if errs := ValidateCustomResource(nil, "a", validator); len(errs) != 1 || !strings.Contains(errs[0].Error(), "broken schema") {
			t.Errorf("expected the build error on create, got %v", errs)
		}
		if errs := ValidateCustomResourceUpdate(nil, "b", "a", validator); len(errs) != 1 || !strings.Contains(errs[0].Error(), "broken schema") {
			t.Errorf("expected the build error on update, got %v", errs)
		}
	}
}

func BenchmarkLazySchemaValidator(b *testing.B) {
	build := func() (SchemaValidator, error) {
		v, _, err := NewSchemaValidator(&apiextensions.JSONSchemaProps{Type: "string"})
		return v, err
	}
	direct, err := build()
	if err != nil {
		b.Fatal(err)
	}
	for name, validator := range map[string]SchemaValidator{"direct": direct, "lazy": NewLazySchemaValidator(build)} {
		b.Run(name, func(b *testing.B) {
			b.ReportAllocs()
			b.RunParallel(func(pb *testing.PB) {
				for pb.Next() {
					validator.Validate("a")
				}
			})
		})
	}
}
