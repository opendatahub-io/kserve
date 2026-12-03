package fixture

import (
	"context"
	"os"
	"path/filepath"
	"time"

	"github.com/onsi/ginkgo/v2"
	"github.com/onsi/gomega"
	securityv1 "github.com/openshift/api/security/v1"
	corev1 "k8s.io/api/core/v1"
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	utilruntime "k8s.io/apimachinery/pkg/util/runtime"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/cache"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/envtest"
	logf "sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/log/zap"
	metricsserver "sigs.k8s.io/controller-runtime/pkg/metrics/server"

	"github.com/opendatahub-io/odh-platform-utilities/pkg/cluster"

	platformv1alpha1 "github.com/opendatahub-io/kserve-module/pkg/apis/v1alpha1"
	"github.com/opendatahub-io/kserve-module/pkg/kservemodule"
)

type TestEnv struct {
	Client     client.Client
	Reconciler *kservemodule.KserveModuleReconciler
	Cache      cache.Cache
}

func SetupTestEnv(ctx context.Context) *TestEnv {
	logf.SetLogger(zap.New(zap.WriteTo(ginkgo.GinkgoWriter), zap.UseDevMode(true)))
	gomega.SetDefaultEventuallyTimeout(30 * time.Second)
	gomega.SetDefaultEventuallyPollingInterval(250 * time.Millisecond)

	scheme := runtime.NewScheme()
	utilruntime.Must(clientgoscheme.AddToScheme(scheme))
	utilruntime.Must(platformv1alpha1.AddToScheme(scheme))
	utilruntime.Must(apiextensionsv1.AddToScheme(scheme))
	utilruntime.Must(securityv1.AddToScheme(scheme))

	env := &envtest.Environment{
		CRDDirectoryPaths:     []string{filepath.Join(ProjectRoot(), "config", "crd")},
		ErrorIfCRDPathMissing: true,
		Scheme:                scheme,
	}

	cfg, err := env.Start()
	gomega.Expect(err).NotTo(gomega.HaveOccurred())

	cli, err := client.New(cfg, client.Options{Scheme: scheme})
	gomega.Expect(err).NotTo(gomega.HaveOccurred())

	opts := ctrl.Options{
		Scheme:         scheme,
		Metrics:        metricsserver.Options{BindAddress: "0"},
		LeaderElection: false,
	}
	kservemodule.ConfigureCache(&opts)
	mgr, err := ctrl.NewManager(cfg, opts)
	gomega.Expect(err).NotTo(gomega.HaveOccurred())

	CreateCRD(ctx, cli, "operators.coreos.com", "v1alpha1", "Subscription", apiextensionsv1.NamespaceScoped)
	CreateCRD(ctx, cli, "olm.operatorframework.io", "v1", "ClusterExtension", apiextensionsv1.ClusterScoped)
	CreateCRD(ctx, cli, "serving.kserve.io", "v1alpha1", "ClusterServingRuntime", apiextensionsv1.ClusterScoped)

	workDir := ginkgo.GinkgoT().TempDir()
	WriteMinimalManifests(workDir)

	// Default to the real deployer so tests assert actual cluster state. Each
	// Ordered context sets the deployer it needs in its BeforeAll (real or mock),
	// so this default only applies to deployer-agnostic specs. See fixture/doc.go.
	reconciler := &kservemodule.KserveModuleReconciler{
		Client:                mgr.GetClient(),
		Scheme:                mgr.GetScheme(),
		ManifestsTemplatePath: workDir,
		Deployer:              kservemodule.NewDeployer(),
	}
	reconciler.SetWorkDir(workDir)
	reconciler.SetClusterType(cluster.ClusterTypeOpenShift)
	gomega.Expect(reconciler.SetupWithManager(mgr)).To(gomega.Succeed())

	ns := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "opendatahub"}}
	gomega.Expect(cli.Create(ctx, ns)).To(gomega.Succeed())

	mgrCtx, mgrCancel := context.WithCancel(ctx)
	go func() {
		defer ginkgo.GinkgoRecover()
		gomega.Expect(mgr.Start(mgrCtx)).To(gomega.Succeed())
	}()

	ginkgo.DeferCleanup(func() {
		mgrCancel()
		gomega.Expect(env.Stop()).To(gomega.Succeed())
	})

	return &TestEnv{
		Client:     cli,
		Reconciler: reconciler,
		Cache:      mgr.GetCache(),
	}
}

// WriteMinimalManifests creates minimal kustomize trees for both OCP and XKS paths.
func WriteMinimalManifests(workDir string) {
	kserveManifest := `apiVersion: v1
kind: ConfigMap
metadata:
  name: inferenceservice-config
  namespace: opendatahub
data:
  confidentialBareMetal: '{"luksResourceId":"kbs:///default/kserve-luks-password/key","initData":""}'
  ingress: "{}"
  service: "{}"
  oauthProxy: '{"image":"registry.example.com/oauth-proxy:latest","memoryRequest":"64Mi","memoryLimit":"128Mi","cpuRequest":"100m","cpuLimit":"200m"}'
---
apiVersion: v1
kind: Secret
metadata:
  name: kserve-webhook-server-secret
data:
  value: ZXhwZWN0ZWQ=
`
	modelCtrlManifest := `apiVersion: v1
kind: ConfigMap
metadata:
  name: odh-model-controller-config
  namespace: opendatahub
data:
  enabled: "true"
---
apiVersion: serving.kserve.io/v1alpha1
kind: ClusterServingRuntime
metadata:
  name: csr-kserve-vllm-cuda
spec:
  supportedModelFormats:
  - name: vllm
`
	// WVA carries a CRD next to the Deployment so the CRD-preservation test
	// can check defaultCleanup skips it when WVA is Removed.
	wvaManifest := `apiVersion: apps/v1
kind: Deployment
metadata:
  name: workload-variant-autoscaler-controller-manager
  namespace: opendatahub
spec:
  selector:
    matchLabels:
      control-plane: workload-variant-autoscaler-controller-manager
  template:
    metadata:
      labels:
        control-plane: workload-variant-autoscaler-controller-manager
    spec:
      containers:
      - name: manager
        image: ghcr.io/llm-d/llm-d-workload-variant-autoscaler:latest
---
apiVersion: apiextensions.k8s.io/v1
kind: CustomResourceDefinition
metadata:
  name: wvatestresources.test.kserve.io
spec:
  group: test.kserve.io
  scope: Namespaced
  names:
    plural: wvatestresources
    kind: WVATestResource
  versions:
  - name: v1
    served: true
    storage: true
    schema:
      openAPIV3Schema:
        type: object
`
	modelExpressManifest := `apiVersion: apps/v1
kind: Deployment
metadata:
  name: modelexpress-operator
  namespace: opendatahub
spec:
  selector:
    matchLabels:
      app.kubernetes.io/name: modelexpress-operator
  template:
    metadata:
      labels:
        app.kubernetes.io/name: modelexpress-operator
    spec:
      containers:
      - name: operator
        image: quay.io/opendatahub/odh-modelexpress-operator:latest
---
apiVersion: apiextensions.k8s.io/v1
kind: CustomResourceDefinition
metadata:
  name: modelexpressservers.modelexpress.opendatahub.io
spec:
  group: modelexpress.opendatahub.io
  scope: Namespaced
  names:
    plural: modelexpressservers
    singular: modelexpressserver
    kind: ModelExpressServer
    listKind: ModelExpressServerList
  versions:
  - name: v1alpha1
    served: true
    storage: true
    schema:
      openAPIV3Schema:
        type: object
        x-kubernetes-preserve-unknown-fields: true
`
	observabilityManifest := `apiVersion: perses.dev/v1alpha2
kind: PersesDashboard
metadata:
  name: dashboard-2-llm-d-traffic-admin
spec:
  config:
    display:
      name: LLM Traffic
    duration: 1h
    panels: {}
    layouts: []
`
	consoleDashboardsManifest := `apiVersion: v1
kind: ConfigMap
metadata:
  name: model-serving-llms-cluster-health
data:
  model-serving-llms-cluster-health-odc.json: "{}"
`
	writeKustomizeDir(filepath.Join(workDir, kservemodule.KserveComponentName, kservemodule.KserveManifestSourcePath), kserveManifest)
	writeKustomizeDir(filepath.Join(workDir, kservemodule.KserveComponentName, kservemodule.KserveManifestSourcePathXKS), kserveManifest)
	writeKustomizeDir(filepath.Join(workDir, kservemodule.KserveComponentName, kservemodule.ObservabilityManifestSourcePath), observabilityManifest)
	writeKustomizeDir(filepath.Join(workDir, kservemodule.KserveComponentName, kservemodule.ConsoleDashboardsManifestSourcePath), consoleDashboardsManifest)
	writeKustomizeDir(filepath.Join(workDir, kservemodule.OdhModelControllerComponentName, kservemodule.ModelControllerSourcePath), modelCtrlManifest)
	writeKustomizeDir(filepath.Join(workDir, kservemodule.OdhModelControllerComponentName, kservemodule.ModelControllerSourcePathXKS), modelCtrlManifest)
	writeKustomizeDir(filepath.Join(workDir, kservemodule.WVAComponentName, kservemodule.WVAManifestSourcePathOCP), wvaManifest)
	writeKustomizeDir(filepath.Join(workDir, kservemodule.ModelExpressComponentName, kservemodule.ModelExpressManifestSourcePath), modelExpressManifest)
	writeKustomizeDir(filepath.Join(workDir, kservemodule.ModelExpressComponentName, kservemodule.ModelExpressManifestSourcePathXKS), modelExpressManifest)
}

func writeKustomizeDir(dir, manifest string) {
	gomega.Expect(os.MkdirAll(dir, 0o755)).To(gomega.Succeed())

	kustomization := `apiVersion: kustomize.config.k8s.io/v1beta1
kind: Kustomization
resources:
- resource.yaml
`
	gomega.Expect(os.WriteFile(filepath.Join(dir, "kustomization.yaml"), []byte(kustomization), 0o644)).To(gomega.Succeed())
	gomega.Expect(os.WriteFile(filepath.Join(dir, "resource.yaml"), []byte(manifest), 0o644)).To(gomega.Succeed())
}
