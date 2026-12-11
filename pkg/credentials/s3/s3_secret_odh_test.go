/*
Copyright 2021 The KServe Authors.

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

package s3

import (
	"testing"

	"github.com/google/go-cmp/cmp"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/kserve/kserve/pkg/constants"
)

func TestODHS3Secret(t *testing.T) {
	scenarios := map[string]struct {
		config   S3Config
		secret   *corev1.Secret
		expected []corev1.EnvVar
	}{
		"S3SecretODHS3EndpointEnvs": {
			secret: &corev1.Secret{
				ObjectMeta: metav1.ObjectMeta{
					Name: "s3-secret",
					Annotations: map[string]string{
						InferenceServiceS3SecretEndpointAnnotation: "objectstore.example.test",
					},
				},
				Data: map[string][]byte{
					constants.ODHS3Endpoint: []byte("odh-objectstore.example.test"),
				},
			},
			expected: []corev1.EnvVar{
				{
					Name: AWSAccessKeyId,
					ValueFrom: &corev1.EnvVarSource{
						SecretKeyRef: &corev1.SecretKeySelector{
							LocalObjectReference: corev1.LocalObjectReference{
								Name: "s3-secret",
							},
							Key: AWSAccessKeyIdName,
						},
					},
				},
				{
					Name: AWSSecretAccessKey,
					ValueFrom: &corev1.EnvVarSource{
						SecretKeyRef: &corev1.SecretKeySelector{
							LocalObjectReference: corev1.LocalObjectReference{
								Name: "s3-secret",
							},
							Key: AWSSecretAccessKeyName,
						},
					},
				},
				{
					Name:  S3Endpoint,
					Value: "odh-objectstore.example.test",
				},
				{
					Name:  AWSEndpointUrl,
					Value: "https://odh-objectstore.example.test",
				},
			},
		},

		"S3SecretODHS3EndpointWithProtocol": {
			secret: &corev1.Secret{
				ObjectMeta: metav1.ObjectMeta{
					Name: "s3-secret",
					Annotations: map[string]string{
						InferenceServiceS3SecretEndpointAnnotation: "objectstore.example.test",
					},
				},
				Data: map[string][]byte{
					constants.ODHS3Endpoint: []byte("https://odh-objectstore.example.test"),
					S3UseHttps:              []byte("0"),
					S3VerifySSL:             []byte("1"),
				},
			},
			expected: []corev1.EnvVar{
				{
					Name: AWSAccessKeyId,
					ValueFrom: &corev1.EnvVarSource{
						SecretKeyRef: &corev1.SecretKeySelector{
							LocalObjectReference: corev1.LocalObjectReference{
								Name: "s3-secret",
							},
							Key: AWSAccessKeyIdName,
						},
					},
				},
				{
					Name: AWSSecretAccessKey,
					ValueFrom: &corev1.EnvVarSource{
						SecretKeyRef: &corev1.SecretKeySelector{
							LocalObjectReference: corev1.LocalObjectReference{
								Name: "s3-secret",
							},
							Key: AWSSecretAccessKeyName,
						},
					},
				},
				{
					Name:  S3UseHttps,
					Value: "1",
				},
				{
					Name:  S3Endpoint,
					Value: "odh-objectstore.example.test",
				},
				{
					Name:  AWSEndpointUrl,
					Value: "https://odh-objectstore.example.test",
				},
				{
					Name:  S3VerifySSL,
					Value: "1",
				},
			},
		},
	}

	for name, scenario := range scenarios {
		envs := BuildSecretEnvs(scenario.secret, &scenario.config)

		if diff := cmp.Diff(scenario.expected, envs); diff != "" {
			t.Errorf("Test %q unexpected result (-want +got): %v", name, diff)
		}
	}
}
