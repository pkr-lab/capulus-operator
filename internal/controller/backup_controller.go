package controller

import (
	"context"
	"fmt"
	"maps"

	batchv1 "k8s.io/api/batch/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	"sigs.k8s.io/controller-runtime/pkg/log"
	ctrlreconcile "sigs.k8s.io/controller-runtime/pkg/reconcile"

	v1alpha1 "github.com/pkr-lab/capulus-operator/api/v1alpha1"
	"github.com/pkr-lab/capulus-operator/internal/backup"
)

const specHashAnnotation = "capulus.homeserver/spec-hash"

type BackupReconciler struct {
	client.Client
	Scheme   *runtime.Scheme
	Defaults backup.Defaults
}

// +kubebuilder:rbac:groups=capulus.homeserver,resources=backups,verbs=get;list;watch
// +kubebuilder:rbac:groups=capulus.homeserver,resources=backups/status,verbs=patch
// +kubebuilder:rbac:groups=batch,resources=cronjobs,verbs=get;list;watch;create;update

func (r *BackupReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	logger := log.FromContext(ctx)

	var b v1alpha1.Backup
	if err := r.Get(ctx, req.NamespacedName, &b); err != nil {
		if apierrors.IsNotFound(err) {
			forgetMetrics(req.Namespace, req.Name)
			return ctrl.Result{}, nil
		}
		return ctrl.Result{}, err
	}
	if !b.DeletionTimestamp.IsZero() {
		return ctrl.Result{}, nil
	}
	orig := b.DeepCopy()

	cj, err := r.syncCronJob(ctx, &b)
	if apierrors.IsConflict(err) {
		return ctrl.Result{}, err
	}
	if err != nil {
		logger.Error(err, "CronJob konnte nicht abgeglichen werden")
		if statusErr := r.reportFailure(ctx, &b, orig, err); statusErr != nil {
			logger.Error(statusErr, "Status konnte nicht geschrieben werden")
			return ctrl.Result{}, statusErr
		}
		return ctrl.Result{}, err
	}

	backup.ApplyStatus(&b, cj)
	meta.SetStatusCondition(&b.Status.Conditions, metav1.Condition{
		Type:               backup.ConditionReady,
		Status:             metav1.ConditionTrue,
		Reason:             backup.ReasonCronJobSynced,
		Message:            fmt.Sprintf("CronJob %s abgeglichen", cj.Name),
		ObservedGeneration: b.Generation,
	})
	meta.SetStatusCondition(&b.Status.Conditions, backup.HealthCondition(b.Status.Phase, b.Generation))
	recordMetrics(&b)

	if err := r.Status().Patch(ctx, &b, client.MergeFrom(orig)); err != nil {
		return ctrl.Result{}, err
	}
	return ctrl.Result{}, nil
}

func (r *BackupReconciler) reportFailure(ctx context.Context, b, orig *v1alpha1.Backup, cause error) error {
	var current batchv1.CronJob
	err := r.Get(ctx, client.ObjectKeyFromObject(b), &current)
	switch {
	case err == nil && metav1.IsControlledBy(&current, b):
		backup.ApplyStatus(b, &current)
	case err == nil || apierrors.IsNotFound(err):
		backup.ApplyStatus(b, nil)
	default:
		b.Status.ObservedGeneration = b.Generation
	}
	meta.SetStatusCondition(&b.Status.Conditions, metav1.Condition{
		Type:               backup.ConditionReady,
		Status:             metav1.ConditionFalse,
		Reason:             backup.ReasonReconcileFailed,
		Message:            cause.Error(),
		ObservedGeneration: b.Generation,
	})
	meta.SetStatusCondition(&b.Status.Conditions, backup.HealthCondition(b.Status.Phase, b.Generation))
	recordMetrics(b)
	return r.Status().Patch(ctx, b, client.MergeFrom(orig))
}

func (r *BackupReconciler) syncCronJob(ctx context.Context, b *v1alpha1.Backup) (*batchv1.CronJob, error) {
	desired, err := backup.BuildCronJob(b, r.Defaults)
	if err != nil {
		return nil, ctrlreconcile.TerminalError(err)
	}
	hash, err := backup.SpecHash(desired)
	if err != nil {
		return nil, err
	}
	desired.Annotations = map[string]string{specHashAnnotation: hash}
	if err := controllerutil.SetControllerReference(b, desired, r.Scheme); err != nil {
		return nil, err
	}

	var existing batchv1.CronJob
	err = r.Get(ctx, client.ObjectKeyFromObject(desired), &existing)
	if apierrors.IsNotFound(err) {
		if err := r.Create(ctx, desired); err != nil {
			return nil, classify(err)
		}
		return desired, nil
	}
	if err != nil {
		return nil, err
	}
	if !metav1.IsControlledBy(&existing, b) {
		return nil, fmt.Errorf("CronJob %s gehört nicht zu diesem Backup", existing.Name)
	}
	updated := existing.DeepCopy()
	updated.Spec = desired.Spec
	updated.Labels = merge(updated.Labels, desired.Labels)
	updated.Annotations = merge(updated.Annotations, desired.Annotations)

	if maps.Equal(existing.Labels, updated.Labels) && maps.Equal(existing.Annotations, updated.Annotations) {
		probe := updated.DeepCopy()
		if err := r.Update(ctx, probe, client.DryRunAll); err != nil {
			return nil, classify(err)
		}
		if equality.Semantic.DeepEqual(existing.Spec, probe.Spec) {
			return &existing, nil
		}
	}

	if err := r.Update(ctx, updated); err != nil {
		return nil, classify(err)
	}
	return updated, nil
}

func merge(current, desired map[string]string) map[string]string {
	out := map[string]string{}
	maps.Copy(out, current)
	maps.Copy(out, desired)
	return out
}

func classify(err error) error {
	if apierrors.IsInvalid(err) {
		return ctrlreconcile.TerminalError(err)
	}
	return err
}

func (r *BackupReconciler) SetupWithManager(mgr ctrl.Manager) error {
	return ctrl.NewControllerManagedBy(mgr).
		For(&v1alpha1.Backup{}).
		Owns(&batchv1.CronJob{}).
		Complete(r)
}

func recordMetrics(b *v1alpha1.Backup) {
	l := []string{b.Namespace, b.Name}
	if b.Status.LastSuccessfulTime != nil {
		lastSuccessGauge.WithLabelValues(l...).Set(float64(b.Status.LastSuccessfulTime.Unix()))
	}
	if b.Status.LastScheduleTime != nil {
		lastScheduleGauge.WithLabelValues(l...).Set(float64(b.Status.LastScheduleTime.Unix()))
	}
	failed := 0.0
	if b.Status.Phase == v1alpha1.BackupPhaseFailed {
		failed = 1
	}
	failedGauge.WithLabelValues(l...).Set(failed)
	suspended := 0.0
	if b.Spec.Suspend {
		suspended = 1
	}
	suspendedGauge.WithLabelValues(l...).Set(suspended)
}

func forgetMetrics(namespace, name string) {
	l := []string{namespace, name}
	lastSuccessGauge.DeleteLabelValues(l...)
	lastScheduleGauge.DeleteLabelValues(l...)
	failedGauge.DeleteLabelValues(l...)
	suspendedGauge.DeleteLabelValues(l...)
}
