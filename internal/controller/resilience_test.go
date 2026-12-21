package controller

import (
	"context"
	"errors"
	"testing"

	helm "github.com/fluxcd/helm-controller/api/v2"
	kust "github.com/fluxcd/kustomize-controller/api/v1"
	source "github.com/fluxcd/source-controller/api/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	api "github.com/jaredpricedev/flux-promotion-controller/api/v1alpha1"
)

// A cluster whose reads can be made to fail, as during a network partition.
func flakyCluster(t *testing.T, down *bool) client.Client {
	return fake.NewClientBuilder().WithScheme(testScheme(t)).
		WithStatusSubresource(&api.PromotionPolicy{}, &api.Promotion{}, &source.OCIRepository{}, &kust.Kustomization{}, &helm.HelmRelease{}).
		WithInterceptorFuncs(interceptor.Funcs{Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
			if *down {
				return errors.New("connection refused")
			}
			return c.Get(ctx, key, obj, opts...)
		}}).Build()
}

func TestSourceReadFailureKeepsSoak(t *testing.T) {
	down := false
	l := newLab(t, fakeCluster(t), flakyCluster(t, &down), "Automatic")
	l.tick(0, "Soaking")
	since := l.policy().Status.HealthySince
	l.tick(15, "Soaking")
	down = true
	l.tick(15, "Waiting")
	if got := l.policy().Status.HealthySince; got == nil || !got.Equal(since) {
		t.Fatalf("one failed read discarded the soak: %v", got)
	}
	down = false
	l.tick(15, "Prepared") // 45s since the soak began, 30s since the last good sample
	l.assertPin(old)
}

func TestLongSourceOutageRestartsSoak(t *testing.T) {
	down := false
	l := newLab(t, fakeCluster(t), flakyCluster(t, &down), "Automatic")
	l.tick(0, "Soaking")
	down = true
	for range 4 {
		l.tick(15, "Waiting")
	}
	down = false
	l.tick(15, "Soaking") // 75s without a sample is not healthy time
	l.tick(15, "Soaking")
	l.tick(15, "Prepared")
}

func TestOutagePastDeadlineKeepsHealthyRelease(t *testing.T) {
	l := newLab(t, fakeCluster(t), fakeCluster(t), "Automatic")
	l.prepare()
	l.tick(1, "Verifying")
	l.apply(next)
	l.tick(120, "Verifying") // controller was down for twice the timeout
	l.assertPin(next)
	l.tick(15, "Verified")
}

func TestUnhealthyAfterDeadlineRollsBack(t *testing.T) {
	l := newLab(t, fakeCluster(t), fakeCluster(t), "Automatic")
	l.prepare()
	l.tick(1, "Verifying")
	l.apply(next)
	l.tick(120, "Verifying")
	hr := new(helm.HelmRelease)
	check(t, l.local.Get(l.ctx, key(live), hr))
	hr.Status.Conditions[0].Status = "False"
	check(t, l.local.Status().Update(l.ctx, hr))
	l.tick(5, "RollingBack")
}

func TestDeletedPromotionReleasesPolicy(t *testing.T) {
	l := newLab(t, fakeCluster(t), fakeCluster(t), "Automatic")
	l.prepare()
	l.tick(1, "Verifying")
	run := &api.Promotion{}
	check(t, l.local.Get(l.ctx, key(l.policy().Status.ActivePromotion), run))
	check(t, l.local.Delete(l.ctx, run))
	l.tick(15, "Failed")
	if active := l.policy().Status.ActivePromotion; active != "" {
		t.Fatalf("policy still bound to deleted record %s", active)
	}
	l.assertPin(next) // never overwritten without a recorded rollback digest
	l.apply(next)
	l.tick(15, "Current")
}
