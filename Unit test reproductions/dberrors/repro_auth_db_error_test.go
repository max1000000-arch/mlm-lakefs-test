package api_test

// Repro: valid credentials get HTTP 401 while the KV database is failing.
//
// The default embedded authenticator (BuiltinAuthenticator + BasicAuthService)
// returns raw KV errors when the database fails. AuthMiddleware -> writeAuthError
// only returns 500 for auth.ErrInternalServerError, which nothing in the embedded
// path produces, so a transient DB failure is reported as 401 "error authenticating
// request" to a client whose credentials are valid.

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gorilla/sessions"
	"github.com/treeverse/lakefs/pkg/api"
	"github.com/treeverse/lakefs/pkg/api/apigen"
	"github.com/treeverse/lakefs/pkg/auth"
	"github.com/treeverse/lakefs/pkg/auth/crypt"
	"github.com/treeverse/lakefs/pkg/auth/model"
	authparams "github.com/treeverse/lakefs/pkg/auth/params"
	"github.com/treeverse/lakefs/pkg/kv"
	"github.com/treeverse/lakefs/pkg/kv/kvtest"
	"github.com/treeverse/lakefs/pkg/logging"
)

// errDBDown imitates what pkg/kv/postgres returns when the connection fails.
var errDBDown = fmt.Errorf("postgres get: %w", errors.New("failed to connect to `host=postgres`: dial tcp: connection refused"))

// reproFailingGetStore fails Get for keys containing failSubstr while armed.
type reproFailingGetStore struct {
	kv.Store
	armed      atomic.Bool
	failSubstr []byte // nil/empty: fail every Get
}

func (s *reproFailingGetStore) Get(ctx context.Context, partitionKey, key []byte) (*kv.ValueWithPredicate, error) {
	if s.armed.Load() && (len(s.failSubstr) == 0 || bytes.Contains(key, s.failSubstr)) {
		return nil, errDBDown
	}
	return s.Store.Get(ctx, partitionKey, key)
}

func TestReproAuthMiddlewareDBErrorIsNot401(t *testing.T) {
	ctx := t.Context()
	logger := logging.FromContext(ctx)
	secret := []byte("some secret")

	cases := []struct {
		name       string
		failSubstr string // which KV Get fails while the DB is "down"
		useJWT     bool
	}{
		{name: "basic_auth/all_gets_fail", failSubstr: ""},
		{name: "basic_auth/user_lookup_fails", failSubstr: "users/"},
		{name: "jwt/user_lookup_fails", failSubstr: "users/", useJWT: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			store := &reproFailingGetStore{Store: kvtest.GetStore(ctx, t), failSubstr: []byte(tc.failSubstr)}
			// Cache disabled so every request goes to the DB (as after cache TTL expiry in production).
			authService := auth.NewBasicAuthService(store, crypt.NewSecretStore(secret), authparams.ServiceCache{Enabled: false}, logger)
			if _, err := authService.CreateUser(ctx, &model.User{Username: "admin", CreatedAt: time.Now()}); err != nil {
				t.Fatal("create user:", err)
			}
			cred, err := authService.CreateCredentials(ctx, "admin")
			if err != nil {
				t.Fatal("create credentials:", err)
			}
			token, err := auth.GenerateJWTLogin(secret, "admin", time.Now(), time.Now().Add(time.Hour))
			if err != nil {
				t.Fatal("generate jwt:", err)
			}

			swagger, err := apigen.GetSwagger()
			if err != nil {
				t.Fatal(err)
			}
			mw := api.AuthMiddleware(logger, swagger, auth.NewBuiltinAuthenticator(authService), authService,
				sessions.NewCookieStore(secret))
			handler := mw(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.WriteHeader(http.StatusOK)
			}))

			do := func(accessKey, secretKey string) int {
				req := httptest.NewRequest(http.MethodGet, "/api/v1/repositories", nil)
				if tc.useJWT {
					req.Header.Set("Authorization", "Bearer "+token)
				} else {
					req.SetBasicAuth(accessKey, secretKey)
				}
				rec := httptest.NewRecorder()
				handler.ServeHTTP(rec, req)
				t.Logf("HTTP %d %s", rec.Code, bytes.TrimSpace(rec.Body.Bytes()))
				return rec.Code
			}

			// Sanity: healthy DB, valid credentials -> 200; wrong secret -> 401.
			if code := do(cred.AccessKeyID, cred.SecretAccessKey); code != http.StatusOK {
				t.Fatalf("healthy DB, valid credentials: got %d, want 200", code)
			}
			if !tc.useJWT {
				if code := do(cred.AccessKeyID, "wrong-secret"); code != http.StatusUnauthorized {
					t.Fatalf("healthy DB, wrong secret: got %d, want 401", code)
				}
			}

			// Transient DB failure, same valid credentials.
			store.armed.Store(true)
			code := do(cred.AccessKeyID, cred.SecretAccessKey)
			store.armed.Store(false)
			if code < 500 {
				t.Errorf("DB failing, VALID credentials: got HTTP %d, want 5xx (retriable); "+
					"a 401 tells the client its credentials are wrong", code)
			}

			// DB recovered: same credentials work again (proves they were valid all along).
			if code := do(cred.AccessKeyID, cred.SecretAccessKey); code != http.StatusOK {
				t.Fatalf("DB recovered, valid credentials: got %d, want 200", code)
			}
		})
	}
}
