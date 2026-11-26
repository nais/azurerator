package config

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestValidateSecretRotationScheduledAttemptInterval(t *testing.T) {
	for _, test := range []struct {
		name     string
		interval time.Duration
		valid    bool
	}{
		{name: "zero disables", interval: 0, valid: true},
		{name: "positive", interval: 10 * time.Second, valid: true},
		{name: "negative", interval: -time.Second},
	} {
		t.Run(test.name, func(t *testing.T) {
			cfg := Config{
				Azure: AzureConfig{
					Auth:  AzureAuth{Method: AuthMethodClientSecret},
					Delay: AzureDelay{CredentialGracePeriod: time.Minute},
				},
				SecretRotation: SecretRotation{MaxAge: time.Hour, ScheduledAttemptInterval: test.interval},
			}
			err := cfg.Validate(nil)
			if test.valid {
				require.NoError(t, err)
			} else {
				require.Error(t, err)
				assert.Contains(t, err.Error(), SecretRotationScheduledAttemptInterval)
			}
		})
	}
}

func TestValidateSecretRotationMaxAge(t *testing.T) {
	for _, test := range []struct {
		name   string
		maxAge time.Duration
		valid  bool
	}{
		{name: "zero", maxAge: 0},
		{name: "negative", maxAge: -time.Hour},
		{name: "364 days", maxAge: 364 * 24 * time.Hour, valid: true},
		{name: "365 days", maxAge: 365 * 24 * time.Hour},
	} {
		t.Run(test.name, func(t *testing.T) {
			cfg := Config{
				Azure: AzureConfig{
					Auth:  AzureAuth{Method: AuthMethodClientSecret},
					Delay: AzureDelay{CredentialGracePeriod: time.Minute},
				},
				SecretRotation: SecretRotation{MaxAge: test.maxAge},
			}
			err := cfg.Validate(nil)
			if test.valid {
				require.NoError(t, err)
			} else {
				require.Error(t, err)
				assert.Contains(t, err.Error(), SecretRotationMaxAge)
			}
		})
	}
}

func TestValidateAzureAuthMethod(t *testing.T) {
	for _, test := range []struct {
		method AuthMethod
		valid  bool
	}{
		{method: AuthMethodClientSecret, valid: true},
		{method: AuthMethodGoogle, valid: true},
		{method: AuthMethodKubernetes, valid: true},
		{method: ""},
		{method: "unknown"},
	} {
		t.Run(string(test.method), func(t *testing.T) {
			cfg := Config{
				Azure: AzureConfig{
					Auth:  AzureAuth{Method: test.method},
					Delay: AzureDelay{CredentialGracePeriod: time.Minute},
				},
				SecretRotation: SecretRotation{MaxAge: time.Hour},
			}
			err := cfg.Validate(nil)
			if test.valid {
				require.NoError(t, err)
			} else {
				require.Error(t, err)
				assert.Contains(t, err.Error(), AzureAuthMethod)
			}
		})
	}
}

func TestAzureAuthResolveMethod(t *testing.T) {
	for _, test := range []struct {
		name          string
		method        AuthMethod
		googleEnabled bool
		want          AuthMethod
		wantErr       bool
	}{
		{name: "default", want: AuthMethodClientSecret},
		{name: "explicit", method: AuthMethodKubernetes, want: AuthMethodKubernetes},
		{name: "deprecated google enabled", googleEnabled: true, want: AuthMethodGoogle},
		{name: "deprecated google enabled with google method", method: AuthMethodGoogle, googleEnabled: true, want: AuthMethodGoogle},
		{name: "deprecated google enabled with other method", method: AuthMethodKubernetes, googleEnabled: true, wantErr: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			auth := AzureAuth{Method: test.method, Google: GoogleAuth{Enabled: test.googleEnabled}}
			err := auth.resolveMethod()
			if test.wantErr {
				require.Error(t, err)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, test.want, auth.Method)
		})
	}
}
