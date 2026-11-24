package options

import (
	"strings"
	"time"

	"github.com/nais/azureator/pkg/customresources"
)

func (b optionsBuilder) Process() (ProcessOptions, error) {
	instance := &b.instance

	hashChanged, err := customresources.IsHashChanged(instance)
	if err != nil {
		return ProcessOptions{}, err
	}

	secretNameChanged := customresources.SecretNameChanged(instance)
	hasResynchronizeAnnotation := customresources.HasResynchronizeAnnotation(instance)
	hasRotateAnnotation := customresources.HasRotateAnnotation(instance)
	secretRotationDue := customresources.IsSecretRotationDue(instance, b.config.SecretRotation.MaxAge)
	tenantUnchanged := strings.Contains(instance.Status.SynchronizationTenant, b.config.Azure.Tenant.Id)

	needsSynchronization := hashChanged || secretNameChanged || secretRotationDue || hasResynchronizeAnnotation || hasRotateAnnotation
	needsAzureSynchronization := hashChanged || hasResynchronizeAnnotation
	hasValidSecrets := tenantUnchanged && b.secrets.LatestCredentials.Valid && b.secrets.LatestCredentials.Set != nil
	requestedRotation := secretNameChanged || hasRotateAnnotation
	needsSecretRotation := requestedRotation || secretRotationDue
	needsCleanup := !needsSecretRotation && b.config.SecretRotation.Cleanup

	var validationDelay time.Duration
	if hasValidSecrets {
		validationDelay = customresources.CredentialValidationDelay(instance, b.config.Azure.Delay.CredentialGracePeriod)
	}

	return ProcessOptions{
		Synchronize: needsSynchronization,
		Azure: AzureOptions{
			Synchronize:    needsAzureSynchronization,
			CleanupOrphans: b.config.Azure.Features.CleanupOrphans.Enabled,
		},
		Secret: SecretOptions{
			Rotate:            needsSecretRotation,
			ScheduledRotation: secretRotationDue && !requestedRotation,
			Valid:             hasValidSecrets,
			Cleanup:           needsCleanup,
			ValidationDelay:   validationDelay,
		},
	}, nil
}

type ProcessOptions struct {
	Synchronize bool
	Azure       AzureOptions
	Secret      SecretOptions
}

type AzureOptions struct {
	Synchronize    bool
	CleanupOrphans bool
}

type SecretOptions struct {
	Rotate            bool
	ScheduledRotation bool
	Valid             bool
	Cleanup           bool
	// ValidationDelay is the time left before credential validation and cleanup resume after a rotation.
	// Cleanup writes that closely follow rotation writes can overwrite them in Graph.
	ValidationDelay time.Duration
}
