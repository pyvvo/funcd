//go:build e2e

package funcd_test

import (
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	v1 "github.com/pyvvo/funcd/api/types/v1alpha1"
	"github.com/pyvvo/funcd/internal/secrets/aesgcm"
	secretsvc "github.com/pyvvo/funcd/internal/services/secret"
	"github.com/pyvvo/funcd/pkg/funcd"
)

// secretsHandler runs the op a call posts: a put or a del of a key of Secret secret, a get of that key, a list of its
// keys under a prefix, any, a get that names no Secret, or pid, the worker's process. A refusal is an answer.
const secretsHandler = `export async function handle(ctx, event) {
  const { op, secret = 'connections', key, value } = event.data ?? {};
  try {
    switch (op) {
      case 'put': await ctx.secret.put(secret, key, value); return {};
      case 'del': await ctx.secret.del(secret, key); return {};
      case 'list': return { keys: await ctx.secret.list(secret, key) };
      case 'any': return { value: (await ctx.secret.get(key)) ?? null };
      case 'pid': return { value: String(process.pid) };
      default: return { value: (await ctx.secret.get(secret, key)) ?? null };
    }
  } catch (e) { return { error: String(e?.message ?? e) }; }
}
`

type secretOp struct {
	Op     string `json:"op"`
	Secret string `json:"secret,omitempty"`
	Key    string `json:"key"`
	Value  string `json:"value,omitempty"`
}

type secretAnswer struct {
	Keys  []string `json:"keys"`
	Value *string  `json:"value"`
	Error string   `json:"error"`
}

// secretCall has Function fn run op.
func (e *gcEnv) secretCall(t *testing.T, fn string, op secretOp) secretAnswer {
	t.Helper()
	body, err := json.Marshal(op)
	require.NoError(t, err)
	resp, err := http.Post(e.dp+"/function/"+fn, "application/json", strings.NewReader(string(body)))
	require.NoError(t, err)
	defer func() { _ = resp.Body.Close() }()
	raw, _ := io.ReadAll(resp.Body)
	require.Equal(t, http.StatusOK, resp.StatusCode, "%s: %s", fn, raw)
	var a secretAnswer
	require.NoError(t, json.Unmarshal(raw, &a), "%s: %s", fn, raw)
	return a
}

func (e *gcEnv) secretValue(t *testing.T, fn string, op secretOp) string {
	t.Helper()
	a := e.secretCall(t, fn, op)
	require.Empty(t, a.Error)
	require.NotNil(t, a.Value, "%s finds %s", fn, op.Key)
	return *a.Value
}

// hubApp is App hub at version, on img: the Store connections that Function connect owns, and connect and sync, which
// bind it and the config Secret bank-api.
func hubApp(version, img string) *v1.App {
	fn := func(name v1.ObjectName) v1.AppFunction {
		return v1.AppFunction{Name: name, FunctionSpec: v1.FunctionSpec{Runtime: "nodejs22", Handler: "handle", Image: img,
			Scaling: v1.Scaling{MinReplicas: 1}, Bindings: v1.FunctionBindings{Secret: []v1.ObjectName{"connections", "bank-api"}}}}
	}
	return &v1.App{
		TypeMeta:   v1.TypeMeta{APIVersion: v1.KindApp.GVK().APIVersion(), Kind: v1.KindApp},
		ObjectMeta: v1.ObjectMeta{Name: "hub", Namespace: "default", ResourceGroup: "rg1"},
		Spec: v1.AppSpec{Version: version,
			Secrets: []v1.SecretDeclaration{{Name: "connections", Type: v1.SecretTypeStore, Owner: v1.FunctionOwner("connect")},
				{Name: "bank-api", Keys: []string{"API_KEY"}}},
			Functions: []v1.AppFunction{fn("connect"), fn("sync")}},
	}
}

func bankAPI() *v1.Secret {
	return &v1.Secret{TypeMeta: v1.TypeMeta{APIVersion: v1.KindSecret.GVK().APIVersion(), Kind: v1.KindSecret},
		ObjectMeta: v1.ObjectMeta{Name: "bank-api", Namespace: "default", ResourceGroup: "rg1"},
		Spec:       v1.SecretSpec{Data: map[string][]byte{"API_KEY": []byte("k1")}}}
}

// startHub runs App hub at version 1.0.0, both Functions Ready.
func startHub(t *testing.T, opts ...funcd.Option) *gcEnv {
	t.Helper()
	e := startGC(t, opts...)
	e.apply(t, bankAPI())
	writeStep(t, e.src, "hub", secretsHandler)
	e.apply(t, hubApp("1.0.0", pushStepImage(t, e.layout, e.src, "hub")))
	e.waitApp(t, "hub", v1.ConditionTrue, "", appWithin)
	return e
}

const leaEntry = "lea/drive/s42"

// scenario: store-entry-round-trip — connect, the Store's owner, puts an entry; sync's next read by name returns it and
// a list by prefix names it; a read that names no Secret does not find it; the API's answer for the Store holds none of
// it; a delete ends it.
func TestScenarioStoreEntryRoundTrip(t *testing.T) {
	t.Parallel()
	e := startHub(t)
	require.Nil(t, e.secretCall(t, "sync", secretOp{Op: "get", Key: leaEntry}).Value, "a new Store is empty")
	require.Empty(t, e.secretCall(t, "sync", secretOp{Op: "list"}).Keys)

	require.Equal(t, secretAnswer{}, e.secretCall(t, "connect", secretOp{Op: "put", Key: leaEntry, Value: "token-1"}))
	require.Equal(t, secretAnswer{}, e.secretCall(t, "connect", secretOp{Op: "put", Key: "max/drive/s7", Value: "token-2"}))
	require.Equal(t, "token-1", e.secretValue(t, "sync", secretOp{Op: "get", Key: leaEntry}))
	require.Equal(t, []string{leaEntry}, e.secretCall(t, "sync", secretOp{Op: "list", Key: "lea/"}).Keys)
	require.Equal(t, secretAnswer{}, e.secretCall(t, "sync", secretOp{Op: "any", Key: leaEntry}), "a read that names no Secret opens no Store")
	require.Equal(t, "k1", e.secretValue(t, "sync", secretOp{Op: "any", Key: "API_KEY"}))

	stored, err := json.Marshal(e.object(t, v1.KindSecret, "connections"))
	require.NoError(t, err)
	require.NotContains(t, string(stored), "token-1")
	require.NotContains(t, string(stored), "lea")

	require.Contains(t, e.secretCall(t, "sync", secretOp{Op: "del", Key: leaEntry}).Error, "403", "sync is no writer")
	require.Equal(t, secretAnswer{}, e.secretCall(t, "connect", secretOp{Op: "del", Key: leaEntry}))
	require.Equal(t, secretAnswer{}, e.secretCall(t, "sync", secretOp{Op: "get", Key: leaEntry}))
	require.Equal(t, []string{"max/drive/s7"}, e.secretCall(t, "sync", secretOp{Op: "list"}).Keys)
}

// scenario: config-secret-refuses-a-write — connect, though it holds Secret Data Writer on the namespace, writes no
// config Secret, and the refusal says why; a config Secret with an owner and a Store with data are refused at apply.
func TestScenarioConfigSecretRefusesAWrite(t *testing.T) {
	t.Parallel()
	e := startHub(t)
	obj, _ := v1.NewObject(v1.KindRolesAssignment)
	grant := obj.(*v1.RolesAssignment)
	grant.Name, grant.Namespace, grant.ResourceGroup = "connect-writes-all", "default", "rg1"
	grant.Spec.Principal = &v1.PrincipalRef{Kind: v1.PrincipalKindFunction, Name: "connect"}
	grant.Spec.Assignments = []v1.AssignmentEntry{{RoleRef: v1.RoleRef{Kind: v1.RoleRefKindBuiltin, Name: "Secret Data Writer"},
		Scope: &v1.ScopeRef{Kind: v1.ScopeKindNamespace}}}
	e.apply(t, grant)

	for _, op := range []string{"put", "del"} {
		got := e.secretCall(t, "connect", secretOp{Op: op, Secret: "bank-api", Key: "API_KEY", Value: "k2"})
		require.Contains(t, got.Error, "403", op)
		require.Contains(t, got.Error, "only a person changes", op)
	}
	require.Equal(t, "k1", e.secretValue(t, "sync", secretOp{Op: "get", Secret: "bank-api", Key: "API_KEY"}))

	owned := bankAPI()
	owned.Spec.Owner = v1.FunctionOwner("connect")
	_, err := e.c.Apply(e.ctx, owned)
	require.ErrorContains(t, err, "spec.owner applies to type Store")
	filled := bankAPI()
	filled.Name, filled.Spec.Type = "tokens", v1.SecretTypeStore
	_, err = e.c.Apply(e.ctx, filled)
	require.ErrorContains(t, err, "spec.data")
}

// scenario: apply-keeps-entries — the entries of connections outlast an apply of App hub as it is, its deploy at a new
// version on a new image, with the Store's quota changed, and its deletion, since a defined Store is retained by
// default; a hub created again names it, as a KVStore's ref does.
func TestScenarioApplyKeepsEntries(t *testing.T) {
	t.Parallel()
	e := startHub(t)
	require.Equal(t, secretAnswer{}, e.secretCall(t, "connect", secretOp{Op: "put", Key: leaEntry, Value: "token-1"}))
	e.apply(t, hubApp("1.0.0", pushStepImage(t, e.layout, e.src, "hub")))
	require.Equal(t, "token-1", e.secretValue(t, "sync", secretOp{Op: "get", Key: leaEntry}))

	writeStep(t, e.src, "hub-2", secretsHandler+"// version 2\n")
	next := hubApp("2.0.0", pushStepImage(t, e.layout, e.src, "hub-2"))
	next.Spec.Secrets[0].Quota.MaxValueBytes = 8 << 10
	e.apply(t, next)
	require.Eventually(t, func() bool { return e.app(t, "hub").Status.CurrentRevision == "hub-2" }, appWithin, stackTick, "hub is deployed")
	require.Equal(t, next.Spec.Secrets[0].Quota, e.object(t, v1.KindSecret, "connections").(*v1.Secret).Spec.Quota)
	require.Equal(t, "token-1", e.secretValue(t, "sync", secretOp{Op: "get", Key: leaEntry}))
	require.Equal(t, []string{leaEntry}, e.secretCall(t, "connect", secretOp{Op: "list"}).Keys)

	e.del(t, v1.KindApp, "hub")
	e.waitGone(t, v1.KindFunction, "connect", "sync")
	require.True(t, e.exists(t, v1.KindSecret, "connections"), "the Store stays")
	again := hubApp("1.0.0", pushStepImage(t, e.layout, e.src, "hub"))
	again.Spec.Secrets[0] = v1.SecretDeclaration{Name: "connections"}
	e.apply(t, again)
	e.waitApp(t, "hub", v1.ConditionTrue, "", appWithin)
	require.Equal(t, "token-1", e.secretValue(t, "sync", secretOp{Op: "get", Key: leaEntry}), "a new hub that names the Store reads it")
}

// ADR-0379 Decisions 5 and 11: on a server with no Secrets key, the Store is Pending and says what to set, and the
// Functions that bind it are not ready, their call refused rather than their value lost.
func TestStoreOfAServerWithNoKey(t *testing.T) {
	t.Parallel()
	e := startGC(t, funcd.WithSecretStores(secretsvc.ModeNoKey, aesgcm.Keys{}))
	e.apply(t, bankAPI())
	writeStep(t, e.src, "hub", secretsHandler)
	e.apply(t, hubApp("1.0.0", pushStepImage(t, e.layout, e.src, "hub")))
	e.waitExists(t, v1.KindSecret, "connections")
	e.waitExists(t, v1.KindFunction, "connect")
	require.Eventually(t, func() bool {
		c, _ := e.object(t, v1.KindSecret, "connections").(*v1.Secret).Status.Conditions.Get("Ready")
		return c.Reason == secretsvc.ReasonEncryptionKeyMissing && strings.Contains(c.Message, "set secrets.encryptionKeyFile")
	}, appWithin, stackTick)
	require.Eventually(t, func() bool {
		c, _ := e.object(t, v1.KindFunction, "connect").(*v1.Function).Status.Conditions.Get("RevisionReady")
		return c.Reason == "DependencyNotReady" && strings.Contains(c.Message, `Store "connections" is not Ready`)
	}, appWithin, stackTick)
}

// A defined Store with deletion: delete goes with its App, its entries too.
func TestDefinedStoreGoesWithItsApp(t *testing.T) {
	t.Parallel()
	e := startHub(t)
	a := hubApp("1.0.0", pushStepImage(t, e.layout, e.src, "hub"))
	a.Spec.Secrets[0].Deletion = v1.DeletionDelete
	e.apply(t, a)
	e.waitApp(t, "hub", v1.ConditionTrue, "", appWithin)
	require.Equal(t, secretAnswer{}, e.secretCall(t, "connect", secretOp{Op: "put", Key: leaEntry, Value: "token-1"}))
	records := func() []string {
		keys, err := e.kv.List(e.ctx, secretsvc.Stores.Prefix("default", "connections"))
		require.NoError(t, err)
		return keys
	}
	require.Len(t, records(), 1)
	e.del(t, v1.KindApp, "hub")
	e.waitGone(t, v1.KindSecret, "connections")
	require.Eventually(t, func() bool { return len(records()) == 0 }, appWithin, stackTick, "its entries go too")
}
