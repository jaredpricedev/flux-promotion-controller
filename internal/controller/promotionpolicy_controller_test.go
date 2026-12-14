package controller

import (
	"context"
	"strings"
	"testing"
	"time"

	helm "github.com/fluxcd/helm-controller/api/v2"
	kust "github.com/fluxcd/kustomize-controller/api/v1"
	flux "github.com/fluxcd/pkg/apis/meta"
	source "github.com/fluxcd/source-controller/api/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	api "github.com/jaredpricedev/flux-promotion-controller/api/v1alpha1"
)

var (
	old          = "sha256:" + strings.Repeat("a", 64)
	next         = "sha256:" + strings.Repeat("b", 64)
	other        = "sha256:" + strings.Repeat("c", 64)
	backupDigest = "sha256:" + strings.Repeat("d", 64)
	commit       = "main@sha1:" + strings.Repeat("9", 40)
)

const (
	ns        = "default"
	live      = "payments-dev1"
	candidate = "payments-preview"
	backup    = "payments-dev2"
)

func check(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func testScheme(t *testing.T) *runtime.Scheme {
	s := runtime.NewScheme()
	for _, add := range []func(*runtime.Scheme) error{api.AddToScheme, helm.AddToScheme, kust.AddToScheme, source.AddToScheme} {
		check(t, add(s))
	}
	return s
}

func fakeCluster(t *testing.T) client.Client {
	return fake.NewClientBuilder().WithScheme(testScheme(t)).WithStatusSubresource(&api.PromotionPolicy{}, &api.Promotion{}, &source.OCIRepository{}, &kust.Kustomization{}, &helm.HelmRelease{}).Build()
}

type lab struct {
	t             *testing.T
	ctx           context.Context
	local, remote client.Client
	now           time.Time
}

func key(name string) client.ObjectKey { return client.ObjectKey{Namespace: ns, Name: name} }
func healthy(gen int64) []metav1.Condition {
	return []metav1.Condition{{Type: "Ready", Status: "True", ObservedGeneration: gen, Reason: "ReconciliationSucceeded", LastTransitionTime: metav1.Now()}}
}

func newLab(t *testing.T, local, remote client.Client, mode string) *lab {
	l := &lab{t, t.Context(), local, remote, time.Now().UTC().Truncate(time.Second)}
	// Fake clients do not generate UIDs or generations.
	metadata := func(name string) metav1.ObjectMeta {
		m := metav1.ObjectMeta{Name: name, Namespace: ns}
		if _, ok := local.(client.WithWatch); ok {
			m.UID = types.UID(name)
			m.Generation = 1
		}
		return m
	}
	minute := metav1.Duration{Duration: time.Minute}
	for _, item := range []struct {
		c                 client.Client
		name, digest, tag string
	}{
		{local, live, old, "dev1"}, {local, candidate, next, "dev1"}, {remote, backup, backupDigest, "dev2"},
	} {
		c, name := item.c, item.name
		o := &source.OCIRepository{ObjectMeta: metadata(name), Spec: source.OCIRepositorySpec{
			URL: "oci://example.com/payments", Reference: &source.OCIRepositoryRef{Tag: item.tag}, Interval: &minute,
		}}
		rev := item.tag + "@" + item.digest
		if name == live {
			o.Spec.Reference.Digest = item.digest
			rev = item.digest
			o.Annotations = map[string]string{managedKey: "true"}
		}
		check(t, c.Create(l.ctx, o))
		o.Status = source.OCIRepositoryStatus{ObservedGeneration: o.Generation, Conditions: healthy(o.Generation), Artifact: &flux.Artifact{
			Revision: rev, Digest: other, Path: "artifact", URL: "http://source/fixture", LastUpdateTime: metav1.Now(), Metadata: map[string]string{revisionKey: commit},
		}}
		check(t, c.Status().Update(l.ctx, o))
		if name == candidate {
			continue
		}
		k := &kust.Kustomization{ObjectMeta: metadata(name), Spec: kust.KustomizationSpec{Interval: minute, SourceRef: kust.CrossNamespaceSourceReference{Kind: "OCIRepository", Name: name}}}
		check(t, c.Create(l.ctx, k))
		k.Status = kust.KustomizationStatus{ObservedGeneration: k.Generation, Conditions: healthy(k.Generation), LastAppliedRevision: rev, Inventory: &kust.ResourceInventory{Entries: []kust.ResourceRef{{ID: ns + "_" + name + "_helm.toolkit.fluxcd.io_HelmRelease", Version: "v2"}}}}
		check(t, c.Status().Update(l.ctx, k))
		hr := &helm.HelmRelease{ObjectMeta: metadata(name), Spec: helm.HelmReleaseSpec{Interval: minute, ChartRef: &helm.CrossNamespaceSourceReference{Kind: "OCIRepository", Name: "app-chart"}}}
		check(t, c.Create(l.ctx, hr))
		hr.Status.ObservedGeneration = hr.Generation
		hr.Status.Conditions = healthy(hr.Generation)
		check(t, c.Status().Update(l.ctx, hr))
	}
	p := &api.PromotionPolicy{ObjectMeta: metadata(live), Spec: api.PolicySpec{
		Source: backup, Candidate: candidate, SourceKustomizations: []string{backup}, TargetKustomizations: []string{live}, Mode: mode,
		Soak: metav1.Duration{Duration: 30 * time.Second}, HealthyFor: metav1.Duration{Duration: 15 * time.Second}, Timeout: minute,
	}}
	check(t, local.Create(l.ctx, p))
	return l
}

func (l *lab) policy() *api.PromotionPolicy {
	p := new(api.PromotionPolicy)
	check(l.t, l.local.Get(l.ctx, key(live), p))
	return p
}

func (l *lab) tick(seconds int, phase string) {
	l.t.Helper()
	l.now = l.now.Add(time.Duration(seconds) * time.Second)
	// A fresh reconciler each time exercises durable progress across restarts.
	r := &PromotionPolicyReconciler{Local: l.local, Backup: l.remote, Now: func() time.Time { return l.now }}
	_, err := r.Reconcile(l.ctx, ctrl.Request{NamespacedName: key(live)})
	check(l.t, err)
	if got := l.policy().Status; got.Phase != phase {
		l.t.Fatalf("want %s, got %s: %s", phase, got.Phase, got.Message)
	}
}

func (l *lab) get(name string) *source.OCIRepository {
	c := l.local
	if name == backup {
		c = l.remote
	}
	obj, err := repo(l.ctx, c, ns, name)
	check(l.t, err)
	return obj
}

func (l *lab) assertPin(digest string) {
	l.t.Helper()
	o := l.get(live)
	if o.Spec.Reference.Digest != digest || o.Spec.Reference.Tag != "dev1" || o.Spec.Suspend {
		l.t.Fatalf("unexpected live source: %+v", o.Spec)
	}
}

func (l *lab) apply(digest string) {
	o := l.get(live)
	o.Status.ObservedGeneration = o.Generation
	o.Status.Conditions = healthy(o.Generation)
	o.Status.Artifact.Revision = digest
	check(l.t, l.local.Status().Update(l.ctx, o))
	k := new(kust.Kustomization)
	check(l.t, l.local.Get(l.ctx, key(live), k))
	k.Status.LastAppliedRevision = digest
	check(l.t, l.local.Status().Update(l.ctx, k))
}

func (l *lab) prepare() {
	l.tick(0, "Soaking")
	l.tick(30, "Prepared")
	l.assertPin(old)
}

func testHappy(t *testing.T, l *lab) {
	l.prepare()
	name := l.policy().Status.ActivePromotion
	l.tick(1, "Verifying")
	l.assertPin(next)
	l.tick(10, "Verifying") // stale Flux status is not success
	l.apply(next)
	l.tick(5, "Verifying")
	l.tick(15, "Verified")
	l.tick(15, "Current")
	run := new(api.Promotion)
	check(t, l.local.Get(l.ctx, key(name), run))
	if run.Spec.PreviousDigest != old || run.Spec.SourceDigest != backupDigest || run.Spec.Digest != next || run.Status.Phase != "Verified" {
		t.Fatalf("wrong promotion: %+v", run)
	}
}

func TestVerified(t *testing.T) { testHappy(t, newLab(t, fakeCluster(t), fakeCluster(t), "Automatic")) }

func TestRollbackAndBlock(t *testing.T) {
	l := newLab(t, fakeCluster(t), fakeCluster(t), "Automatic")
	l.prepare()
	l.tick(1, "Verifying")
	l.assertPin(next)
	l.tick(60, "RollingBack")
	l.tick(1, "Restoring")
	l.assertPin(old)
	l.apply(old)
	l.tick(10, "Restoring")
	l.tick(15, "RolledBack")
	l.tick(1, "Soaking")
	l.tick(30, "Blocked")
	l.assertPin(old)
}

func TestNoUnapprovedWrites(t *testing.T) {
	for _, mode := range []string{"", "Observe", "Manual"} {
		t.Run(mode, func(t *testing.T) {
			l := newLab(t, fakeCluster(t), fakeCluster(t), mode)
			l.tick(0, "Soaking")
			if mode == "Manual" {
				l.tick(30, "AwaitingApproval")
				p := l.policy()
				p.Spec.ApprovedDigest = backupDigest
				check(t, l.local.Update(l.ctx, p))
				l.tick(10, "AwaitingApproval")
			} else {
				l.tick(30, "Observing")
			}
			l.assertPin(old)
		})
	}
}

func TestRequireHealthyConsumersAndRevision(t *testing.T) {
	l := newLab(t, fakeCluster(t), fakeCluster(t), "Automatic")
	for _, revision := range []string{"", "latest", strings.Repeat("0", 40), commit} {
		o := l.get(candidate)
		o.Status.Artifact.Metadata[revisionKey] = revision
		check(t, l.local.Status().Update(l.ctx, o))
		if revision != commit {
			l.tick(15, "Waiting")
		}
	}
	l.tick(0, "Soaking")
	hr := new(helm.HelmRelease)
	check(t, l.remote.Get(l.ctx, key(backup), hr))
	hr.Status.Conditions[0].Status = "False"
	check(t, l.remote.Status().Update(l.ctx, hr))
	l.tick(30, "Waiting")
	hr.Status.Conditions = healthy(hr.Generation)
	check(t, l.remote.Status().Update(l.ctx, hr))
	l.tick(30, "Soaking")
	l.tick(60, "Soaking") // observation gap
	l.tick(30, "Prepared")
	l.assertPin(old)
}

func TestTagMovedAfterSoak(t *testing.T) {
	l := newLab(t, fakeCluster(t), fakeCluster(t), "Automatic")
	l.prepare()
	o := l.get(candidate)
	o.Status.Artifact.Revision = "dev1@" + other
	check(t, l.local.Status().Update(l.ctx, o))
	l.tick(1, "Superseded")
	l.assertPin(old)
	l.tick(1, "Soaking")
}

func TestInterruptedPatchAndExternalChange(t *testing.T) {
	l := newLab(t, fakeCluster(t), fakeCluster(t), "Automatic")
	l.prepare()
	// Simulate a crash between patching the live source and updating status.
	check(t, pin(l.ctx, l.local, l.get(live), next))
	l.tick(1, "Verifying")
	check(t, pin(l.ctx, l.local, l.get(live), other))
	l.tick(60, "Failed")
	l.assertPin(other)
}

func TestRejectUnsafeTargets(t *testing.T) {
	l := newLab(t, fakeCluster(t), fakeCluster(t), "Automatic")
	o := l.get(live)
	stale := o.DeepCopy()
	o.Spec.Reference.Digest = ""
	check(t, l.local.Update(l.ctx, o))
	l.tick(1, "Blocked")
	if err := pin(l.ctx, l.local, stale, next); err == nil {
		t.Fatal("stale patch succeeded")
	}
	o = stale.DeepCopy()
	o.Annotations = nil
	if validateTarget(o) == nil {
		t.Fatal("unmanaged target accepted")
	}
	fields := new(metav1.FieldsV1)
	fields.SetRawString(`{"f:spec":{"f:ref":{"f:digest":{}}}}`)
	stale.ManagedFields = []metav1.ManagedFieldsEntry{{Manager: "kustomize-controller", Operation: metav1.ManagedFieldsOperationApply, FieldsV1: fields}}
	if validateTarget(stale) == nil {
		t.Fatal("conflicting field ownership accepted")
	}
}

func TestManualApprovalForExactPrimaryDigest(t *testing.T) {
	l := newLab(t, fakeCluster(t), fakeCluster(t), "Manual")
	l.tick(0, "Soaking")
	l.tick(30, "AwaitingApproval")
	p := l.policy()
	p.Spec.ApprovedDigest = next
	p.Generation++
	check(t, l.local.Update(l.ctx, p))
	l.tick(1, "Prepared")
	l.tick(1, "Verifying")
	l.assertPin(next)
}

func TestStaleConsumerAndRollbackFailure(t *testing.T) {
	l := newLab(t, fakeCluster(t), fakeCluster(t), "Automatic")
	l.prepare()
	l.tick(1, "Verifying")
	l.apply(next)
	hr := new(helm.HelmRelease)
	check(t, l.local.Get(l.ctx, key(live), hr))
	hr.Status.ObservedGeneration--
	check(t, l.local.Status().Update(l.ctx, hr))
	l.tick(1, "Verifying")
	l.tick(59, "RollingBack")
	l.tick(1, "Restoring")
	l.tick(61, "Failed")
	l.assertPin(old)
}
