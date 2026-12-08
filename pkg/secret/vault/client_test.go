package vault

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	authenticationv1 "k8s.io/api/authentication/v1"
	corev1 "k8s.io/api/core/v1"
	k8serrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	ctrlclient "sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	"github.com/percona/percona-server-mongodb-operator/pkg/secret"
)

// fakeVaultLogin serves the Vault Kubernetes auth login endpoint and records
// every request it receives.
type fakeVaultLogin struct {
	requests atomic.Int32
	jwt      atomic.Value
	role     atomic.Value
}

func (f *fakeVaultLogin) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.requests.Add(1)
	if r.URL.Path != "/v1/auth/kubernetes/login" {
		http.NotFound(w, r)
		return
	}
	var body struct {
		JWT  string `json:"jwt"`
		Role string `json:"role"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	f.jwt.Store(body.JWT)
	f.role.Store(body.Role)
	_, _ = w.Write([]byte(`{"auth":{"client_token":"vault-client-token"}}`))
}

// tokenCall records the arguments of a token subresource request.
type tokenCall struct {
	obj  ctrlclient.Object
	spec authenticationv1.TokenRequestSpec
}

// newTokenFakeClient returns a fake client whose token subresource answers
// with token and err. Every request is recorded in calls.
func newTokenFakeClient(t *testing.T, token string, err error, calls *[]tokenCall) ctrlclient.Client {
	t.Helper()

	scheme := runtime.NewScheme()
	require.NoError(t, corev1.AddToScheme(scheme))
	require.NoError(t, authenticationv1.AddToScheme(scheme))

	return fake.NewClientBuilder().
		WithScheme(scheme).
		WithInterceptorFuncs(interceptor.Funcs{
			SubResourceCreate: func(ctx context.Context, c ctrlclient.Client, subResourceName string, obj ctrlclient.Object, subResource ctrlclient.Object, opts ...ctrlclient.SubResourceCreateOption) error {
				tr, ok := subResource.(*authenticationv1.TokenRequest)
				if subResourceName != "token" || !ok {
					return c.SubResource(subResourceName).Create(ctx, obj, subResource, opts...)
				}
				*calls = append(*calls, tokenCall{obj: obj, spec: tr.Spec})
				if err != nil {
					return err
				}
				tr.Status.Token = token
				return nil
			},
		}).
		Build()
}

func TestNewClient_KubernetesAuth(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name               string
		crVersion          string
		serviceAccountName string
		token              string
		tokenErr           error

		wantErr          string
		wantCritical     bool
		wantTokenRequest bool
		wantLogin        bool
	}{
		{
			name:         "no serviceAccountName is a critical error since 1.24.0",
			crVersion:    "1.24.0",
			wantErr:      "spec.vault.syncUsers.serviceAccountName must be set",
			wantCritical: true,
		},
		{
			name:      "no serviceAccountName before 1.24.0 is not critical so the reconcile goes on",
			crVersion: "1.23.0",
			wantErr:   "spec.vault.syncUsers.serviceAccountName must be set",
		},
		{
			name:               "logs in with a Vault-audience token of the service account",
			crVersion:          "1.24.0",
			serviceAccountName: "vault-sync",
			token:              "minted-vault-token",
			wantTokenRequest:   true,
			wantLogin:          true,
		},
		{
			name:               "missing service account is a critical error",
			crVersion:          "1.24.0",
			serviceAccountName: "vault-sync",
			tokenErr:           k8serrors.NewNotFound(schema.GroupResource{Resource: "serviceaccounts"}, "vault-sync"),
			wantErr:            `request token for service account vault-sync`,
			wantCritical:       true,
			wantTokenRequest:   true,
		},
		{
			name:               "forbidden token request is retried, not critical",
			crVersion:          "1.24.0",
			serviceAccountName: "vault-sync",
			tokenErr:           k8serrors.NewForbidden(schema.GroupResource{Resource: "serviceaccounts/token"}, "vault-sync", nil),
			wantErr:            "is forbidden",
			wantTokenRequest:   true,
		},
		{
			// The Vault library reads the operator's own token from disk when
			// it gets an empty one, so an empty token must never reach it.
			name:               "empty token is rejected before login",
			crVersion:          "1.24.0",
			serviceAccountName: "vault-sync",
			token:              "",
			wantErr:            "empty token returned for service account vault-sync",
			wantTokenRequest:   true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			srv := new(fakeVaultLogin)
			ts := httptest.NewServer(srv)
			t.Cleanup(ts.Close)

			cr := newCluster("cr", "tenant")
			cr.Spec.CRVersion = tt.crVersion
			cr.Spec.VaultSpec.EndpointURL = ts.URL
			cr.Spec.VaultSpec.SyncUsersSpec.ServiceAccountName = tt.serviceAccountName

			var calls []tokenCall
			cl := newTokenFakeClient(t, tt.token, tt.tokenErr, &calls)

			v, err := newClient(t.Context(), cl, cr)

			if tt.wantErr != "" {
				require.Error(t, err)
				assert.Nil(t, v)
				assert.Contains(t, err.Error(), tt.wantErr)
				assert.Equal(t, tt.wantCritical, secret.IsCriticalErr(err), "critical error: %v", err)
			} else {
				require.NoError(t, err)
				require.NotNil(t, v)
			}

			if !tt.wantTokenRequest {
				assert.Empty(t, calls)
			} else {
				require.Len(t, calls, 1)
				sa, ok := calls[0].obj.(*corev1.ServiceAccount)
				require.True(t, ok, "token requested for %T, want *corev1.ServiceAccount", calls[0].obj)
				assert.Equal(t, tt.serviceAccountName, sa.Name)
				assert.Equal(t, "tenant", sa.Namespace)
				assert.Equal(t, []string{"vault"}, calls[0].spec.Audiences)
				require.NotNil(t, calls[0].spec.ExpirationSeconds)
				assert.Equal(t, int64(600), *calls[0].spec.ExpirationSeconds)
			}

			if !tt.wantLogin {
				assert.Zero(t, srv.requests.Load(), "the operator must not send anything to the Vault endpoint")
				return
			}
			assert.Equal(t, int32(1), srv.requests.Load())
			assert.Equal(t, tt.token, srv.jwt.Load())
			assert.Equal(t, "my-role", srv.role.Load())
		})
	}
}
