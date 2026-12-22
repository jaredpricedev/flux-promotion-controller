package controller

import (
	"context"
	"errors"
	"testing"
	"time"

	helm "github.com/fluxcd/helm-controller/api/v2"
	kust "github.com/fluxcd/kustomize-controller/api/v1"
	source "github.com/fluxcd/source-controller/api/v1"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	api "github.com/jaredpricedev/flux-promotion-controller/api/v1alpha1"
)

// A cluster whose reads can be made to fail, as during a network partition.
func flakyCluster(t *testing.T, down *bool) client.Client {
	return failingReads(t, func(client.Object) bool { return *down })
}

// A cluster where only the HelmReleases become unreadable, as when a release
// adds a namespace the controller has no Role in.
func flakyConsumers(t *testing.T, down *bool) client.Client {
	return failingReads(t, func(o client.Object) bool {
		_, ok := o.(*helm.HelmRelease)
		return ok && *down
	})
}

func failingReads(t *testing.T, fails func(client.Object) bool) client.Client {
	return fake.NewClientBuilder().WithScheme(testScheme(t)).
		WithStatusSubresource(&api.PromotionPolicy{}, &api.Promotion{}, &source.OCIRepository{}, &kust.Kustomization{}, &helm.HelmRelease{}).
		WithInterceptorFuncs(interceptor.Funcs{Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
			if fails(obj) {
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

// Losing read access to the target must not leave an unverified release live.
func TestUnreadableTargetStillTimesOut(t *testing.T) {
	down := false
	local := flakyConsumers(t, &down)
	l := newLab(t, local, fakeCluster(t), "Automatic")
	l.prepare()
	l.tick(1, "Verifying")
	l.apply(next)
	down = true
	l.tick(30, "Verifying")
	l.tick(30, "RollingBack")
	l.tick(1, "Restoring")
	l.assertPin(old)
	l.apply(old)
	l.tick(60, "Failed") // the rollback could not be verified either
}

// One failed read after the deadline is not evidence against a healthy target.
func TestReadFailureAfterDeadlineKeepsHealthyRelease(t *testing.T) {
	down := false
	l := newLab(t, flakyConsumers(t, &down), fakeCluster(t), "Automatic")
	l.prepare()
	l.tick(1, "Verifying")
	l.apply(next)
	l.tick(120, "Verifying")
	down = true
	l.tick(10, "Verifying")
	down = false
	l.tick(10, "Verified")
}

// A partitioned API server costs the client timeout as well as the poll, so a
// missed sample must be retried early enough to stay inside the sampling gap.
func TestSourceTimeoutRetriesWithinSamplingGap(t *testing.T) {
	down := false
	l := newLab(t, fakeCluster(t), flakyCluster(t, &down), "Automatic")
	l.tick(0, "Soaking")
	down = true
	l.now = l.now.Add(poll)
	r := &PromotionPolicyReconciler{Local: l.local, Backup: l.remote, Now: func() time.Time { return l.now }}
	res, err := r.Reconcile(l.ctx, ctrl.Request{NamespacedName: key(live)})
	check(t, err)
	const clientTimeout = 15 * time.Second
	if gap := poll + clientTimeout + res.RequeueAfter; gap >= maxGap {
		t.Fatalf("a single timeout spends the whole sampling gap: %s", gap)
	}
	// Once the soak cannot be saved, stop reporting it and poll normally.
	l.now = l.now.Add(time.Minute)
	res, err = r.Reconcile(l.ctx, ctrl.Request{NamespacedName: key(live)})
	check(t, err)
	if since := l.policy().Status.HealthySince; since != nil || res.RequeueAfter != poll {
		t.Fatalf("stale soak kept since %v, retry in %s", since, res.RequeueAfter)
	}
}
