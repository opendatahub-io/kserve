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

	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	k8sfake "k8s.io/client-go/kubernetes/fake"
	"k8s.io/utils/ptr"

	"github.com/kserve/kserve/pkg/apis/serving/v1alpha2"
	"github.com/kserve/kserve/pkg/constants"
	"github.com/kserve/kserve/pkg/credentials"
	"github.com/kserve/kserve/pkg/credentials/s3"
	kserveTypes "github.com/kserve/kserve/pkg/types"
	"github.com/kserve/kserve/pkg/utils"
)

// caBundleConfigMaps returns the ConfigMaps mounted through the CA bundle volume.
func caBundleConfigMaps(podSpec *corev1.PodSpec) []string {
	var names []string
	for _, volume := range podSpec.Volumes {
		if volume.Name == CaBundleVolumeName && volume.ConfigMap != nil {
			names = append(names, volume.ConfigMap.Name)
		}
	}
	return names
}

func caBundleEnv(c *corev1.Container) string {
	name, _ := utils.GetEnvVarValue(c.Env, constants.CaBundleConfigMapNameEnvVarKey)
	return name
}

// caBundleOptional reports whether the CA bundle volume lets the pod start when its
// ConfigMap is missing.
func caBundleOptional(podSpec *corev1.PodSpec) bool {
	for _, volume := range podSpec.Volumes {
		if volume.Name == CaBundleVolumeName && volume.ConfigMap != nil {
			return ptr.Deref(volume.ConfigMap.Optional, false)
		}
	}
	return false
}

var (
	odhCABundleEnv = corev1.EnvVar{Name: constants.CaBundleConfigMapNameEnvVarKey, Value: constants.ODHKServeCustomCABundleConfigMapName}
	caBundleMount  = corev1.VolumeMount{Name: CaBundleVolumeName, MountPath: constants.DefaultCaBundleVolumeMountPath, ReadOnly: true}

	// storageServiceAccounts are the service accounts the attach functions run with.
	// nil makes them look up the namespace's default service account, which
	// selectorTestClient does not have: the first reconcile of a namespace created
	// together with its service.
	storageServiceAccounts = map[string]*corev1.ServiceAccount{
		"service account found":           {ObjectMeta: metav1.ObjectMeta{Name: "default", Namespace: "default"}},
		"default service account missing": nil,
	}
)

func TestAttachHfModelArtifactDefaultCABundle(t *testing.T) {
	t.Parallel()

	r := &LLMISVCReconciler{Client: selectorTestClient(t), Clientset: k8sfake.NewSimpleClientset()}
	llmSvc := &v1alpha2.LLMInferenceService{ObjectMeta: metav1.ObjectMeta{Name: "opt-125m", Namespace: "default"}}
	storageConfig := &kserveTypes.StorageInitializerConfig{Image: "kserve/storage-initializer:test", CpuRequest: "100m", CpuLimit: "1", MemoryRequest: "200Mi", MemoryLimit: "1Gi"}
	credentialConfig := &credentials.CredentialConfig{}
	modelUri := "hf://facebook/opt-125m"

	liveInit := func(args []string, env ...corev1.EnvVar) corev1.PodSpec {
		return corev1.PodSpec{InitContainers: []corev1.Container{{
			Name:  constants.StorageInitializerContainerName,
			Image: storageConfig.Image,
			Args:  args,
			Env:   env,
		}}}
	}
	// liveInitWithBundle is a live pod the controller already gave a bundle.
	liveInitWithBundle := func(args []string, env corev1.EnvVar) corev1.PodSpec {
		spec := liveInit(args, env)
		spec.InitContainers[0].VolumeMounts = []corev1.VolumeMount{caBundleMount}
		return spec
	}

	sameArgs := []string{modelUri, constants.DefaultModelLocalMountPath}
	configuredBundleEnv := corev1.EnvVar{Name: constants.CaBundleConfigMapNameEnvVarKey, Value: constants.DefaultGlobalCaBundleConfigMapName}

	tests := []struct {
		name             string
		curr             corev1.PodSpec
		configuredBundle string
		// want is the ConfigMap mounted as the CA bundle, or empty for none.
		want string
	}{
		{
			name: "new service",
			curr: corev1.PodSpec{},
			want: constants.ODHKServeCustomCABundleConfigMapName,
		},
		{
			name: "model uri changed from s3 to hf",
			curr: liveInit([]string{"s3://models/facebook/opt-125m", constants.DefaultModelLocalMountPath}),
			want: constants.ODHKServeCustomCABundleConfigMapName,
		},
		{
			name: "hf repo changed",
			curr: liveInit([]string{"hf://facebook/opt-350m", constants.DefaultModelLocalMountPath}),
			want: constants.ODHKServeCustomCABundleConfigMapName,
		},
		{
			name: "same hf uri on a pod that already has the bundle",
			curr: liveInitWithBundle(sameArgs, odhCABundleEnv),
			want: constants.ODHKServeCustomCABundleConfigMapName,
		},
		{
			// The upgrade case: the pod template of a running service must not change.
			name: "same hf uri on a pod without the bundle",
			curr: liveInit(sameArgs),
			want: "",
		},
		{
			// A bundle configured for the storage initializer wins over the default.
			name:             "new service with a configured bundle",
			curr:             corev1.PodSpec{},
			configuredBundle: "my-ca-bundle",
			want:             constants.DefaultGlobalCaBundleConfigMapName,
		},
		{
			name:             "same hf uri on a pod that already has the configured bundle",
			curr:             liveInitWithBundle(sameArgs, configuredBundleEnv),
			configuredBundle: "my-ca-bundle",
			want:             constants.DefaultGlobalCaBundleConfigMapName,
		},
		{
			name:             "bundle configured after the pod got the default",
			curr:             liveInitWithBundle(sameArgs, odhCABundleEnv),
			configuredBundle: "my-ca-bundle",
			want:             constants.DefaultGlobalCaBundleConfigMapName,
		},
		{
			// A bundle the user wired by hand is not ours to change on upgrade.
			name:             "same hf uri on a pod with a user-managed bundle, with a configured bundle",
			curr:             liveInit(sameArgs, corev1.EnvVar{Name: constants.CaBundleConfigMapNameEnvVarKey, Value: "user-ca"}),
			configuredBundle: "my-ca-bundle",
			want:             "",
		},
		{
			// The upgrade case with a configured bundle: still no pod template change.
			name:             "same hf uri on a pod without the bundle, with a configured bundle",
			curr:             liveInit(sameArgs),
			configuredBundle: "my-ca-bundle",
			want:             "",
		},
	}
	for saName, sa := range storageServiceAccounts {
		for _, tt := range tests {
			t.Run(saName+"/"+tt.name, func(t *testing.T) {
				t.Parallel()
				config := *storageConfig
				config.CaBundleConfigMapName = tt.configuredBundle
				podSpec := &corev1.PodSpec{Containers: []corev1.Container{{Name: "main"}}}
				require.NoError(t, r.attachHubModelArtifact(t.Context(), sa, llmSvc, modelUri, tt.curr, podSpec, &config, credentialConfig, "main", constants.DefaultModelLocalMountPath))

				initContainer := utils.GetInitContainerWithName(podSpec, constants.StorageInitializerContainerName)
				require.NotNil(t, initContainer)
				if tt.want == "" {
					require.Empty(t, caBundleConfigMaps(podSpec))
					require.Empty(t, caBundleEnv(initContainer))
					return
				}
				require.Equal(t, []string{tt.want}, caBundleConfigMaps(podSpec))
				require.Equal(t, tt.want, caBundleEnv(initContainer))
				// These downloads had no bundle before, so its ConfigMap may be missing.
				require.True(t, caBundleOptional(podSpec))
			})
		}
	}
}

// The ODH credentials config points S3 connections at the same ConfigMap as the
// platform default, so an hf:// service whose service account carries one takes the
// configured-bundle path.
func TestAttachHfModelArtifactCABundleWithS3Connection(t *testing.T) {
	t.Parallel()

	secret := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: "s3-connection", Namespace: "default"},
		Data:       map[string][]byte{s3.AWSAccessKeyId: []byte("id"), s3.AWSSecretAccessKey: []byte("key")},
	}
	sa := &corev1.ServiceAccount{
		ObjectMeta: metav1.ObjectMeta{Name: "default", Namespace: "default"},
		Secrets:    []corev1.ObjectReference{{Name: secret.Name}},
	}
	r := &LLMISVCReconciler{Client: selectorTestClient(t), Clientset: k8sfake.NewSimpleClientset(secret)}
	llmSvc := &v1alpha2.LLMInferenceService{ObjectMeta: metav1.ObjectMeta{Name: "opt-125m", Namespace: "default"}}
	storageConfig := &kserveTypes.StorageInitializerConfig{Image: "kserve/storage-initializer:test", CpuRequest: "100m", CpuLimit: "1", MemoryRequest: "200Mi", MemoryLimit: "1Gi"}
	credentialConfig := &credentials.CredentialConfig{S3: s3.S3Config{
		S3AccessKeyIDName:     s3.AWSAccessKeyId,
		S3SecretAccessKeyName: s3.AWSSecretAccessKey,
		S3CABundleConfigMap:   constants.ODHKServeCustomCABundleConfigMapName,
		S3CABundle:            constants.DefaultCaBundleVolumeMountPath + "/" + constants.DefaultCaBundleFileName,
	}}
	modelUri := "hf://facebook/opt-125m"

	tests := []struct {
		name string
		curr corev1.PodSpec
		want []string
	}{
		{
			name: "new service",
			curr: corev1.PodSpec{},
			want: []string{constants.ODHKServeCustomCABundleConfigMapName},
		},
		{
			// The upgrade case: the pod template of a running service must not change.
			name: "same hf uri on a pod without the bundle",
			curr: corev1.PodSpec{InitContainers: []corev1.Container{{
				Name:  constants.StorageInitializerContainerName,
				Image: storageConfig.Image,
				Args:  []string{modelUri, constants.DefaultModelLocalMountPath},
			}}},
			want: nil,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			podSpec := &corev1.PodSpec{Containers: []corev1.Container{{Name: "main"}}}
			require.NoError(t, r.attachHubModelArtifact(t.Context(), sa, llmSvc, modelUri, tt.curr, podSpec, storageConfig, credentialConfig, "main", constants.DefaultModelLocalMountPath))

			initContainer := utils.GetInitContainerWithName(podSpec, constants.StorageInitializerContainerName)
			require.NotNil(t, initContainer)
			s3Bundle, _ := utils.GetEnvVarValue(initContainer.Env, s3.AWSCABundleConfigMap)
			require.Equal(t, constants.ODHKServeCustomCABundleConfigMapName, s3Bundle)

			require.Equal(t, tt.want, caBundleConfigMaps(podSpec))
			if len(tt.want) == 0 {
				return
			}
			// A namespace without the ConfigMap must still start the pod.
			require.True(t, caBundleOptional(podSpec))
		})
	}
}

// A storage-initializer override that already mounts something at the bundle path
// keeps that mount. Kubernetes rejects a pod spec with two mounts at one path.
func TestAttachHfModelArtifactKeepsUserMountAtCABundlePath(t *testing.T) {
	t.Parallel()

	secret := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: "s3-connection", Namespace: "default"},
		Data:       map[string][]byte{s3.AWSAccessKeyId: []byte("id"), s3.AWSSecretAccessKey: []byte("key")},
	}
	plainSA := &corev1.ServiceAccount{ObjectMeta: metav1.ObjectMeta{Name: "default", Namespace: "default"}}
	s3SA := plainSA.DeepCopy()
	s3SA.Secrets = []corev1.ObjectReference{{Name: secret.Name}}
	s3CABundleDir := "/etc/ssl/s3-certs"

	r := &LLMISVCReconciler{Client: selectorTestClient(t), Clientset: k8sfake.NewSimpleClientset(secret)}
	llmSvc := &v1alpha2.LLMInferenceService{ObjectMeta: metav1.ObjectMeta{Name: "opt-125m", Namespace: "default"}}
	storageConfig := kserveTypes.StorageInitializerConfig{Image: "kserve/storage-initializer:test", CpuRequest: "100m", CpuLimit: "1", MemoryRequest: "200Mi", MemoryLimit: "1Gi"}
	credentialConfig := &credentials.CredentialConfig{S3: s3.S3Config{
		S3AccessKeyIDName:     s3.AWSAccessKeyId,
		S3SecretAccessKeyName: s3.AWSSecretAccessKey,
		S3CABundleConfigMap:   constants.ODHKServeCustomCABundleConfigMapName,
		S3CABundle:            s3CABundleDir + "/" + constants.DefaultCaBundleFileName,
	}}

	tests := []struct {
		name             string
		sa               *corev1.ServiceAccount
		configuredBundle string
		userMountPath    string
		// want is the ConfigMap mounted as the CA bundle, or nil for none.
		want []string
	}{
		{
			name:             "configured bundle, user mount at its path",
			sa:               plainSA,
			configuredBundle: "my-ca-bundle",
			userMountPath:    constants.DefaultCaBundleVolumeMountPath,
			want:             nil,
		},
		{
			// The S3 credentials move the bundle path to the directory of AWS_CA_BUNDLE.
			name:          "s3 connection, user mount at its path",
			sa:            s3SA,
			userMountPath: s3CABundleDir,
			want:          nil,
		},
		{
			name:          "platform default, user mount at its path",
			sa:            plainSA,
			userMountPath: constants.DefaultCaBundleVolumeMountPath,
			want:          nil,
		},
		{
			name:             "configured bundle, user mount elsewhere",
			sa:               plainSA,
			configuredBundle: "my-ca-bundle",
			userMountPath:    "/private-certs",
			want:             []string{constants.DefaultGlobalCaBundleConfigMapName},
		},
		{
			name:          "s3 connection, user mount elsewhere",
			sa:            s3SA,
			userMountPath: constants.DefaultCaBundleVolumeMountPath,
			want:          []string{constants.ODHKServeCustomCABundleConfigMapName},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			config := storageConfig
			config.CaBundleConfigMapName = tt.configuredBundle
			userMount := corev1.VolumeMount{Name: "user-ca", MountPath: tt.userMountPath, ReadOnly: true}
			podSpec := &corev1.PodSpec{
				Containers:     []corev1.Container{{Name: "main"}},
				InitContainers: []corev1.Container{{Name: constants.StorageInitializerContainerName, VolumeMounts: []corev1.VolumeMount{userMount}}},
				Volumes:        []corev1.Volume{{Name: userMount.Name, VolumeSource: corev1.VolumeSource{ConfigMap: &corev1.ConfigMapVolumeSource{LocalObjectReference: corev1.LocalObjectReference{Name: "user-ca"}}}}},
			}
			require.NoError(t, r.attachHubModelArtifact(t.Context(), tt.sa, llmSvc, "hf://facebook/opt-125m", corev1.PodSpec{}, podSpec, &config, credentialConfig, "main", constants.DefaultModelLocalMountPath))

			initContainer := utils.GetInitContainerWithName(podSpec, constants.StorageInitializerContainerName)
			require.NotNil(t, initContainer)
			require.Contains(t, initContainer.VolumeMounts, userMount)
			paths := map[string]int{}
			for _, mount := range initContainer.VolumeMounts {
				paths[mount.MountPath]++
			}
			for path, count := range paths {
				require.Equalf(t, 1, count, "%d mounts at %s", count, path)
			}
			require.Equal(t, tt.want, caBundleConfigMaps(podSpec))
		})
	}
}

// The bundle is mounted in the directory of AWS_CA_BUNDLE. Without an absolute
// directory below the root, the mount would cover the container's root filesystem.
func TestAttachHfModelArtifactUnusableCABundlePath(t *testing.T) {
	t.Parallel()

	sa := storageServiceAccounts["service account found"]
	r := &LLMISVCReconciler{Client: selectorTestClient(t), Clientset: k8sfake.NewSimpleClientset()}
	llmSvc := &v1alpha2.LLMInferenceService{ObjectMeta: metav1.ObjectMeta{Name: "opt-125m", Namespace: "default"}}
	storageConfig := &kserveTypes.StorageInitializerConfig{Image: "kserve/storage-initializer:test", CpuRequest: "100m", CpuLimit: "1", MemoryRequest: "200Mi", MemoryLimit: "1Gi", CaBundleConfigMapName: "my-ca-bundle"}

	tests := []struct {
		name        string
		awsCABundle corev1.EnvVar
		want        []corev1.VolumeMount
	}{
		{
			name: "valueFrom",
			awsCABundle: corev1.EnvVar{Name: s3.AWSCABundle, ValueFrom: &corev1.EnvVarSource{
				SecretKeyRef: &corev1.SecretKeySelector{LocalObjectReference: corev1.LocalObjectReference{Name: "aws"}, Key: "ca-path"},
			}},
			want: nil,
		},
		{
			name:        "relative path",
			awsCABundle: corev1.EnvVar{Name: s3.AWSCABundle, Value: "ca.crt"},
			want:        nil,
		},
		{
			name:        "file in the root directory",
			awsCABundle: corev1.EnvVar{Name: s3.AWSCABundle, Value: "/ca.crt"},
			want:        nil,
		},
		{
			name:        "absolute path",
			awsCABundle: corev1.EnvVar{Name: s3.AWSCABundle, Value: "/etc/ssl/aws-certs/ca.crt"},
			want:        []corev1.VolumeMount{{Name: CaBundleVolumeName, MountPath: "/etc/ssl/aws-certs", ReadOnly: true}},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			podSpec := &corev1.PodSpec{
				Containers:     []corev1.Container{{Name: "main"}},
				InitContainers: []corev1.Container{{Name: constants.StorageInitializerContainerName, Env: []corev1.EnvVar{tt.awsCABundle}}},
			}
			require.NoError(t, r.attachHubModelArtifact(t.Context(), sa, llmSvc, "hf://facebook/opt-125m", corev1.PodSpec{}, podSpec, storageConfig, &credentials.CredentialConfig{}, "main", constants.DefaultModelLocalMountPath))

			initContainer := utils.GetInitContainerWithName(podSpec, constants.StorageInitializerContainerName)
			require.NotNil(t, initContainer)
			require.Contains(t, initContainer.Env, tt.awsCABundle)
			var mounts []corev1.VolumeMount
			for _, mount := range initContainer.VolumeMounts {
				if mount.Name == CaBundleVolumeName {
					mounts = append(mounts, mount)
				}
			}
			require.Equal(t, tt.want, mounts)
			require.Len(t, caBundleConfigMaps(podSpec), len(tt.want))
			require.Equal(t, len(tt.want) > 0, caBundleEnv(initContainer) != "")
		})
	}
}

func TestAttachMultiStorageDownloadsDefaultCABundle(t *testing.T) {
	t.Parallel()

	r := &LLMISVCReconciler{Client: selectorTestClient(t), Clientset: k8sfake.NewSimpleClientset()}
	llmSvc := &v1alpha2.LLMInferenceService{ObjectMeta: metav1.ObjectMeta{Name: "opt-125m", Namespace: "default"}}
	baseConfig := kserveTypes.StorageInitializerConfig{Image: "kserve/storage-initializer:test", CpuRequest: "100m", CpuLimit: "1", MemoryRequest: "200Mi", MemoryLimit: "1Gi"}
	credentialConfig := &credentials.CredentialConfig{}

	hfPairs := []storageDownloadPair{
		{uri: "hf://facebook/opt-125m", path: constants.DefaultModelLocalMountPath},
		{uri: "hf://org/lora", path: "/mnt/models/lora/a"},
	}
	hfArgs := []string{"hf://facebook/opt-125m", constants.DefaultModelLocalMountPath, "hf://org/lora", "/mnt/models/lora/a"}
	mixedPairs := []storageDownloadPair{
		{uri: "hf://facebook/opt-125m", path: constants.DefaultModelLocalMountPath},
		{uri: "s3://bucket/lora", path: "/mnt/models/lora/a"},
	}

	liveInit := func(args []string, env ...corev1.EnvVar) corev1.PodSpec {
		spec := corev1.PodSpec{InitContainers: []corev1.Container{{
			Name:  constants.StorageInitializerContainerName,
			Image: baseConfig.Image,
			Args:  args,
			Env:   env,
		}}}
		if len(env) > 0 {
			spec.InitContainers[0].VolumeMounts = []corev1.VolumeMount{caBundleMount}
		}
		return spec
	}

	tests := []struct {
		name             string
		curr             corev1.PodSpec
		pairs            []storageDownloadPair
		configuredBundle string
		want             []string
	}{
		{
			name:  "new service with hf downloads",
			curr:  corev1.PodSpec{},
			pairs: hfPairs,
			want:  []string{constants.ODHKServeCustomCABundleConfigMapName},
		},
		{
			name:  "adapter added to a pod without the bundle",
			curr:  liveInit([]string{"hf://facebook/opt-125m", constants.DefaultModelLocalMountPath}),
			pairs: hfPairs,
			want:  []string{constants.ODHKServeCustomCABundleConfigMapName},
		},
		{
			name:  "same downloads on a pod that already has the bundle",
			curr:  liveInit(hfArgs, odhCABundleEnv),
			pairs: hfPairs,
			want:  []string{constants.ODHKServeCustomCABundleConfigMapName},
		},
		{
			// The upgrade case: the pod template of a running service must not change.
			name:  "same downloads on a pod without the bundle",
			curr:  liveInit(hfArgs),
			pairs: hfPairs,
			want:  nil,
		},
		{
			name:  "new service with an s3 download",
			curr:  corev1.PodSpec{},
			pairs: mixedPairs,
			want:  nil,
		},
		{
			// An explicitly configured bundle is mounted once, by the upstream path.
			name:             "new service with a configured bundle",
			curr:             corev1.PodSpec{},
			pairs:            hfPairs,
			configuredBundle: "my-ca-bundle",
			want:             []string{constants.DefaultGlobalCaBundleConfigMapName},
		},
	}
	for saName, sa := range storageServiceAccounts {
		for _, tt := range tests {
			t.Run(saName+"/"+tt.name, func(t *testing.T) {
				t.Parallel()
				storageConfig := baseConfig
				storageConfig.CaBundleConfigMapName = tt.configuredBundle
				podSpec := &corev1.PodSpec{Containers: []corev1.Container{{Name: "main"}}}
				require.NoError(t, r.attachMultiStorageDownloads(t.Context(), sa, llmSvc, tt.curr, podSpec, &storageConfig, credentialConfig, "main", tt.pairs))

				initContainer := utils.GetInitContainerWithName(podSpec, constants.StorageInitializerContainerName)
				require.NotNil(t, initContainer)
				require.Equal(t, tt.want, caBundleConfigMaps(podSpec))
				if len(tt.want) == 0 {
					require.Empty(t, caBundleEnv(initContainer))
					return
				}
				require.Equal(t, tt.want[0], caBundleEnv(initContainer))
			})
		}
	}
}
