package controlplane_test

import (
	"context"
	"net/http"
	"testing"

	"github.com/stretchr/testify/require"

	v1 "github.com/pyvvo/funcd/api/types/v1alpha1"
	"github.com/pyvvo/funcd/internal/auth"
	"github.com/pyvvo/funcd/internal/controlplane"
	"github.com/pyvvo/funcd/internal/controlplane/middleware"
	"github.com/pyvvo/funcd/internal/store"
	"github.com/pyvvo/funcd/internal/store/memory"
)

// storeOf builds a Bucket, a SQLDatabase or a Secret of type Store of kvNS carrying refs.
func storeOf(kind v1.Kind, name v1.ObjectName, refs ...v1.OwnerReference) v1.Object {
	meta := v1.ObjectMeta{Name: name, Namespace: kvNS, ResourceGroup: "rg1", OwnerReferences: refs}
	if kind == v1.KindBucket {
		return &v1.Bucket{TypeMeta: v1.TypeMeta{APIVersion: v1.KindBucket.GVK().APIVersion(), Kind: v1.KindBucket}, ObjectMeta: meta}
	}
	if kind == v1.KindSecret {
		return &v1.Secret{TypeMeta: v1.TypeMeta{APIVersion: v1.KindSecret.GVK().APIVersion(), Kind: v1.KindSecret}, ObjectMeta: meta,
			Spec: v1.SecretSpec{Type: v1.SecretTypeStore}}
	}
	return &v1.SQLDatabase{TypeMeta: v1.TypeMeta{APIVersion: v1.KindSQLDatabase.GVK().APIVersion(), Kind: v1.KindSQLDatabase}, ObjectMeta: meta}
}

// ADR-0248 Decision 3: the replace guard covers Buckets, SQLDatabases and Secrets of type Store (ADR-0379 Decision 9) as
// it covers KVStores, so no user apply replaces a store a live owner made; a marker naming a deleted maker stays
// editable, and so does a config Secret that a live object made.
func TestReplaceGuardCoversEveryStoreKind(t *testing.T) {
	t.Parallel()
	st := store.New(memory.New())
	t.Cleanup(func() { _ = st.Close() })
	srv, err := controlplane.NewServer(controlplane.Deps{
		Store: st,
		Authorizer: pairAuthorizer{"operator": {
			{auth.VerbGet, v1.KindBucket}, {auth.VerbUpdate, v1.KindBucket},
			{auth.VerbGet, v1.KindSQLDatabase}, {auth.VerbUpdate, v1.KindSQLDatabase},
			{auth.VerbGet, v1.KindSecret}, {auth.VerbUpdate, v1.KindSecret},
		}},
		Credentials: middleware.NewStaticCredentials(map[string]auth.Identity{
			"operator-token": {Subject: "operator", Role: auth.RoleDeveloper, Namespaces: []v1.NamespaceName{kvNS}},
		}),
	})
	require.NoError(t, err)
	wf := kvWorkflow(t, st, "cache", v1.DeletionRetain)
	for kind, plural := range map[v1.Kind]string{v1.KindBucket: "buckets", v1.KindSQLDatabase: "sqldatabases", v1.KindSecret: "secrets"} {
		for name, ref := range map[v1.ObjectName]v1.OwnerReference{"made": markerOf(wf.Name, wf.UID), "orphan": markerOf("ghost", "gone")} {
			_, err := st.Create(context.Background(), storeOf(kind, name, ref))
			require.NoError(t, err)
		}
		path := "/apis/funcd.io/v1alpha1/namespaces/" + string(kvNS) + "/" + plural + "/"
		rec := do(t, srv, http.MethodPut, path+"made", "operator-token", encode(t, storeOf(kind, "made")))
		require.Equal(t, http.StatusConflict, rec.Code, "%s: %s", kind, rec.Body.String())
		require.Contains(t, problem(t, rec.Body.Bytes()).Detail, "is managed by Workflow/w")
		rec = do(t, srv, http.MethodPut, path+"orphan", "operator-token", encode(t, storeOf(kind, "orphan")))
		require.Equal(t, http.StatusOK, rec.Code, "%s: a dead maker's store stays editable: %s", kind, rec.Body.String())
	}
	config := func(refs ...v1.OwnerReference) *v1.Secret {
		s := storeOf(v1.KindSecret, "client", refs...).(*v1.Secret)
		s.Spec = v1.SecretSpec{Data: map[string][]byte{"ID": []byte("web")}}
		return s
	}
	_, err = st.Create(context.Background(), config(markerOf(wf.Name, wf.UID)))
	require.NoError(t, err)
	rec := do(t, srv, http.MethodPut, "/apis/funcd.io/v1alpha1/namespaces/"+string(kvNS)+"/secrets/client", "operator-token", encode(t, config()))
	require.Equal(t, http.StatusOK, rec.Code, "a config Secret stays a person's to edit: %s", rec.Body.String())
}
