//go:build distro

/*
Copyright 2026 The KServe Authors.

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

package llmisvc

import (
	"testing"

	"github.com/stretchr/testify/assert"
	corev1 "k8s.io/api/core/v1"
)

func TestRustFrontendSelected(t *testing.T) {
	envWith := func(value string, valueFrom *corev1.EnvVarSource) corev1.Container {
		return corev1.Container{
			Env: []corev1.EnvVar{{
				Name:      vllmUseRustFrontendEnv,
				Value:     value,
				ValueFrom: valueFrom,
			}},
		}
	}

	t.Run("strtobool truthy values select the Rust frontend", func(t *testing.T) {
		for _, value := range []string{"y", "yes", "t", "true", "on", "1", "TRUE", "Yes", "ON", "True"} {
			c := envWith(value, nil)
			assert.True(t, rustFrontendSelected(&c),
				"VLLM_USE_RUST_FRONTEND=%q must select the Rust frontend", value)
		}
	})

	t.Run("false, unset, empty and unrecognized values keep the Python frontend", func(t *testing.T) {
		for _, value := range []string{"0", "false", "no", "off", "n", "f", "", "garbage"} {
			c := envWith(value, nil)
			assert.False(t, rustFrontendSelected(&c),
				"VLLM_USE_RUST_FRONTEND=%q must not select the Rust frontend", value)
		}
		assert.False(t, rustFrontendSelected(&corev1.Container{}), "unset env must keep the Python frontend")
	})

	t.Run("envFrom references are not statically resolvable", func(t *testing.T) {
		c := envWith("", &corev1.EnvVarSource{
			ConfigMapKeyRef: &corev1.ConfigMapKeySelector{
				LocalObjectReference: corev1.LocalObjectReference{Name: "frontend-config"},
				Key:                  "rust",
			},
		})
		assert.False(t, rustFrontendSelected(&c),
			"envFrom-backed values must not be treated as Rust-frontend selected; the launch script re-checks at runtime")
	})

	t.Run("other env vars are ignored", func(t *testing.T) {
		c := corev1.Container{
			Env: []corev1.EnvVar{
				{Name: "SOME_OTHER_ENV", Value: "1"},
				{Name: vllmUseRustFrontendEnv, Value: "1"},
			},
		}
		assert.True(t, rustFrontendSelected(&c))
	})
}
