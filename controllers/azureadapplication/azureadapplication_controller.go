package azureadapplication

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"maps"
	"math/rand/v2"
	"reflect"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
	naisio "github.com/nais/liberator/pkg/apis/nais.io"
	v1 "github.com/nais/liberator/pkg/apis/nais.io/v1"
	"github.com/nais/liberator/pkg/events"
	"github.com/nais/liberator/pkg/kubernetes"
	log "github.com/sirupsen/logrus"
	"golang.org/x/time/rate"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	kevents "k8s.io/client-go/tools/events"
	"k8s.io/client-go/util/workqueue"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/predicate"

	"github.com/nais/azureator/pkg/annotations"
	"github.com/nais/azureator/pkg/azure"
	"github.com/nais/azureator/pkg/config"
	"github.com/nais/azureator/pkg/customresources"
	"github.com/nais/azureator/pkg/metrics"
	"github.com/nais/azureator/pkg/reconciler"
	azureReconciler "github.com/nais/azureator/pkg/reconciler/azure"
	"github.com/nais/azureator/pkg/reconciler/finalizer"
	"github.com/nais/azureator/pkg/reconciler/secrets"
	"github.com/nais/azureator/pkg/synchronizer"
	"github.com/nais/azureator/pkg/transaction"
	"github.com/nais/azureator/pkg/transaction/options"
)

const (
	orphanedSecretCleanupGracePeriod = 5 * time.Minute
	deferredRotationRequeueBase      = 15 * time.Minute
	retryMinInterval                 = 1 * time.Second
	retryMaxInterval                 = 15 * time.Minute
)

var appsync sync.Mutex

// Reconciler reconciles a AzureAdApplication object
type Reconciler struct {
	client.Client
	Reader            client.Reader
	Scheme            *runtime.Scheme
	AzureClient       azure.Client
	Recorder          kevents.EventRecorder
	Config            *config.Config
	AzureOpenIDConfig config.AzureOpenIdConfig
	Synchronizer      *synchronizer.Synchronizer
	rotationLimiter   *rate.Limiter
}

// +kubebuilder:rbac:groups=nais.io,resources=AzureAdApplications,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups=nais.io,resources=AzureAdApplications/status,verbs=get;update;patch;create
// +kubebuilder:rbac:groups=*,resources=events,verbs=get;list;watch;create;update

func (r *Reconciler) SetupWithManager(mgr ctrl.Manager) error {
	if interval := r.Config.SecretRotation.ScheduledAttemptInterval; interval > 0 {
		r.rotationLimiter = rate.NewLimiter(rate.Every(interval), 1)
	}
	ratelimiter := workqueue.NewTypedItemExponentialFailureRateLimiter[ctrl.Request](retryMinInterval, retryMaxInterval)
	opts := controller.Options{
		MaxConcurrentReconciles: r.Config.Controller.MaxConcurrentReconciles,
		RateLimiter:             ratelimiter,
	}
	return ctrl.NewControllerManagedBy(mgr).
		For(&v1.AzureAdApplication{}).
		WithOptions(opts).
		WithEventFilter(eventFilterPredicate()).
		Complete(r)
}

func (r *Reconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	ctx, cancel := context.WithTimeout(ctx, r.Config.Controller.ContextTimeout)
	defer cancel()

	tx, err := r.Prepare(ctx, req)
	if err != nil {
		if apierrors.IsNotFound(err) {
			return ctrl.Result{}, nil
		}

		log.WithFields(log.Fields{
			"application_name":      req.Name,
			"application_namespace": req.Namespace,
		}).Errorf("preparing reconciliation: %+v", err)
		metrics.IncWithNamespaceLabel(metrics.AzureAppsFailedProcessingCount, req.Namespace)
		return ctrl.Result{}, err
	}

	if tx.Options.Tenant.Ignore {
		tx.Logger.Debugf("resource is not addressed to tenant %s, ignoring...", r.Config.Azure.Tenant)

		err := r.Azure().ProcessOrphaned(*tx)
		if err != nil {
			return r.HandleError(*tx, fmt.Errorf("processing orphaned resources: %w", err))
		}

		return ctrl.Result{}, nil
	}

	tx.Logger.Debugf("resource is addressed to tenant '%s', processing...", r.Config.Azure.Tenant.Name)

	finalizerProcessed, err := r.Finalizer().Process(*tx)
	if err != nil {
		return r.HandleError(*tx, err)
	}
	if finalizerProcessed {
		return ctrl.Result{}, nil
	}

	deferredRotationRequeueAfter := r.deferScheduledRotation(tx)
	// controller-runtime cache resync events are ignored when EventFilter is used,
	// so we requeue manually after a period of time to evaluate secret rotation
	idleRequeueAfter := cmp.Or(
		deferredRotationRequeueAfter,
		customresources.SecretRotationCheckDelay(tx.Instance, r.Config.SecretRotation.MaxAge),
	)
	if delay := tx.Options.Process.Secret.ValidationDelay; delay > 0 {
		tx.Logger.Debugf("deferring credential cleanup during post-rotation grace period: %v remaining", delay)
		if !tx.Options.Process.Synchronize {
			return ctrl.Result{RequeueAfter: min(delay, idleRequeueAfter)}, nil
		}
		if tx.Options.Process.Secret.Rotate {
			if err := r.validateCredentials(tx); err != nil {
				return r.HandleError(*tx, err)
			}
		}
	} else {
		err = r.Azure().DeleteExpiredCredentials(*tx)
		if err != nil {
			return r.HandleError(*tx, err)
		}
		if err := r.validateCredentials(tx); err != nil {
			return r.HandleError(*tx, err)
		}
		err = r.Secrets().DeleteUnused(*tx)
		if err != nil {
			return r.HandleError(*tx, err)
		}

		if tx.Options.Process.Secret.Cleanup && tx.Options.Process.Secret.Valid {
			err = r.Azure().DeleteUnusedCredentials(*tx)
			if err != nil {
				return r.HandleError(*tx, err)
			}
		}
	}

	// return early if no other operations needed
	if !tx.Options.Process.Synchronize {
		return ctrl.Result{RequeueAfter: idleRequeueAfter}, nil
	}

	err = r.Process(*tx)
	if err != nil {
		return r.HandleError(*tx, err)
	}

	tx.Logger.Info("successfully synchronized")
	result, err := r.Complete(*tx)
	if err == nil && deferredRotationRequeueAfter > 0 && tx.Options.Process.Secret.Valid {
		result.RequeueAfter = deferredRotationRequeueAfter
	}
	return result, err
}

func (r *Reconciler) deferScheduledRotation(tx *transaction.Transaction) time.Duration {
	process := &tx.Options.Process
	if r.rotationLimiter == nil {
		return 0
	}
	eligible := process.Secret.ScheduledRotation && process.Secret.Valid && tx.ExistsInAzure
	if !eligible || r.rotationLimiter.Allow() {
		return 0
	}

	// Validate the existing credentials as usual, but don't check whether they're fit for promotion yet.
	process.Secret.Rotate = false
	// A spec change or resync request must still run. Validation can also request a repair.
	process.Synchronize = process.Azure.Synchronize
	// Each retry does Graph reads, so don't have the backlog compete for every slot.
	delay := deferredRotationRequeueBase + rand.N(deferredRotationRequeueBase)
	tx.Logger.Debugf("scheduled rotation rate limited, rechecking in %v", delay)
	return delay
}

func (r *Reconciler) validateCredentials(tx *transaction.Transaction) error {
	valid, err := r.Azure().ValidateCredentials(*tx)
	if err != nil {
		return err
	}
	if !valid {
		tx.Options.Process.Synchronize = true
		tx.Options.Process.Secret.Valid = false
	}
	return nil
}

func (r *Reconciler) Prepare(ctx context.Context, req ctrl.Request) (*transaction.Transaction, error) {
	instance := &v1.AzureAdApplication{}
	if err := r.Reader.Get(ctx, req.NamespacedName, instance); err != nil {
		return nil, err
	}

	correlationId := r.getOrGenerateCorrelationId(instance)

	logger := *log.WithFields(log.Fields{
		"application_name":      req.Name,
		"application_namespace": req.Namespace,
		"CorrelationID":         correlationId,
	})

	instance.Status.CorrelationId = correlationId

	transactionSecrets, err := r.Secrets().Prepare(ctx, instance)
	if err != nil {
		return nil, fmt.Errorf("preparing transaction secrets: %w", err)
	}

	opts, err := options.NewOptions(*instance, *r.Config, *transactionSecrets)
	if err != nil {
		return nil, fmt.Errorf("preparing transaction options: %w", err)
	}

	tx := &transaction.Transaction{
		Ctx:                 ctx,
		ClusterName:         r.Config.ClusterName,
		Instance:            instance,
		Logger:              logger,
		Secrets:             *transactionSecrets,
		Options:             opts,
		ID:                  correlationId,
		UniformResourceName: kubernetes.UniformResourceName(instance, r.Config.ClusterName),
	}

	exists, err := r.Azure().Exists(*tx)
	if err != nil {
		return nil, err
	}

	tx.ExistsInAzure = exists
	return tx, nil
}

func (r *Reconciler) Process(tx transaction.Transaction) error {
	applicationResult, err := r.Azure().Process(tx)
	if err != nil {
		return err
	}

	err = r.Secrets().Process(tx, applicationResult)
	if err != nil {
		return fmt.Errorf("processing secrets: %w", err)
	}

	return nil
}

func (r *Reconciler) HandleError(tx transaction.Transaction, err error) (ctrl.Result, error) {
	if apierrors.HasStatusCause(err, corev1.NamespaceTerminatingCause) {
		// do not requeue reconciliation as all subsequent attempts will fail
		return ctrl.Result{}, nil
	}

	tx.Logger.Errorf("failed to process AzureAdApplication: %+v", err)
	r.ReportEvent(tx, corev1.EventTypeWarning, events.FailedSynchronization, "Failed to synchronize AzureAdApplication")
	metrics.IncWithNamespaceLabel(metrics.AzureAppsFailedProcessingCount, tx.Instance.Namespace)

	if r.isUnrecoverableError(tx, err) {
		return ctrl.Result{}, nil
	}

	r.ReportEvent(tx, corev1.EventTypeNormal, events.Retrying, "Retrying synchronization")
	return ctrl.Result{}, err
}

func (r *Reconciler) isUnrecoverableError(tx transaction.Transaction, err error) bool {
	// this happens only if multiple instances of AzureAdApplication attempt to use the same secret name.
	// we don't want to retry these.
	if alreadyOwnedErr, ok := errors.AsType[*controllerutil.AlreadyOwnedError](err); ok {
		template := "Secret '%s' is already owned by %s '%s', cannot overwrite. If overwriting is intended, delete the secret and resynchronize."
		msg := fmt.Sprintf(template, alreadyOwnedErr.Object.GetName(), alreadyOwnedErr.Owner.Kind, alreadyOwnedErr.Owner.Name)

		r.ReportEvent(tx, corev1.EventTypeWarning, events.FailedSynchronization, msg)
		return true
	}

	return false
}

func (r *Reconciler) Complete(tx transaction.Transaction) (ctrl.Result, error) {
	metrics.IncWithNamespaceLabel(metrics.AzureAppsProcessedCount, tx.Instance.Namespace)
	r.ReportEvent(tx, corev1.EventTypeNormal, events.Synchronized, "Azure application is up-to-date")

	tx.Instance.Status.SynchronizationSecretName = tx.Instance.Spec.SecretName
	now := metav1.Now()
	tx.Instance.Status.SynchronizationTime = &now
	tx.Instance.Status.SynchronizationTenant = r.Config.Azure.Tenant.Id
	tx.Instance.Status.SynchronizationTenantName = r.Config.Azure.Tenant.Name

	newHash, err := tx.Instance.Hash()
	if err != nil {
		return ctrl.Result{}, fmt.Errorf("calculating application hash: %w", err)
	}
	tx.Instance.Status.SynchronizationHash = newHash

	err = r.updateStatus(tx)
	if err != nil {
		r.ReportEvent(tx, corev1.EventTypeWarning, events.FailedStatusUpdate, "Failed to update status")
		return ctrl.Result{}, err
	}

	tx.Logger.WithFields(
		log.Fields{
			"CertificateKeyIDs":  strings.Join(tx.Instance.Status.CertificateKeyIds, ", "),
			"PasswordKeyIDs":     strings.Join(tx.Instance.Status.PasswordKeyIds, ", "),
			"ClientID":           tx.Instance.GetClientId(),
			"ObjectID":           tx.Instance.GetObjectId(),
			"ServicePrincipalID": tx.Instance.GetServicePrincipalId(),
		}).Debugf("status subresource successfully updated")

	err = r.updateAnnotations(tx)
	if err != nil {
		r.ReportEvent(tx, corev1.EventTypeWarning, events.Retrying, "Failed to update annotations")
		return ctrl.Result{}, err
	}

	return ctrl.Result{RequeueAfter: min(orphanedSecretCleanupGracePeriod, customresources.SecretRotationCheckDelay(tx.Instance, r.Config.SecretRotation.MaxAge))}, nil
}

func (r *Reconciler) UpdateApplication(ctx context.Context, app *v1.AzureAdApplication, updateFunc func(existing *v1.AzureAdApplication) error) error {
	appsync.Lock()
	defer appsync.Unlock()

	existing := &v1.AzureAdApplication{}
	err := r.Reader.Get(ctx, client.ObjectKey{Namespace: app.Namespace, Name: app.Name}, existing)
	if err != nil {
		if apierrors.IsNotFound(err) {
			return nil
		}
		return fmt.Errorf("get newest version of AzureAdApplication: %s", err)
	}

	return updateFunc(existing)
}

func (r *Reconciler) ReportEvent(tx transaction.Transaction, eventType, event, message string) {
	tx.Instance.Status.SynchronizationState = event
	r.Recorder.Eventf(tx.Instance, nil, eventType, event, event, message)
}

func (r *Reconciler) Azure() reconciler.Azure {
	return azureReconciler.NewAzureReconciler(r, r.AzureClient, *r.Config, r.Recorder, r.Synchronizer)
}

func (r *Reconciler) Finalizer() reconciler.Finalizer {
	return finalizer.NewFinalizer(r, r.Client)
}

func (r *Reconciler) Secrets() reconciler.Secrets {
	return secrets.NewSecretsReconciler(r, r.AzureOpenIDConfig, r.Client, r.Reader, r.Scheme)
}

func (r *Reconciler) updateAnnotations(tx transaction.Transaction) error {
	err := r.UpdateApplication(tx.Ctx, tx.Instance, func(existing *v1.AzureAdApplication) error {
		// remove annotations if we've already processed them.
		if customresources.HasResynchronizeAnnotation(tx.Instance) {
			annotations.RemoveFromAnnotation(tx.Instance, annotations.ResynchronizeKey)
			annotations.RemoveFromAnnotation(existing, annotations.ResynchronizeKey)
		}
		if customresources.HasRotateAnnotation(tx.Instance) {
			annotations.RemoveAnnotation(tx.Instance, annotations.RotateKey)
			annotations.RemoveAnnotation(existing, annotations.RotateKey)
		}

		merged := existing.GetAnnotations()
		maps.Copy(merged, tx.Instance.GetAnnotations())

		existing.SetAnnotations(merged)
		return r.Update(tx.Ctx, existing)
	})
	if err != nil {
		return fmt.Errorf("updating annotations: %w", err)
	}

	return nil
}

func (r *Reconciler) updateStatus(tx transaction.Transaction) error {
	err := r.UpdateApplication(tx.Ctx, tx.Instance, func(existing *v1.AzureAdApplication) error {
		existing.Status = tx.Instance.Status
		return r.Status().Update(tx.Ctx, existing)
	})
	if err != nil {
		return fmt.Errorf("updating status fields: %w", err)
	}

	return nil
}

func (r *Reconciler) getOrGenerateCorrelationId(instance *v1.AzureAdApplication) string {
	value, found := annotations.HasAnnotation(instance, naisio.DeploymentCorrelationIDAnnotation)
	if !found {
		return uuid.New().String()
	}
	return value
}

func eventFilterPredicate() predicate.Funcs {
	return predicate.Funcs{UpdateFunc: func(event event.UpdateEvent) bool {
		objectOld := event.ObjectOld.(*v1.AzureAdApplication)
		objectNew := event.ObjectNew.(*v1.AzureAdApplication)

		specChanged := !reflect.DeepEqual(objectOld.Spec, objectNew.Spec)
		annotationsChanged := !reflect.DeepEqual(objectOld.GetAnnotations(), objectNew.GetAnnotations())
		labelsChanged := !reflect.DeepEqual(objectOld.GetLabels(), objectNew.GetLabels())
		finalizersChanged := !reflect.DeepEqual(objectOld.GetFinalizers(), objectNew.GetFinalizers())
		deletionTimestampChanged := !objectOld.GetDeletionTimestamp().Equal(objectNew.GetDeletionTimestamp())

		return specChanged || annotationsChanged || labelsChanged || finalizersChanged || deletionTimestampChanged
	}}
}
