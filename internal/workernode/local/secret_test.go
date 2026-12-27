package local_test

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"os"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	v1 "github.com/pyvvo/funcd/api/types/v1alpha1"
	"github.com/pyvvo/funcd/internal/auth"
	kvmemory "github.com/pyvvo/funcd/internal/kvstore/memory"
	"github.com/pyvvo/funcd/internal/secrets"
	"github.com/pyvvo/funcd/internal/secrets/aesgcm"
	secretsvc "github.com/pyvvo/funcd/internal/services/secret"
	"github.com/pyvvo/funcd/internal/store"
	"github.com/pyvvo/funcd/internal/store/memory"
	"github.com/pyvvo/funcd/internal/workernode/local"
)

// secretPDP allows or denies every request, standing in for the PDP that answers the caller's secret::read on each
// bound Secret (ADR-0321).
type secretPDP bool

func (p secretPDP) Authorize(context.Context, auth.Request) (auth.Decision, error) {
	return auth.Decision{Allowed: bool(p)}, nil
}

// secretStore holds config Secret api-keys (STRIPE_KEY sk, MODE prod), Store connections and Functions names in team-a,
// each binding both.
func secretStore(t *testing.T, names ...v1.ObjectName) store.Store {
	t.Helper()
	st := store.New(memory.New())
	ctx := context.Background()
	obj, _ := v1.NewObject(v1.KindSecret)
	sec := obj.(*v1.Secret)
	sec.Name, sec.Namespace, sec.ResourceGroup = "api-keys", "team-a", "rg1"
	sec.Spec.Data = map[string][]byte{"STRIPE_KEY": []byte("sk"), "MODE": []byte("prod")}
	_, err := st.Create(ctx, sec)
	require.NoError(t, err)
	obj, _ = v1.NewObject(v1.KindSecret)
	conn := obj.(*v1.Secret)
	conn.Name, conn.Namespace, conn.ResourceGroup, conn.Spec.Type = "connections", "team-a", "rg1", v1.SecretTypeStore
	_, err = st.Create(ctx, conn)
	require.NoError(t, err)
	for _, n := range names {
		obj, _ := v1.NewObject(v1.KindFunction)
		fn := obj.(*v1.Function)
		fn.Name, fn.Namespace, fn.ResourceGroup = n, "team-a", "rg1"
		fn.Spec.Runtime, fn.Spec.Handler, fn.Spec.Image = "nodejs22", "handle", "file:///unused.mjs"
		fn.Spec.Bindings.Secret = []v1.ObjectName{"api-keys", "connections"}
		_, err := st.Create(ctx, fn)
		require.NoError(t, err)
	}
	return st
}

func secretFacade(t *testing.T, st store.Store, allow bool) *secretsvc.Facade {
	t.Helper()
	res, err := secrets.NewResolver(secrets.Deps{Store: st, Authorizer: secretPDP(allow)})
	require.NoError(t, err)
	sealer, err := secretsvc.NewSealer(secretsvc.ModeMemory, aesgcm.Keys{})
	require.NoError(t, err)
	kv := kvmemory.New()
	f, err := secretsvc.NewFacade(secretsvc.Deps{Store: st, Resolver: res, Entries: secretsvc.NewEntries(kv, sealer), KV: kv})
	require.NoError(t, err)
	return f
}

func secretHandler(t *testing.T, allow bool) http.Handler {
	t.Helper()
	return local.NewHandler(local.FunctionRef("team-a", "fn"), nil, nil, nil, nil, nil,
		local.WithFacets(local.SecretFacet(secretFacade(t, secretStore(t, "fn"), allow))))
}

// scenario: secret-read-from-funcd — GET /secret/{key} returns a bound Secret's value and GET /secret its sorted keys,
// resolved by funcd on the read (ADR-0249 Decision 2); scenario: secret-unbound — a key no bound Secret holds is 404.
func TestScenarioSecretReadFromFuncd(t *testing.T) {
	t.Parallel()
	h := secretHandler(t, true)

	rec := do(t, h, http.MethodGet, "/secret/STRIPE_KEY", "")
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	require.JSONEq(t, `{"value":"sk"}`, rec.Body.String())

	rec = do(t, h, http.MethodGet, "/secret", "")
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	require.JSONEq(t, `{"keys":["MODE","STRIPE_KEY"]}`, rec.Body.String())

	rec = do(t, h, http.MethodGet, "/secret/NOPE", "")
	require.Equal(t, http.StatusNotFound, rec.Code, rec.Body.String())
}

// A Function that binds no Secret lists an empty array, never null, and finds no key.
func TestSecretListWithNoBindingIsEmpty(t *testing.T) {
	t.Parallel()
	st := secretStore(t)
	obj, _ := v1.NewObject(v1.KindFunction)
	fn := obj.(*v1.Function)
	fn.Name, fn.Namespace, fn.ResourceGroup = "plain", "team-a", "rg1"
	fn.Spec.Runtime, fn.Spec.Handler, fn.Spec.Image = "nodejs22", "handle", "file:///unused.mjs"
	_, err := st.Create(context.Background(), fn)
	require.NoError(t, err)
	h := local.NewHandler(local.FunctionRef("team-a", "plain"), nil, nil, nil, nil, nil,
		local.WithFacets(local.SecretFacet(secretFacade(t, st, true))))

	rec := do(t, h, http.MethodGet, "/secret", "")
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	require.JSONEq(t, `{"keys":[]}`, rec.Body.String())
	require.Equal(t, http.StatusNotFound, do(t, h, http.MethodGet, "/secret/STRIPE_KEY", "").Code)
}

// scenario: secret-denied — an authorizer that denies the caller's Secret reads, which ADR-0321 asks per bound Secret as
// the Function, makes both routes 403.
func TestScenarioSecretDenied(t *testing.T) {
	t.Parallel()
	h := secretHandler(t, false)
	for _, path := range []string{"/secret/STRIPE_KEY", "/secret", "/secret/api-keys/STRIPE_KEY", "/secret/connections/a",
		"/secret?binding=connections"} {
		rec := do(t, h, http.MethodGet, path, "")
		require.Equal(t, http.StatusForbidden, rec.Code, "%s: %s", path, rec.Body.String())
	}
	rec := do(t, h, http.MethodPut, "/secret/connections/a", `{"value":"x"}`)
	require.Equal(t, http.StatusForbidden, rec.Code, "a denied secret::write: %s", rec.Body.String())
	rec = do(t, h, http.MethodDelete, "/secret/connections/a", "")
	require.Equal(t, http.StatusForbidden, rec.Code, "a denied secret::write: %s", rec.Body.String())
}

// GET, PUT and DELETE /secret/{binding}/{key...} read and write one key of a Store the caller binds, and
// GET /secret?binding=&prefix= lists them; a key is opaque, its slashes and dots included, sent raw or escaped. The
// delete of a missing key is 204, only a missing key is 404, and a Secret the caller does not bind is 403 (ADR-0379
// Decision 6).
func TestStoreRoutes(t *testing.T) {
	t.Parallel()
	h := secretHandler(t, true)
	for path, key := range map[string]string{"lea/drive/s42": "lea/drive/s42", "lea%2Fmail%2Fs7": "lea/mail/s7", "a//b": "a//b", "a/../b": "a/../b", "..": ".."} {
		rec := do(t, h, http.MethodPut, "/secret/connections/"+path, `{"value":"v:`+key+`"}`)
		require.Equal(t, http.StatusNoContent, rec.Code, "%s: %s", path, rec.Body.String())
		rec = do(t, h, http.MethodGet, "/secret/connections/"+path, "")
		require.Equal(t, http.StatusOK, rec.Code, "%s: %s", path, rec.Body.String())
		require.JSONEq(t, `{"value":"v:`+key+`"}`, rec.Body.String())
	}
	require.JSONEq(t, `{"keys":["..","a/../b","a//b","lea/drive/s42","lea/mail/s7"]}`, do(t, h, http.MethodGet, "/secret?binding=connections", "").Body.String())
	require.JSONEq(t, `{"keys":["lea/mail/s7"]}`, do(t, h, http.MethodGet, "/secret?binding=connections&prefix=lea%2Fm", "").Body.String())
	require.JSONEq(t, `{"keys":[]}`, do(t, h, http.MethodGet, "/secret?binding=connections&prefix=none", "").Body.String())
	require.JSONEq(t, `{"keys":["MODE","STRIPE_KEY"]}`, do(t, h, http.MethodGet, "/secret", "").Body.String(), "a list that names no Secret opens no Store")
	require.Equal(t, http.StatusNotFound, do(t, h, http.MethodGet, "/secret/lea%2Fdrive%2Fs42", "").Code)

	for range 2 {
		require.Equal(t, http.StatusNoContent, do(t, h, http.MethodDelete, "/secret/connections/lea/drive/s42", "").Code)
	}
	require.Equal(t, http.StatusNotFound, do(t, h, http.MethodGet, "/secret/connections/lea/drive/s42", "").Code)
	require.JSONEq(t, `{"value":"sk"}`, do(t, h, http.MethodGet, "/secret/api-keys/STRIPE_KEY", "").Body.String(), "a config Secret reads by name too")
	require.Equal(t, http.StatusNotFound, do(t, h, http.MethodGet, "/secret/api-keys/NOPE", "").Code)
	for _, method := range []string{http.MethodGet, http.MethodPut, http.MethodDelete} {
		rec := do(t, h, method, "/secret/other/TOKEN", `{"value":"t2"}`)
		require.Equal(t, http.StatusForbidden, rec.Code, "a Secret the caller does not bind: %s", rec.Body.String())
	}
}

// scenario: secret-write-checks-the-value — a value with a NUL or a body that is not {"value": …} is 400, a body over
// 1 MiB is 413, a config Secret takes no write (403), and a bound Secret that does not exist is 403, on a read too; none
// writes anything (ADR-0327 Decision 4, ADR-0379 Decisions 2 and 6).
func TestScenarioSecretWriteChecksTheValue(t *testing.T) {
	t.Parallel()
	st := secretStore(t, "fn")
	obj, _ := v1.NewObject(v1.KindFunction)
	gone := obj.(*v1.Function)
	gone.Name, gone.Namespace, gone.ResourceGroup = "gone", "team-a", "rg1"
	gone.Spec.Runtime, gone.Spec.Handler, gone.Spec.Image = "nodejs22", "handle", "file:///unused.mjs"
	gone.Spec.Bindings.Secret = []v1.ObjectName{"missing"}
	_, err := st.Create(context.Background(), gone)
	require.NoError(t, err)
	f := secretFacade(t, st, true)
	h := local.NewHandler(local.FunctionRef("team-a", "fn"), nil, nil, nil, nil, nil, local.WithFacets(local.SecretFacet(f)))

	for _, body := range []string{`{"value":"a\u0000b"}`, `not json`} {
		rec := do(t, h, http.MethodPut, "/secret/connections/TOKEN", body)
		require.Equal(t, http.StatusBadRequest, rec.Code, "%s: %s", body, rec.Body.String())
	}
	big := `{"value":"` + strings.Repeat("v", 1<<20) + `"}`
	require.Equal(t, http.StatusRequestEntityTooLarge, do(t, h, http.MethodPut, "/secret/connections/TOKEN", big).Code)
	rec := do(t, h, http.MethodPut, "/secret/api-keys/MODE", `{"value":"dev"}`)
	require.Equal(t, http.StatusForbidden, rec.Code, rec.Body.String())
	require.Contains(t, rec.Body.String(), "only a person changes")
	require.JSONEq(t, `{"value":"prod"}`, do(t, h, http.MethodGet, "/secret/MODE", "").Body.String())
	require.JSONEq(t, `{"keys":[]}`, do(t, h, http.MethodGet, "/secret?binding=connections", "").Body.String(), "nothing written")

	missing := local.NewHandler(local.FunctionRef("team-a", "gone"), nil, nil, nil, nil, nil, local.WithFacets(local.SecretFacet(f)))
	for _, tc := range []struct{ method, path string }{{http.MethodPut, "/secret/missing/TOKEN"}, {http.MethodGet, "/secret/missing/TOKEN"},
		{http.MethodGet, "/secret/TOKEN"}, {http.MethodGet, "/secret"}} {
		rec := do(t, missing, tc.method, tc.path, `{"value":"v"}`)
		require.Equal(t, http.StatusForbidden, rec.Code, "%s %s: %s", tc.method, tc.path, rec.Body.String())
	}
}

// scenario: secret-pooled-member — on a pool's local API each member reads the pool's Secrets as itself, a member
// that names its sibling reads the same Secrets, and a request naming no member is refused (ADR-0158).
func TestScenarioSecretPooledMember(t *testing.T) {
	t.Parallel()
	dir, err := os.MkdirTemp("", "fl") // not t.TempDir(): a unix socket path is capped near 104 bytes
	require.NoError(t, err)
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	st := secretStore(t, "a", "b")
	m := local.NewManager(dir, st, nil, nil, nil, slog.New(slog.DiscardHandler),
		local.WithFacets(local.SecretFacet(secretFacade(t, st, true))))
	t.Cleanup(m.Close)
	sock, err := m.PoolSocketFor("team-a", testPool, []v1.ObjectName{"a", "b"})
	require.NoError(t, err)
	c := unixClient(t, sock)

	read := func(member string) (int, string) {
		req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, "http://local/secret/STRIPE_KEY", http.NoBody)
		require.NoError(t, err)
		if member != "" {
			req.Header.Set(local.MemberHeader, member)
		}
		resp, err := c.Do(req)
		require.NoError(t, err)
		defer func() { _ = resp.Body.Close() }()
		body, err := io.ReadAll(resp.Body)
		require.NoError(t, err)
		var v struct {
			Value string `json:"value"`
		}
		_ = json.Unmarshal(body, &v)
		return resp.StatusCode, v.Value
	}
	for _, member := range []string{"a", "b"} {
		code, value := read(member)
		require.Equal(t, http.StatusOK, code, member)
		require.Equal(t, "sk", value, member)
	}
	code, _ := read("")
	require.Equal(t, http.StatusForbidden, code, "a request naming no member is refused")
}
