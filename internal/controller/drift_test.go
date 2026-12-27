package controller

import (
	"context"
	"errors"
	"slices"
	"testing"

	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	"sigs.k8s.io/controller-runtime/pkg/metrics"
	ctrlreconcile "sigs.k8s.io/controller-runtime/pkg/reconcile"

	v1alpha1 "github.com/pkr-lab/capulus-operator/api/v1alpha1"
	"github.com/pkr-lab/capulus-operator/internal/backup"
)

func serverDefaults(obj client.Object) {
	cj, ok := obj.(*batchv1.CronJob)
	if !ok {
		return
	}
	pod := &cj.Spec.JobTemplate.Spec.Template.Spec
	pod.DNSPolicy = corev1.DNSClusterFirst
	pod.SchedulerName = corev1.DefaultSchedulerName
	pod.TerminationGracePeriodSeconds = ptr.To(int64(30))
	for i := range pod.Containers {
		pod.Containers[i].TerminationMessagePath = corev1.TerminationMessagePathDefault
		pod.Containers[i].TerminationMessagePolicy = corev1.TerminationMessageReadFile
	}
}

func newDefaultingReconciler(t *testing.T, writes *int) (*BackupReconciler, client.Client) {
	t.Helper()
	s := testScheme(t)
	c := fake.NewClientBuilder().
		WithScheme(s).
		WithObjects(testBackup()).
		WithStatusSubresource(&v1alpha1.Backup{}).
		WithInterceptorFuncs(interceptor.Funcs{
			Create: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
				serverDefaults(obj)
				return c.Create(ctx, obj, opts...)
			},
			Update: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.UpdateOption) error {
				serverDefaults(obj)
				o := &client.UpdateOptions{}
				o.ApplyOptions(opts)
				if len(o.DryRun) > 0 {
					return nil
				}
				*writes++
				return c.Update(ctx, obj, opts...)
			},
		}).
		Build()
	return &BackupReconciler{Client: c, Scheme: s, Defaults: backup.Defaults{ResticImage: "restic/restic:test"}}, c
}

func TestReconcileNoUpdateWithServerDefaults(t *testing.T) {
	writes := 0
	r, _ := newDefaultingReconciler(t, &writes)
	for range 3 {
		if err := reconcile(t, r); err != nil {
			t.Fatal(err)
		}
	}
	if writes != 0 {
		t.Fatalf("unerwartete Updates: %d", writes)
	}
}

func TestReconcileRevertsManualChanges(t *testing.T) {
	cases := map[string]func(*batchv1.CronJob){
		"suspend":  func(cj *batchv1.CronJob) { cj.Spec.Suspend = ptr.To(true) },
		"schedule": func(cj *batchv1.CronJob) { cj.Spec.Schedule = "* * * * *" },
		"image": func(cj *batchv1.CronJob) {
			cj.Spec.JobTemplate.Spec.Template.Spec.Containers[0].Image = "fremd:latest"
		},
		"zusätzliche Env": func(cj *batchv1.CronJob) {
			c := &cj.Spec.JobTemplate.Spec.Template.Spec.Containers[0]
			c.Env = append(c.Env, corev1.EnvVar{Name: "X", Value: "y"})
		},
		"Label entfernt": func(cj *batchv1.CronJob) { delete(cj.Labels, backup.LabelManagedBy) },
	}
	for name, mutate := range cases {
		t.Run(name, func(t *testing.T) {
			writes := 0
			r, c := newDefaultingReconciler(t, &writes)
			if err := reconcile(t, r); err != nil {
				t.Fatal(err)
			}
			var want, cj batchv1.CronJob
			if err := c.Get(context.Background(), backupKey, &want); err != nil {
				t.Fatal(err)
			}
			cj = *want.DeepCopy()
			mutate(&cj)
			cj.Labels["fremd"] = "bleibt"
			if err := c.Update(context.Background(), &cj); err != nil {
				t.Fatal(err)
			}
			writes = 0
			for range 2 {
				if err := reconcile(t, r); err != nil {
					t.Fatal(err)
				}
			}
			var got batchv1.CronJob
			if err := c.Get(context.Background(), backupKey, &got); err != nil {
				t.Fatal(err)
			}
			if writes != 1 {
				t.Fatalf("genau ein Update erwartet, erhalten %d", writes)
			}
			if *got.Spec.Suspend || got.Spec.Schedule != want.Spec.Schedule || got.Labels[backup.LabelManagedBy] != backup.ManagedByValue || got.Labels["fremd"] != "bleibt" {
				t.Fatalf("nicht zurückgesetzt: %+v", got)
			}
			gc, wc := got.Spec.JobTemplate.Spec.Template.Spec.Containers[0], want.Spec.JobTemplate.Spec.Template.Spec.Containers[0]
			if gc.Image != wc.Image || !slices.EqualFunc(gc.Env, wc.Env, func(a, b corev1.EnvVar) bool { return a.Name == b.Name }) {
				t.Fatalf("Container nicht zurückgesetzt: %+v", gc)
			}
		})
	}
}

func TestReconcileInvalidSpecIsTerminalAndKeepsStatus(t *testing.T) {
	r, c := newReconciler(t, testBackup())
	if err := reconcile(t, r); err != nil {
		t.Fatal(err)
	}
	var b v1alpha1.Backup
	if err := c.Get(context.Background(), backupKey, &b); err != nil {
		t.Fatal(err)
	}
	b.Spec.Sources = nil
	b.Spec.Suspend = true
	b.Generation = 2
	if err := c.Update(context.Background(), &b); err != nil {
		t.Fatal(err)
	}
	suspendedGauge.WithLabelValues("apps", "vw").Set(0)

	err := reconcile(t, r)
	if !errors.Is(err, ctrlreconcile.TerminalError(nil)) {
		t.Fatalf("TerminalError erwartet: %v", err)
	}
	if err := c.Get(context.Background(), backupKey, &b); err != nil {
		t.Fatal(err)
	}
	if b.Status.Phase != v1alpha1.BackupPhaseSuspended || b.Status.CronJobName != "vw" {
		t.Fatalf("Status: %+v", b.Status)
	}
	if !meta.IsStatusConditionFalse(b.Status.Conditions, backup.ConditionReady) {
		t.Fatalf("Ready=False erwartet: %+v", b.Status.Conditions)
	}
	healthy := meta.FindStatusCondition(b.Status.Conditions, backup.ConditionHealthy)
	if healthy == nil || healthy.Reason != backup.ReasonSuspended {
		t.Fatalf("Healthy: %+v", healthy)
	}
	if got := suspendedMetric(t); got != 1 {
		t.Fatalf("Metrik suspended: %v", got)
	}
}

func suspendedMetric(t *testing.T) float64 {
	t.Helper()
	families, err := metrics.Registry.Gather()
	if err != nil {
		t.Fatal(err)
	}
	for _, f := range families {
		if f.GetName() != "capulus_backup_suspended" {
			continue
		}
		for _, m := range f.GetMetric() {
			for _, l := range m.GetLabel() {
				if l.GetName() == "name" && l.GetValue() == "vw" {
					return m.GetGauge().GetValue()
				}
			}
		}
	}
	t.Fatal("Metrik fehlt")
	return 0
}
