package controller

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"strings"
	"time"

	helm "github.com/fluxcd/helm-controller/api/v2"
	kust "github.com/fluxcd/kustomize-controller/api/v1"
	source "github.com/fluxcd/source-controller/api/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	api "github.com/jaredpricedev/flux-promotion-controller/api/v1alpha1"
)

const (
	revisionKey  = "org.opencontainers.image.revision"
	managedKey   = api.Group + "/managed"
	fieldManager = "flux-promotion-controller"
)

var (
	digestPattern = regexp.MustCompile(`^sha256:[a-f0-9]{64}$`)
	gitRevision   = regexp.MustCompile(`^(?:[^@[:space:]]+@)?(?:sha1:[a-f0-9]{40}|sha256:[a-f0-9]{64}|[a-f0-9]{40}|[a-f0-9]{64})$`)
)

// A failed read says nothing about health. Unlike an unhealthy observation it
// must not discard accumulated healthy time; the sampling gap limit bounds it.
type unobserved struct{ error }

func (u unobserved) Unwrap() error { return u.error }

// A missing object is an observation. Any other read failure is not.
func observed(err error) error {
	if err == nil || apierrors.IsNotFound(err) {
		return err
	}
	return unobserved{err}
}

func repo(ctx context.Context, c client.Reader, ns, name string) (*source.OCIRepository, error) {
	o := new(source.OCIRepository)
	if err := c.Get(ctx, client.ObjectKey{Namespace: ns, Name: name}, o); err != nil {
		return nil, observed(fmt.Errorf("read OCIRepository %s: %w", name, err))
	}
	return o, nil
}

func ready(obj metav1.Object, observed int64, conditions []metav1.Condition) bool {
	c := meta.FindStatusCondition(conditions, "Ready")
	return obj.GetDeletionTimestamp() == nil && observed == obj.GetGeneration() &&
		c != nil && c.Status == metav1.ConditionTrue && c.ObservedGeneration == observed &&
		!meta.IsStatusConditionTrue(conditions, "Reconciling") && !meta.IsStatusConditionTrue(conditions, "Stalled")
}

// Artifact.Digest hashes Flux's local archive. Only Revision identifies the
// upstream manifest. Flux emits tag@digest or just digest for a pinned source.
func artifact(o *source.OCIRepository) (string, error) {
	a := o.Status.Artifact
	if o.Spec.Suspend || a == nil || !ready(o, o.Status.ObservedGeneration, o.Status.Conditions) {
		return "", fmt.Errorf("OCIRepository %s is not ready at the current generation", o.Name)
	}
	digest := a.Revision
	if _, d, ok := strings.Cut(digest, "@"); ok {
		digest = d
	}
	if !digestPattern.MatchString(digest) {
		return "", fmt.Errorf("invalid upstream digest on %s", o.Name)
	}
	return digest, nil
}

func validateTarget(o *source.OCIRepository) error {
	if o.DeletionTimestamp != nil || o.Spec.Suspend || o.Annotations[managedKey] != "true" {
		return errors.New("live source must be active and explicitly annotated " + managedKey + "=true")
	}
	if o.Spec.Reference == nil || !digestPattern.MatchString(o.Spec.Reference.Digest) {
		return errors.New("bootstrap the live source with a known-good spec.ref.digest")
	}
	// A declarative owner of this field could revert the next promotion.
	for _, f := range o.ManagedFields {
		if f.Operation != metav1.ManagedFieldsOperationApply || f.FieldsV1 == nil || f.Manager == fieldManager {
			continue
		}
		var fields map[string]map[string]map[string]json.RawMessage
		if err := json.Unmarshal(f.FieldsV1.GetRawBytes(), &fields); err != nil {
			return err
		}
		if _, ok := fields["f:spec"]["f:ref"]["f:digest"]; ok {
			return fmt.Errorf("digest is managed by %s; delegate the field before promotion", f.Manager)
		}
	}
	return nil
}

// Flux sets Ready=Unknown while checking an already-applied revision for
// drift. One fresh read prevents a brief check from resetting the full soak
// every time the controller and Flux poll at the same interval.
func readConsumer(ctx context.Context, c client.Reader, key client.ObjectKey, revision string) (*kust.Kustomization, error) {
	k := new(kust.Kustomization)
	if err := c.Get(ctx, key, k); err != nil {
		return nil, observed(err)
	}
	cond := meta.FindStatusCondition(k.Status.Conditions, "Ready")
	if k.DeletionTimestamp != nil || k.Spec.Suspend || k.Status.LastAppliedRevision != revision ||
		k.Status.ObservedGeneration != k.Generation || cond == nil || cond.Status != metav1.ConditionUnknown ||
		cond.Reason != "Progressing" || !meta.IsStatusConditionTrue(k.Status.Conditions, "Reconciling") ||
		meta.IsStatusConditionTrue(k.Status.Conditions, "Stalled") {
		return k, nil
	}
	select {
	case <-ctx.Done():
		return nil, unobserved{ctx.Err()}
	case <-time.After(time.Second):
	}
	fresh := new(kust.Kustomization)
	if err := c.Get(ctx, key, fresh); err != nil {
		return nil, observed(err)
	}
	if fresh.UID != k.UID || fresh.Generation != k.Generation {
		return nil, fmt.Errorf("Kustomization %s changed during drift check", key)
	}
	return fresh, nil
}

// All named consumers must have applied the exact artifact. A Kustomization
// can be Ready before the HelmReleases created by its apply have converged.
func consumers(ctx context.Context, c client.Reader, o *source.OCIRepository, names []string) error {
	if len(names) == 0 {
		return errors.New("no consumers configured")
	}
	for _, name := range names {
		k, err := readConsumer(ctx, c, client.ObjectKey{Namespace: o.Namespace, Name: name}, o.Status.Artifact.Revision)
		if err != nil {
			return err
		}
		ref := k.Spec.SourceRef
		if ref.Kind != "OCIRepository" || ref.Name != o.Name || (ref.Namespace != "" && ref.Namespace != o.Namespace) {
			return fmt.Errorf("%s does not consume %s", name, o.Name)
		}
		if k.Spec.KubeConfig != nil {
			return fmt.Errorf("%s applies a remote inventory; expected a local inventory", name)
		}
		if k.Spec.Suspend || !ready(k, k.Status.ObservedGeneration, k.Status.Conditions) || k.Status.LastAppliedRevision != o.Status.Artifact.Revision {
			return fmt.Errorf("waiting for Kustomization %s to apply the expected revision", name)
		}
		if k.Status.Inventory == nil || len(k.Status.Inventory.Entries) == 0 {
			return fmt.Errorf("waiting for %s inventory", name)
		}
		found := false
		for _, entry := range k.Status.Inventory.Entries {
			if !strings.HasSuffix(entry.ID, "_helm.toolkit.fluxcd.io_HelmRelease") {
				continue
			}
			parts := strings.Split(entry.ID, "_")
			if len(parts) != 4 || parts[0] == "" || parts[1] == "" {
				return fmt.Errorf("invalid HelmRelease inventory ID on %s", name)
			}
			found = true
			hr := new(helm.HelmRelease)
			key := client.ObjectKey{Namespace: parts[0], Name: parts[1]}
			if err := c.Get(ctx, key, hr); err != nil {
				return observed(err)
			}
			if hr.Spec.Suspend || !ready(hr, hr.Status.ObservedGeneration, hr.Status.Conditions) {
				return fmt.Errorf("waiting for HelmRelease %s", key)
			}
		}
		if !found && !k.Spec.Wait {
			return fmt.Errorf("%s needs spec.wait or HelmRelease inventory", name)
		}
	}
	return nil
}

func pin(ctx context.Context, c client.Client, o *source.OCIRepository, digest string) error {
	if err := validateTarget(o); err != nil {
		return err
	}
	if !digestPattern.MatchString(digest) {
		return errors.New("invalid desired digest")
	}
	// Never patch a replacement object or overwrite an intervening change.
	patch, err := json.Marshal([]map[string]string{
		{"op": "test", "path": "/metadata/resourceVersion", "value": o.ResourceVersion},
		{"op": "test", "path": "/metadata/uid", "value": string(o.UID)},
		{"op": "test", "path": "/spec/ref/digest", "value": o.Spec.Reference.Digest},
		{"op": "replace", "path": "/spec/ref/digest", "value": digest},
	})
	if err != nil {
		return err
	}
	return c.Patch(ctx, o, client.RawPatch(types.JSONPatchType, patch), client.FieldOwner(fieldManager))
}
