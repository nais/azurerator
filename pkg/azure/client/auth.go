package client

import (
	"context"
	"fmt"
	"os"
	"strings"

	"github.com/Azure/azure-sdk-for-go/sdk/azcore/policy"
	"github.com/Azure/azure-sdk-for-go/sdk/azidentity"
	"github.com/nais/msgraph.go/msauth"
	"golang.org/x/oauth2"
	"google.golang.org/api/impersonate"

	"github.com/nais/azureator/pkg/config"
)

var scopes = []string{msauth.DefaultMSGraphScope}

func newTokenSource(ctx context.Context, cfg *config.AzureConfig) (oauth2.TokenSource, error) {
	switch cfg.Auth.Method {
	case config.AuthMethodClientSecret:
		return newClientCredentialsTokenSource(ctx, cfg)
	case config.AuthMethodGoogle:
		return newGoogleFederatedCredentialsTokenSource(ctx, cfg)
	case config.AuthMethodKubernetes:
		return newKubernetesFederatedCredentialsTokenSource(ctx, cfg)
	default:
		return nil, fmt.Errorf("unsupported auth method %q", cfg.Auth.Method)
	}
}

func newClientCredentialsTokenSource(ctx context.Context, cfg *config.AzureConfig) (oauth2.TokenSource, error) {
	m := msauth.NewManager()
	ts, err := m.ClientCredentialsGrant(ctx, cfg.Tenant.Id, cfg.Auth.ClientId, cfg.Auth.ClientSecret, scopes)
	if err != nil {
		return nil, fmt.Errorf("performing client credentials grant: %w", err)
	}

	return ts, nil
}

// assertionTokenSource exchanges a federated client assertion for a Microsoft Graph access token.
type assertionTokenSource struct {
	cred *azidentity.ClientAssertionCredential
	ctx  context.Context
	opts policy.TokenRequestOptions
}

func (in *assertionTokenSource) Token() (*oauth2.Token, error) {
	tok, err := in.cred.GetToken(in.ctx, in.opts)
	if err != nil {
		return nil, fmt.Errorf("fetching azure token: %w", err)
	}

	return &oauth2.Token{
		AccessToken: tok.Token,
		TokenType:   "bearer",
		Expiry:      tok.ExpiresOn,
	}, nil
}

func newAssertionTokenSource(ctx context.Context, cfg *config.AzureConfig, assertion func(context.Context) (string, error)) (oauth2.TokenSource, error) {
	cred, err := azidentity.NewClientAssertionCredential(cfg.Tenant.Id, cfg.Auth.ClientId, assertion, nil)
	if err != nil {
		return nil, fmt.Errorf("creating azure assertion credential: %w", err)
	}

	ts := &assertionTokenSource{
		cred: cred,
		ctx:  ctx,
		opts: policy.TokenRequestOptions{
			Scopes: scopes,
		},
	}

	return oauth2.ReuseTokenSource(nil, ts), nil
}

func newGoogleFederatedCredentialsTokenSource(ctx context.Context, cfg *config.AzureConfig) (oauth2.TokenSource, error) {
	googleTokenSource, err := impersonate.IDTokenSource(ctx, impersonate.IDTokenConfig{
		Audience:        "api://AzureADTokenExchange",
		TargetPrincipal: fmt.Sprintf("azurerator@%s.iam.gserviceaccount.com", cfg.Auth.Google.ProjectID),
		IncludeEmail:    true,
	})
	if err != nil {
		return nil, fmt.Errorf("creating google token source: %w", err)
	}

	return newAssertionTokenSource(ctx, cfg, func(ctx context.Context) (string, error) {
		t, err := googleTokenSource.Token()
		if err != nil {
			return "", fmt.Errorf("fetching google token: %w", err)
		}

		return t.AccessToken, nil
	})
}

// newKubernetesFederatedCredentialsTokenSource uses a projected service account token as the client assertion.
func newKubernetesFederatedCredentialsTokenSource(ctx context.Context, cfg *config.AzureConfig) (oauth2.TokenSource, error) {
	return newAssertionTokenSource(ctx, cfg, func(ctx context.Context) (string, error) {
		return readServiceAccountToken(cfg.Auth.Kubernetes.TokenPath)
	})
}

// readServiceAccountToken reads the token on every call because the kubelet rotates it in place.
func readServiceAccountToken(path string) (string, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return "", fmt.Errorf("reading service account token file %q: %w", path, err)
	}

	token := strings.TrimSpace(string(b))
	if token == "" {
		return "", fmt.Errorf("service account token file %q is empty", path)
	}

	return token, nil
}
