//go:build integration

package integration_test

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/actions-gateway/github-actions-gateway/agc/internal/controller"
	apiv2 "github.com/actions-gateway/github-actions-gateway/api/v2"
	"github.com/actions-gateway/github-actions-gateway/scaleset/scalesettest"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	nodev1 "k8s.io/api/node/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/yaml"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// templateLibraryDir is the shipped runner template library, reached through a
// testdata/ symlink so the read resolves inside this module root and go keeps it
// as a test-cache input.
const templateLibraryDir = "testdata/templates"

func readLibraryTemplate(t *testing.T, path string) *apiv2.ClusterRunnerTemplate {
	t.Helper()
	raw, err := os.ReadFile(path)
	require.NoError(t, err)
	var crt apiv2.ClusterRunnerTemplate
	require.NoError(t, yaml.NewYAMLOrJSONDecoder(strings.NewReader(string(raw)), 4096).Decode(&crt))
	return &crt
}

// TestTemplateLibrary_Admitted applies every shipped library entry to a real
// apiserver. The library's admission rule is that only what CI exercises may ship,
// because a golden template is an implicit claim that it works. The dogfood e2e lane
// runs real jobs on every entry but `plain`, on demand; this is the part that runs for
// every entry on every integration run.
//
// A real apiserver settles what reading the YAML cannot: the CRD's structural schema
// and the RunnerTemplateSpec CEL guardrails, which reject a template that sets a
// reserved pod field (serviceAccountName, hostPID, hostNetwork, hostIPC, or
// automountServiceAccountToken enabled) or a name over the 52-character templateRef
// budget. A library entry that trips one is unappliable, not silently rewritten.
func TestTemplateLibrary_Admitted(t *testing.T) {
	paths, err := filepath.Glob(filepath.Join(templateLibraryDir, "*", "template.yaml"))
	require.NoError(t, err)
	// An empty glob admits every entry vacuously, which reads exactly like a
	// pass. The library ships four entries; require the floor rather than the
	// exact count, so adding one does not fail here for the wrong reason.
	require.GreaterOrEqualf(t, len(paths), 4, "found %d templates under %s; the glob is not reaching the library", len(paths), templateLibraryDir)

	for _, path := range paths {
		entry := filepath.Base(filepath.Dir(path))
		t.Run(entry, func(t *testing.T) {
			crt := readLibraryTemplate(t, path)
			require.Equal(t, "ClusterRunnerTemplate", crt.Kind)
			require.Equal(t, entry, crt.Name, "the directory name is what templateRef points at")

			require.NoError(t, k8sClient.Create(ctx, crt), "the apiserver rejected shipped library entry %q", entry)
			t.Cleanup(func() {
				_ = k8sClient.Delete(context.Background(), crt)
			})

			// Round-trip it back: a create the apiserver accepted but pruned
			// fields out of would still pass the line above.
			var got apiv2.ClusterRunnerTemplate
			require.NoError(t, k8sClient.Get(ctx, client.ObjectKeyFromObject(crt), &got))
			require.Len(t, got.Spec.PodTemplate.Spec.Containers, len(crt.Spec.PodTemplate.Spec.Containers))
			require.Len(t, got.Spec.PodTemplate.Spec.InitContainers, len(crt.Spec.PodTemplate.Spec.InitContainers))
		})
	}
}

// TestTemplateLibrary_KataPlainWorkerAdmittedUnderPSA provisions a worker from the
// shipped kata-plain entry into a namespace enforcing each Pod Security level the
// entry is documented to run under, and asserts the gap-fill reached it. kata-dind's
// pod shape is refused first, which shows the namespace enforces.
func TestTemplateLibrary_KataPlainWorkerAdmittedUnderPSA(t *testing.T) {
	rc := &nodev1.RuntimeClass{ObjectMeta: metav1.ObjectMeta{Name: "kata"}, Handler: "kata-qemu"}
	require.NoError(t, k8sClient.Create(ctx, rc))
	t.Cleanup(func() { _ = k8sClient.Delete(context.Background(), rc) })

	crt := readLibraryTemplate(t, filepath.Join(templateLibraryDir, "kata-plain", "template.yaml"))
	require.NoError(t, k8sClient.Create(ctx, crt))
	t.Cleanup(func() { _ = k8sClient.Delete(context.Background(), crt) })
	dind := readLibraryTemplate(t, filepath.Join(templateLibraryDir, "kata-dind", "template.yaml"))

	for _, profile := range []string{"baseline", "restricted"} {
		t.Run(profile, func(t *testing.T) {
			ns := "v2-kata-plain-" + profile
			require.NoError(t, k8sClient.Create(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{
				Name:   ns,
				Labels: map[string]string{"pod-security.kubernetes.io/enforce": profile},
			}}))
			t.Cleanup(func() {
				_ = k8sClient.Delete(context.Background(), &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: ns}})
			})

			refused := &corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{Name: "psa-probe", Namespace: ns},
				Spec:       *dind.Spec.PodTemplate.Spec.DeepCopy(),
			}
			refused.Spec.Containers[0].Image = "runner:test"
			err := k8sClient.Create(ctx, refused)
			require.True(t, apierrors.IsForbidden(err), "the namespace must enforce PodSecurity %s; got: %v", profile, err)
			require.ErrorContains(t, err, "violates PodSecurity")

			set := "kata-plain-" + profile
			rs := newRunnerSet(set, ns, "gw")
			rs.Spec.TemplateRef = &apiv2.ObjectRef{Kind: "ClusterRunnerTemplate", Name: crt.Name}
			createV2SetFixture(t, ns, rs)
			srv := scalesettest.New()
			t.Cleanup(srv.Close)
			startRunnerSetReconcilerOn(t, srv, func(r *controller.RunnerSetReconciler) {
				r.Provisioner.SecurityProfile = profile
			})
			require.True(t, enqueueScaleSetJob(srv, set, 15*time.Second), "a session for %s should register", set)

			pod := waitForSetWorkerPod(t, ns, set)
			assert.Equal(t, ptr.To("kata"), pod.Spec.RuntimeClassName)
			require.NotNil(t, pod.Spec.SecurityContext)
			assert.Equal(t, ptr.To(true), pod.Spec.SecurityContext.RunAsNonRoot)
			assert.NotNil(t, pod.Spec.SecurityContext.RunAsUser, "kubelet cannot check runAsNonRoot against the image's named user")
			require.NotNil(t, pod.Spec.SecurityContext.SeccompProfile)
			assert.Equal(t, corev1.SeccompProfileTypeRuntimeDefault, pod.Spec.SecurityContext.SeccompProfile.Type)
		})
	}
}
