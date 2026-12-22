package controller

import (
	"context"
	"errors"
	"reflect"

	source "github.com/fluxcd/source-controller/api/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	api "github.com/jaredpricedev/flux-promotion-controller/api/v1alpha1"
)

func terminal(phase string) bool {
	switch phase {
	case "Verified", "RolledBack", "Failed", "Superseded":
		return true
	}
	return false
}

func (r *PromotionPolicyReconciler) advance(ctx context.Context, p *api.PromotionPolicy, run *api.Promotion, o *source.OCIRepository, now metav1.Time) (string, string, error) {
	before := run.DeepCopy()
	s, spec := &run.Status, run.Spec
	finish := func(phase, message string) (string, string, error) {
		s.Phase, s.Message = phase, message
		if !reflect.DeepEqual(s, before.Status) {
			if err := r.Local.Status().Update(ctx, run); err != nil {
				return failure(err)
			}
		}
		if terminal(phase) {
			p.Status.ActivePromotion = ""
		}
		return phase, message, nil
	}
	if terminal(s.Phase) {
		return finish(s.Phase, s.Message)
	}
	current := o.Spec.Reference.Digest
	if current != spec.PreviousDigest && current != spec.Digest {
		return finish("Failed", "live digest changed externally; stopped without overwriting it")
	}
	if s.Phase == "" {
		if current == spec.PreviousDigest {
			if p.Generation != spec.PolicyGeneration {
				return finish("Superseded", "policy changed before promotion")
			}
			phase, msg, err := r.evaluate(ctx, p, o, now)
			if errors.As(err, new(unobserved)) {
				return phase, msg, err
			}
			if phase != "Eligible" {
				if (p.Status.CandidateDigest != "" && p.Status.CandidateDigest != spec.Digest) || phase == "Current" {
					return finish("Superseded", "primary tag moved before promotion")
				}
				return phase, msg, err
			}
			if p.Status.CandidateDigest != spec.Digest || p.Status.Revision != spec.Revision || p.Status.SourceDigest != spec.SourceDigest {
				return finish("Superseded", "candidate or backup changed before promotion")
			}
			if err := r.patch(ctx, p, o, spec.Digest); err != nil {
				return failure(err)
			}
		}
		// If the patch succeeded but recording its result failed, the new pin
		// already matches. Resume verification without applying it a second time.
		s.StartedAt = &now
		return finish("Verifying", "waiting for the promoted digest and its consumers")
	}
	if s.Phase == "RollingBack" {
		if current != spec.PreviousDigest {
			if err := r.patch(ctx, p, o, spec.PreviousDigest); err != nil {
				return failure(err)
			}
		}
		s.StartedAt = &now
		s.HealthySince = nil
		s.LastCheck = nil
		return finish("Restoring", "waiting for the previous digest and its consumers")
	}
	if (s.Phase != "Verifying" && s.Phase != "Restoring") || s.StartedAt == nil {
		return finish("Failed", "unrecognized promotion state; inspect the live digest")
	}
	restoring := s.Phase == "Restoring"
	expected := spec.Digest
	if restoring {
		expected = spec.PreviousDigest
	}
	if current != expected {
		return finish("Failed", "unexpected live pin; stopped without overwriting it")
	}
	reason := "waiting for continuous target health"
	err := liveHealthy(ctx, r.Local, o, spec.TargetKustomizations, expected)
	late := now.Sub(s.StartedAt.Time) >= spec.Timeout.Duration
	// Could not look. Neither credit nor discard healthy time. A target that
	// stays unreadable past the deadline is unverified, so it still times out.
	if errors.As(err, new(unobserved)) && (!late || recent(s.LastCheck, now)) {
		return finish(s.Phase, err.Error())
	}
	if err != nil {
		s.HealthySince = nil
		s.LastCheck = nil
		reason = err.Error()
	} else if continuous(&s.HealthySince, &s.LastCheck, now, spec.HealthyFor.Duration) {
		if restoring {
			return finish("RolledBack", "previous digest restored and verified")
		}
		return finish("Verified", "promoted digest and required consumers are healthy")
	}
	// The deadline applies to an unhealthy target. A target that is healthy
	// when it passes, for example after a controller outage, may finish its
	// healthy period; the first failed check after the deadline ends it.
	if err != nil && late {
		if restoring {
			return finish("Failed", "rollback verification timed out: "+reason)
		}
		// Persist the decision before the side effect, so a new leader can safely resume it.
		return finish("RollingBack", "verification timed out: "+reason)
	}
	return finish(s.Phase, reason)
}

func (r *PromotionPolicyReconciler) patch(ctx context.Context, p *api.PromotionPolicy, o *source.OCIRepository, digest string) error {
	if err := pin(ctx, r.Local, o, digest); err != nil {
		return err
	}
	p.Status.CurrentDigest = digest
	return nil
}
