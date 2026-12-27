package v1alpha1

import (
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/pyvvo/funcd/api/fault"
)

func secretOf(spec SecretSpec) *Secret {
	return &Secret{TypeMeta: TypeMeta{APIVersion: KindSecret.GVK().APIVersion(), Kind: KindSecret},
		ObjectMeta: ObjectMeta{Name: "connections", Namespace: "data", ResourceGroup: "rg1"}, Spec: spec}
}

// ADR-0379 Decision 1: a config Secret holds data and takes no owner and no quota; a Store takes both and no data.
func TestSecretTypes(t *testing.T) {
	t.Parallel()
	data := map[string][]byte{"API_KEY": []byte("v")}
	quota := KVStoreQuota{SizeQuota: SizeQuota{MaxBytes: 1 << 20}, MaxKeyBytes: 256}
	for name, tc := range map[string]struct {
		spec SecretSpec
		want string
	}{
		"config by default":      {SecretSpec{Data: data}, ""},
		"config by name":         {SecretSpec{Type: SecretTypeOpaque, Data: data}, ""},
		"config with an owner":   {SecretSpec{Data: data, Owner: FunctionOwner("connect")}, "spec.owner applies to type Store"},
		"config with a quota":    {SecretSpec{Data: data, Quota: quota}, "spec.quota applies to type Store"},
		"Store":                  {SecretSpec{Type: SecretTypeStore}, ""},
		"Store with both":        {SecretSpec{Type: SecretTypeStore, Owner: JobOwner("stack"), Quota: quota}, ""},
		"Store with empty data":  {SecretSpec{Type: SecretTypeStore, Data: map[string][]byte{}}, ""},
		"Store with data":        {SecretSpec{Type: SecretTypeStore, Data: data}, "spec.data applies to type Opaque"},
		"Store with a bad owner": {SecretSpec{Type: SecretTypeStore, Owner: FunctionOwner("Not_A_Name")}, "spec.owner"},
		"Store with a bad quota": {SecretSpec{Type: SecretTypeStore, Quota: KVStoreQuota{MaxKeyBytes: MaxKeyBytesLimit + 1}}, "spec.quota.maxKeyBytes"},
		"another type":           {SecretSpec{Type: "store"}, `spec.type "store" must be "Opaque" or "Store"`},
	} {
		err := secretOf(tc.spec).Validate()
		if tc.want == "" {
			require.NoError(t, err, name)
			continue
		}
		require.Equal(t, fault.Invalid, fault.KindOf(err), "%s: %v", name, err)
		require.ErrorContains(t, err, tc.want, name)
	}
}

// A config Secret goes out with no status, a Store with its own.
func TestSecretStatusIsAStoresOnly(t *testing.T) {
	t.Parallel()
	b, err := json.Marshal(secretOf(SecretSpec{Data: map[string][]byte{"K": []byte("v")}}))
	require.NoError(t, err)
	require.NotContains(t, string(b), "status")
	store := secretOf(SecretSpec{Type: SecretTypeStore})
	store.GetStatus().Phase = PhaseReady
	b, err = json.Marshal(store)
	require.NoError(t, err)
	require.Contains(t, string(b), `"status":{"phase":"Ready"`)
}

// ADR-0379 Decision 8: an entry with type Store defines the Store; its keys are refused but in an App, for a Store that
// one of the App's Jobs owns; a Store's fields need the type; a Lake defines none.
func TestDefinedStoreAtARoot(t *testing.T) {
	t.Parallel()
	store := func(edit func(*SecretDeclaration)) []SecretDeclaration {
		d := SecretDeclaration{Name: "outputs", Type: SecretTypeStore}
		if edit != nil {
			edit(&d)
		}
		return []SecretDeclaration{d}
	}
	keyed := store(func(d *SecretDeclaration) { d.Keys, d.Owner = []string{"FRP_TOKEN"}, JobOwner("stack") })
	meta := ObjectMeta{Name: "hub", Namespace: "data", ResourceGroup: "rg1"}
	fn := func(decls []SecretDeclaration) error {
		return (&Function{TypeMeta: typeMetaFor(KindFunction), ObjectMeta: meta, Spec: FunctionSpec{Runtime: "nodejs22",
			Handler: "handle", Image: "oci://x/fn:1", SecretDeclarations: decls}}).Validate()
	}
	app := func(decls []SecretDeclaration) error {
		a := configApp(func(a *App) {
			a.Spec.Secrets = append(a.Spec.Secrets, decls...)
			a.Spec.Jobs = append(a.Spec.Jobs, AppJob{Ref: "stack"})
		})
		return a.Validate()
	}
	lake := func(decls []SecretDeclaration) error {
		return (&Lake{TypeMeta: typeMetaFor(KindLake), ObjectMeta: meta, Spec: LakeSpec{Location: LakeLocation{Bucket: "b", Prefix: "p"},
			Bindings: LakeBindings{Blob: []FunctionBlob{{Alias: "lake", Bucket: "b", Prefix: "p"}}}, SecretDeclarations: decls}}).Validate()
	}
	workflow := func(decls []SecretDeclaration) error {
		return (&Workflow{TypeMeta: typeMetaFor(KindWorkflow), ObjectMeta: meta, Spec: WorkflowSpec{SecretDeclarations: decls,
			Steps: []WorkflowStep{{Name: "ingest", Function: &FunctionStep{Image: "oci://x/fn:1"}}}}}).Validate()
	}
	for name, tc := range map[string]struct {
		validate func([]SecretDeclaration) error
		decls    []SecretDeclaration
		want     string
	}{
		"a Workflow's, a role's to write":   {workflow, store(nil), ""},
		"a Workflow's, its step's":          {workflow, store(func(d *SecretDeclaration) { d.Owner = FunctionOwner("ingest") }), ""},
		"a Workflow's, no step's":           {workflow, store(func(d *SecretDeclaration) { d.Owner = FunctionOwner("typo") }), `spec.secrets[0].owner Function "typo" is not a step`},
		"a Workflow's, a Job's":             {workflow, store(func(d *SecretDeclaration) { d.Owner = JobOwner("stack") }), `spec.secrets[0].owner Job "stack" names a Job, which a Workflow does not declare`},
		"a Function's":                      {fn, store(func(d *SecretDeclaration) { d.Deletion = DeletionDelete }), ""},
		"a Function's with keys":            {fn, keyed, "spec.secrets[0].keys: the Store that this entry defines starts empty"},
		"an App's":                          {app, store(func(d *SecretDeclaration) { d.Owner = FunctionOwner("todo-api") }), ""},
		"an App's, its Job's, with keys":    {app, keyed, ""},
		"an App's, its Function's, keys":    {app, store(func(d *SecretDeclaration) { d.Keys, d.Owner = []string{"K"}, FunctionOwner("todo-api") }), "spec.secrets[1].keys"},
		"an App's, another Job's, keys":     {app, store(func(d *SecretDeclaration) { d.Keys, d.Owner = []string{"K"}, JobOwner("other") }), "spec.secrets[1].keys"},
		"an App's with a bad owner":         {app, store(func(d *SecretDeclaration) { d.Owner = LakeOwner("sales") }), "spec.secrets[1].owner"},
		"an App's with a bad deletion":      {app, store(func(d *SecretDeclaration) { d.Deletion = "purge" }), `spec.secrets[1].deletion "purge"`},
		"a Lake's":                          {lake, store(nil), "spec.secrets[0].type: a Lake defines no Store"},
		"type Opaque":                       {fn, []SecretDeclaration{{Name: "s", Type: SecretTypeOpaque}}, `spec.secrets[0].type "Opaque" must be "Store"`},
		"an owner without the type":         {fn, []SecretDeclaration{{Name: "s", Owner: FunctionOwner("hub")}}, "spec.secrets[0] sets owner, deletion or quota without type Store"},
		"a declared one and a defined twin": {fn, append(store(nil), SecretDeclaration{Name: "outputs"}), `spec.secrets[1] repeats the name "outputs"`},
	} {
		err := tc.validate(tc.decls)
		if tc.want == "" {
			require.NoError(t, err, name)
			continue
		}
		require.Equal(t, fault.Invalid, fault.KindOf(err), "%s: %v", name, err)
		require.ErrorContains(t, err, tc.want, name)
	}
}

// An App's Store is one of its parts, among its stores; a declared Secret is none.
func TestAppStoreIsAPart(t *testing.T) {
	t.Parallel()
	a := configApp(func(a *App) {
		a.Spec.Secrets = append(a.Spec.Secrets, SecretDeclaration{Name: "connections", Type: SecretTypeStore, Owner: FunctionOwner("todo-api"),
			Quota: KVStoreQuota{MaxKeyBytes: 256}})
	})
	var stores []*Secret
	for _, p := range a.Parts() {
		if s, ok := p.(*Secret); ok {
			stores = append(stores, s)
		}
	}
	require.Len(t, stores, 1)
	require.Equal(t, SecretSpec{Type: SecretTypeStore, Owner: FunctionOwner("todo-api"), Quota: KVStoreQuota{MaxKeyBytes: 256}}, stores[0].Spec)
	require.Equal(t, a.ResourceGroup, stores[0].ResourceGroup)
}
