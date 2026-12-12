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

	"github.com/kserve/kserve/pkg/apis/serving/v1alpha2"
)

func TestLlmSvcHasTlsRotationEnabledScriptForms(t *testing.T) {
	// The launch script as emitted before the Rust-frontend gating: the bare
	// flag inside a bash script passed as the entry after /bin/bash -c.
	preGatingScript := "/bin/bash -c\n" +
		"eval \"exec vllm serve /mnt/models \\\n" +
		"              --root-path /ns/svc \\\n" +
		"              --enable-ssl-refresh \\\n"

	// The launch script as emitted after the Rust-frontend gating
	// (kserve/kserve#6851): the flag is assigned to a variable and the Rust
	// branch of the case statement blanks it.
	gatedScript := "/bin/bash -c\n" +
		"ROOT_PATH_ARGS=\"--root-path /ns/svc\"\n" +
		"SSL_REFRESH_ARGS=\"--enable-ssl-refresh\"\n" +
		"case \"$(printf '%s' \"${VLLM_USE_RUST_FRONTEND:-}\" | tr '[:upper:]' '[:lower:]')\" in\n" +
		"  y|yes|t|true|on|1)\n" +
		"    SSL_REFRESH_ARGS=\"\"\n" +
		"    ;;\n" +
		"esac\n" +
		"eval \"exec vllm serve /mnt/models \\\n" +
		"              ${SSL_REFRESH_ARGS} \\\n"

	newSvc := func(command []string, env []corev1.EnvVar) *v1alpha2.LLMInferenceService {
		svc := &v1alpha2.LLMInferenceService{}
		svc.Spec.Template = &corev1.PodSpec{
			Containers: []corev1.Container{{
				Name:    "main",
				Command: command,
				Env:     env,
			}},
		}
		return svc
	}

	t.Run("pre-gating literal flag counts as rotation enabled", func(t *testing.T) {
		assert.True(t, llmSvcHasTlsRotationEnabled(newSvc([]string{preGatingScript}, nil)))
	})

	t.Run("gated assignment with Python frontend counts as rotation enabled", func(t *testing.T) {
		assert.True(t, llmSvcHasTlsRotationEnabled(newSvc([]string{gatedScript}, nil)))
		assert.True(t, llmSvcHasTlsRotationEnabled(newSvc([]string{gatedScript},
			[]corev1.EnvVar{{Name: vllmRustFrontendEnv, Value: "0"}})))
	})

	t.Run("gated assignment with Rust frontend counts as rotation disabled", func(t *testing.T) {
		assert.False(t, llmSvcHasTlsRotationEnabled(newSvc([]string{gatedScript},
			[]corev1.EnvVar{{Name: vllmRustFrontendEnv, Value: "1"}})))
	})

	t.Run("empty assignment and bare variable reference do not count", func(t *testing.T) {
		// The Rust branch of the gate plus the ${SSL_REFRESH_ARGS} launch
		// reference alone do not indicate configured rotation.
		blankedScript := "SSL_REFRESH_ARGS=\"\"\n" +
			"eval \"exec vllm serve /mnt/models \\\n" +
			"              ${SSL_REFRESH_ARGS} \\\n"
		assert.False(t, llmSvcHasTlsRotationEnabled(newSvc([]string{blankedScript}, nil)))
	})
}
