package controller

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"reflect"
	"time"

	source "github.com/fluxcd/source-controller/api/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/tools/events"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/predicate"

	api "github.com/jaredpricedev/flux-promotion-controller/api/v1alpha1"
)

const (
	poll = 15 * time.Second
	// The longest time between samples that still counts as continuous.
	maxGap = 3 * poll
	// A failed read may already have cost the client timeout. Retry it soon
	// enough for the next sample to land inside maxGap.
	retry = 5 * time.Second
)

type PromotionPolicyReconciler struct {
	// Direct readers avoid using a stale informer snapshot for write decisions.
	Local  client.Client
	Backup client.Reader
	Events events.EventRecorder
	Now    func() time.Time
}

// SetupWithManager watches policy spec changes. Polling also covers remote Flux sources.
func (r *PromotionPolicyReconciler) SetupWithManager(mgr ctrl.Manager) error {
	return ctrl.NewControllerManagedBy(mgr).
		For(&api.PromotionPolicy{}).
		WithEventFilter(predicate.GenerationChangedPredicate{}).
		Complete(r)
}

// The baseline role intentionally grants no OCI patches. Grant patch by name only
// for explicitly enrolled targets, and HelmRelease reads in inventory namespaces.
// +kubebuilder:rbac:namespace=flux-promotion-controller-system,groups=fluxpromotion.io,resources=promotionpolicies,verbs=get;list;watch
// +kubebuilder:rbac:namespace=flux-promotion-controller-system,groups=fluxpromotion.io,resources=promotions,verbs=create;get
// +kubebuilder:rbac:namespace=flux-promotion-controller-system,groups=fluxpromotion.io,resources=promotionpolicies/status;promotions/status,verbs=update
// +kubebuilder:rbac:namespace=flux-promotion-controller-system,groups=source.toolkit.fluxcd.io,resources=ocirepositories,verbs=get
// +kubebuilder:rbac:namespace=flux-promotion-controller-system,groups=kustomize.toolkit.fluxcd.io,resources=kustomizations,verbs=get
// +kubebuilder:rbac:namespace=flux-promotion-controller-system,groups=helm.toolkit.fluxcd.io,resources=helmreleases,verbs=get
// +kubebuilder:rbac:namespace=flux-promotion-controller-system,groups=coordination.k8s.io,resources=leases,verbs=create;get;update
// +kubebuilder:rbac:namespace=flux-promotion-controller-system,groups="";events.k8s.io,resources=events,verbs=create;patch;update

func (r *PromotionPolicyReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	p := new(api.PromotionPolicy)
	if err := r.Local.Get(ctx, req.NamespacedName, p); err != nil {
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}
	if p.DeletionTimestamp != nil {
		return ctrl.Result{}, nil
	}
	before := p.DeepCopy()
	now := metav1.NewTime(r.Now().UTC().Truncate(time.Second))
	phase, message, err := r.step(ctx, p, now)
	// A failed read keeps the soak while a prompt retry can still continue it.
	missed := errors.As(err, new(unobserved))
	if missed {
		err = nil
	}
	resumable := missed && p.Status.HealthySince != nil && recent(p.Status.LastCheck, now)
	if err != nil {
		phase, message = "Error", err.Error()
	}
	if !resumable && phase != "Soaking" && phase != "Prepared" && phase != "Observing" && phase != "AwaitingApproval" {
		p.Status.HealthySince = nil
		p.Status.LastCheck = nil
		p.Status.SoakKey = ""
	}
	p.Status.Phase, p.Status.Message = phase, message
	ready := metav1.ConditionFalse
	if phase == "Current" || phase == "Verified" || phase == "Observing" {
		ready = metav1.ConditionTrue
	}
	meta.SetStatusCondition(&p.Status.Conditions, metav1.Condition{Type: "Ready", Status: ready, Reason: phase, Message: message, ObservedGeneration: p.Generation, LastTransitionTime: now})
	if !reflect.DeepEqual(p.Status, before.Status) {
		if updateErr := r.Local.Status().Update(ctx, p); updateErr != nil {
			return ctrl.Result{}, updateErr
		}
	}
	if phase != before.Status.Phase {
		ctrl.LoggerFrom(ctx).Info("policy transition", "phase", phase, "detail", message)
		if r.Events != nil {
			kind := "Normal"
			if phase == "Error" || phase == "Blocked" || phase == "Failed" || phase == "RollingBack" {
				kind = "Warning"
			}
			r.Events.Eventf(p, nil, kind, phase, "Reconcile", "%s", message)
		}
	}
	if err != nil {
		return ctrl.Result{}, err
	}
	if phase == "Prepared" || phase == "RollingBack" {
		return ctrl.Result{RequeueAfter: time.Second}, nil
	}
	if resumable {
		return ctrl.Result{RequeueAfter: retry}, nil
	}
	return ctrl.Result{RequeueAfter: poll}, nil
}

// hold reports a gate that has not passed. A failed read keeps its marker so
// the caller can tell "could not look" from "looked and it was unhealthy".
func hold(e error) (string, string, error) {
	if errors.As(e, new(unobserved)) {
		return "Waiting", e.Error(), e
	}
	return "Waiting", e.Error(), nil
}
func failure(e error) (string, string, error) { return "", "", e }

func (r *PromotionPolicyReconciler) step(ctx context.Context, p *api.PromotionPolicy, now metav1.Time) (string, string, error) {
	s := &p.Status
	if s.ActivePromotion == "" {
		s.Revision, s.CurrentDigest, s.SourceDigest, s.CandidateDigest = "", "", "", ""
	}
	o, err := repo(ctx, r.Local, p.Namespace, p.Name)
	if err != nil {
		return hold(err)
	}
	if err := validateTarget(o); err != nil {
		return "Blocked", err.Error(), nil
	}
	s.CurrentDigest = o.Spec.Reference.Digest
	// After the pin changes, target verification is independent of the registry
	// tag and of the backup cluster. A third build must never redirect rollback.
	if s.ActivePromotion != "" {
		run := new(api.Promotion)
		err := r.Local.Get(ctx, client.ObjectKey{Namespace: p.Namespace, Name: s.ActivePromotion}, run)
		if apierrors.IsNotFound(err) {
			// Without the record there is no rollback digest to act on. Release
			// the policy so it reports the live pin instead of failing forever.
			name := s.ActivePromotion
			s.ActivePromotion = ""
			return "Failed", "promotion record " + name + " was deleted; verification abandoned, inspect the live digest", nil
		}
		if err != nil {
			return failure(err)
		}
		if !metav1.IsControlledBy(run, p) || run.Spec.Target != p.Name || run.Spec.TargetUID != o.UID || run.DeletionTimestamp != nil {
			return "Blocked", "active promotion identity changed; check the target and owner", nil
		}
		return r.advance(ctx, p, run, o, now)
	}
	phase, message, err := r.evaluate(ctx, p, o, now)
	if phase != "Eligible" {
		return phase, message, err
	}
	// One immutable record per policy UID and destination digest. Keeping it
	// also prevents automatic retries of a failed build after rollback.
	key := fmt.Sprintf("%s/%s", p.UID, s.CandidateDigest)
	hash := sha256.Sum256([]byte(key))
	name := fmt.Sprintf("promotion-%x", hash[:12])
	run := &api.Promotion{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: p.Namespace,
			OwnerReferences: []metav1.OwnerReference{{APIVersion: api.GroupVersion.String(), Kind: "PromotionPolicy", Name: p.Name, UID: p.UID, Controller: new(true)}},
		},
		Spec: api.PromotionSpec{
			Target: p.Name, TargetUID: o.UID, PolicyGeneration: p.Generation, Revision: s.Revision,
			SourceDigest: s.SourceDigest, Digest: s.CandidateDigest, PreviousDigest: s.CurrentDigest,
			HealthyFor: p.Spec.HealthyFor, Timeout: p.Spec.Timeout, TargetKustomizations: p.Spec.TargetKustomizations,
		},
	}
	existing := new(api.Promotion)
	err = r.Local.Get(ctx, client.ObjectKeyFromObject(run), existing)
	switch {
	case apierrors.IsNotFound(err):
		if err := r.Local.Create(ctx, run); err != nil {
			return failure(err)
		}
	case err != nil:
		return failure(err)
	case !metav1.IsControlledBy(existing, p) || existing.DeletionTimestamp != nil || !reflect.DeepEqual(existing.Spec, run.Spec) || existing.Status.Phase != "":
		return "Blocked", "digest already attempted; inspect " + name, nil
	}
	s.ActivePromotion = name
	return "Prepared", "recorded exact candidate and rollback digest in " + name, nil
}

// Re-evaluate before the write, including after a restart. Never infer that
// two environment builds match from timestamps or tag text alone.
func (r *PromotionPolicyReconciler) evaluate(ctx context.Context, p *api.PromotionPolicy, o *source.OCIRepository, now metav1.Time) (string, string, error) {
	s, policy := &p.Status, p.Spec
	s.Revision, s.SourceDigest, s.CandidateDigest = "", "", ""
	if policy.Soak.Duration < 0 || policy.HealthyFor.Duration < 0 || policy.Timeout.Duration <= policy.HealthyFor.Duration {
		return "Blocked", "require nonnegative intervals and timeout greater than healthyFor", nil
	}
	candidate, err := repo(ctx, r.Local, p.Namespace, policy.Candidate)
	if err != nil {
		return hold(err)
	}
	ref := candidate.Spec.Reference
	if candidate.UID == o.UID || candidate.Spec.URL != o.Spec.URL || ref == nil || ref.Tag == "" || ref.Digest != "" || ref.SemVer != "" ||
		(o.Spec.Reference.Tag != "" && o.Spec.Reference.Tag != ref.Tag) {
		return "Blocked", "candidate must follow the live repository's primary tag without a pin or range", nil
	}
	if s.CandidateDigest, err = artifact(candidate); err != nil {
		return hold(err)
	}
	if candidate.Status.Artifact.Revision != ref.Tag+"@"+s.CandidateDigest {
		return hold(errors.New("candidate tag has not reconciled"))
	}
	if err := liveHealthy(ctx, r.Local, o, policy.TargetKustomizations, s.CurrentDigest); err != nil {
		return hold(err)
	}
	if s.CurrentDigest == s.CandidateDigest {
		return "Current", "primary already runs this digest", nil
	}
	backup, err := repo(ctx, r.Backup, p.Namespace, policy.Source)
	if err != nil {
		return hold(err)
	}
	if backup.UID == candidate.UID || backup.UID == o.UID {
		return "Blocked", "backup must be a separate source", nil
	}
	if s.SourceDigest, err = artifact(backup); err != nil {
		return hold(err)
	}
	s.Revision = candidate.Status.Artifact.Metadata[revisionKey]
	if !gitRevision.MatchString(s.Revision) || s.Revision != backup.Status.Artifact.Metadata[revisionKey] {
		return "Waiting", "both builds need the same full Git revision annotation", nil
	}
	if err := consumers(ctx, r.Backup, backup, policy.SourceKustomizations); err != nil {
		return hold(err)
	}
	// A manual approval changes the policy generation. Keep the healthy time
	// if the artifacts, revision and set of checked consumers are unchanged.
	proof := fmt.Sprintf("%s/%s/%s/%s/%s/%s/%s/%v/%v", o.UID, backup.UID, candidate.UID,
		s.SourceDigest, s.CandidateDigest, s.CurrentDigest, s.Revision,
		policy.SourceKustomizations, policy.TargetKustomizations)
	key := fmt.Sprintf("%x", sha256.Sum256([]byte(proof)))
	if s.SoakKey != key {
		s.SoakKey = key
		s.HealthySince = nil
	}
	if !continuous(&s.HealthySince, &s.LastCheck, now, policy.Soak.Duration) {
		return "Soaking", "checking continuous backup health for " + policy.Soak.Duration.String(), nil
	}
	switch policy.Mode {
	case "Automatic":
	case "Manual":
		if policy.ApprovedDigest != s.CandidateDigest {
			return "AwaitingApproval", "set approvedDigest to " + s.CandidateDigest, nil
		}
	default:
		return "Observing", "candidate qualifies; live updates disabled", nil
	}
	return "Eligible", "candidate qualifies", nil
}

func liveHealthy(ctx context.Context, c client.Reader, o *source.OCIRepository, names []string, digest string) error {
	got, err := artifact(o)
	if err != nil {
		return err
	}
	if digest != got {
		return errors.New("waiting for Flux to fetch the pinned digest")
	}
	return consumers(ctx, c, o, names)
}

func recent(last *metav1.Time, now metav1.Time) bool {
	return last != nil && !now.Before(last) && now.Sub(last.Time) <= maxGap
}

// Never credit a long monitoring outage as healthy time.
func continuous(since, last **metav1.Time, now metav1.Time, period time.Duration) bool {
	if *since == nil || !recent(*last, now) {
		*since = now.DeepCopy()
	}
	*last = now.DeepCopy()
	return now.Sub((*since).Time) >= period
}
