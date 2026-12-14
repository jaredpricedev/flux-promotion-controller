package controller

import (
	"context"
	"testing"
	"testing/synctest"

	kust "github.com/fluxcd/kustomize-controller/api/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

type driftReader struct {
	client.Reader
	response string
	reads    int
}

func (d *driftReader) Get(ctx context.Context, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
	if err := d.Reader.Get(ctx, key, obj, opts...); err != nil {
		return err
	}
	k, ok := obj.(*kust.Kustomization)
	if !ok {
		return nil
	}
	d.reads++
	if d.reads == 1 || d.response == "still progressing" {
		k.Status.Conditions = []metav1.Condition{
			{Type: "Ready", Status: "Unknown", Reason: "Progressing", ObservedGeneration: k.Generation},
			{Type: "Reconciling", Status: "True", Reason: "Progressing", ObservedGeneration: k.Generation},
		}
		if d.response == "new revision" {
			k.Status.LastAppliedRevision = old
		}
		if d.response == "unhealthy" {
			k.Status.Conditions[0].Status = "False"
		}
	} else if d.response == "replacement" {
		k.UID = "different"
	}
	return nil
}

func TestDriftCheck(t *testing.T) {
	for _, test := range []struct {
		response string
		reads    int
		success  bool
	}{
		{"ready", 2, true}, {"still progressing", 2, false}, {"unhealthy", 1, false}, {"new revision", 1, false}, {"replacement", 2, false},
	} {
		t.Run(test.response, func(t *testing.T) {
			lab := newLab(t, fakeCluster(t), fakeCluster(t), "Automatic")
			reader := &driftReader{Reader: lab.remote, response: test.response}
			o := lab.get(backup)
			synctest.Test(t, func(t *testing.T) {
				err := consumers(t.Context(), reader, o, []string{backup})
				if (err == nil) != test.success || reader.reads != test.reads {
					t.Fatalf("reads=%d, err=%v", reader.reads, err)
				}
			})
		})
	}
}
