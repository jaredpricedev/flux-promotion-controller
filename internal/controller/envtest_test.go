package controller

import (
	"os"
	"testing"

	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/envtest"

	api "github.com/jaredpricedev/flux-promotion-controller/api/v1alpha1"
)

// Exercise the generated CRDs, status subresources and guarded JSON patches
// against a real API server. Flux status is supplied by the fixture.
func TestKubernetesAPI(t *testing.T) {
	dir := os.Getenv("FLUX_CRD_DIR")
	if dir == "" {
		t.Skip("use make integration with KUBEBUILDER_ASSETS set")
	}
	e := envtest.Environment{CRDDirectoryPaths: []string{"../../charts/flux-promotion-controller/crds", dir}, ErrorIfCRDPathMissing: true}
	cfg, err := e.Start()
	check(t, err)
	t.Cleanup(func() { check(t, e.Stop()) })
	c, err := client.New(cfg, client.Options{Scheme: testScheme(t)})
	check(t, err)
	l := newLab(t, c, c, "Automatic")
	testHappy(t, l)
	runs := new(api.PromotionList)
	check(t, c.List(t.Context(), runs))
	if len(runs.Items) != 1 {
		t.Fatal("expected exactly one promotion")
	}
	run := &runs.Items[0]
	run.Spec.Digest = other
	if err := c.Update(t.Context(), run); err == nil {
		t.Fatal("API server allowed changing the approved digest")
	}
}
