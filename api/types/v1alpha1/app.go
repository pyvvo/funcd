package v1alpha1

import (
	"cmp"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"reflect"
	"slices"
	"strings"

	"github.com/Masterminds/semver/v3"
	huma "github.com/danielgtaylor/huma/v2"

	"github.com/pyvvo/funcd/api/fault"
)

// maxAppNameLength keeps a later <app>-<number> name a DNS label (ADR-0199 Decision 1).
const maxAppNameLength = 52

// maxAppConfigMapNameLength keeps a defined ConfigMap's stored name, <name>-<10 hex>, a DNS label (ADR-0213 Decision 2).
const maxAppConfigMapNameLength = 52

// App is a namespaced, status-bearing resource that declares a whole app in typed sections (ADR-0199, F113): the
// App reconciler writes its parts, reports one status and prunes what a new spec drops; the owner GC removes the tree
// on delete and keeps the data of a retained store.
type App struct {
	TypeMeta   `json:",inline"`
	ObjectMeta `json:"metadata"`
	Spec       AppSpec   `json:"spec"`
	Status     AppStatus `json:"status,omitempty"`
}

// AppSpec is the App's parts, one section per kind: configMaps first, so a ConfigMap is written before the parts that
// name it (ADR-0213 Decision 4), then the other sections in this order (Decision 2).
type AppSpec struct {
	// Version is a free label; a requirement's range matches it only when it is a SemVer 2.0.0 version (ADR-0219).
	Version string `json:"version,omitempty" doc:"A free label for this version of the App, shown by funcdctl app history and passed to the hooks; funcdctl app deploy sets it to the template's version. A range in another App's spec.requires matches it only when it is a SemVer 2.0.0 version, such as 1.4.0 with no v prefix."`
	// Paused stops every write of the App (ADR-0212); it is not part of an AppRevision.
	Paused bool `json:"paused,omitempty" doc:"While true, funcd only sets the App's Paused condition: it creates no revision, writes or deletes no part and calls no hook. Changing it creates no revision, and a rollout in progress gets a full app.upgradeTimeout again on resume. An apply without it resumes the App; funcdctl app deploy and app rollback keep it as it is."`
	// Requires names the shared Apps of this namespace that this App needs before it rolls out (ADR-0219).
	Requires []AppRequirement `json:"requires,omitempty" doc:"The Apps of this namespace that this App needs. A new revision waits, with no time limit and no part written, until each one exists, is Ready with its spec rolled out and has a spec.version in the range. An App this one requires cannot be deleted, nor updated from inside the range to outside it once this App has started a rollout, and a requirement cycle is refused."`
	KV       []KVStoreEntry   `json:"kv,omitempty" doc:"The KVStores that the App declares or refers to; no two entries name the same one. A store that an earlier App of this name kept is not this App's: refer to it with a ref entry, since declaring it by name stops the rollout with ChildNotOwned."`
	Buckets  []BucketEntry    `json:"buckets,omitempty" doc:"The Buckets that the App declares or refers to; no two entries name the same one. A Bucket that an earlier App of this name kept is not this App's: refer to it with a ref entry, since declaring it by name stops the rollout with ChildNotOwned."`
	// SQL declares the App's SQL databases (ADR-0236), stores like kv and buckets.
	SQL []SQLDatabaseEntry `json:"sql,omitempty" doc:"The SQLDatabases that the App declares or refers to; no two entries name the same one. A database that an earlier App of this name kept is not this App's: refer to it with a ref entry, since declaring it by name stops the rollout with ChildNotOwned."`
	// OIDCClients declares the App's sign-in clients (ADR-0376 Decision 2), written before the parts whose stance names
	// them.
	OIDCClients []AppOIDCClient `json:"oidcClients,omitempty" doc:"The OIDCClients that the App declares or refers to; no two entries name the same one."`
	// Addons declares objects of add-ons' kinds that the App owns (ADR-0337 Decision 3).
	Addons       []AppAddon       `json:"addons,omitempty" doc:"The objects of add-ons' kinds that the App declares or refers to; no two entries name the same one, whatever their kinds, since one name is one add-on object per namespace. An entry's kind is an Addon's, its config fits that Addon's schema, and each Secret it binds is one that the App's secrets declare. Its deletion is the object's own: what becomes of its engine's storage once it is deleted."`
	Functions    []AppFunction    `json:"functions,omitempty" doc:"The Functions that the App declares or refers to; no two entries name the same one. An entry leaves kv, buckets, sql, lakes, configMaps and secrets empty, and each store, Lake, ConfigMap and Secret it binds is one that the App's lists of those names declare. A workflows step that sets function.image is written as a Function named <workflow>-<step>, a name no entry may declare."`
	Jobs         []AppJob         `json:"jobs,omitempty" doc:"The Jobs that the App declares or refers to; no two entries name the same one. An entry leaves kv, buckets, sql, lakes, configMaps and secrets empty, and each store, Lake, ConfigMap and Secret it binds is one that the App's lists of those names declare. A Job part is Ready when its Job is, and its runs count for nothing in the App's readiness: an upgrade waits for no run, and a run that has not ended keeps the revision it pinned. Deleting the App, or dropping the entry, deletes the Job, which ends its runs that have not ended as deleting a Job does."`
	Workflows    []AppWorkflow    `json:"workflows,omitempty" doc:"The Workflows that the App declares or refers to; no two entries name the same one. An entry leaves kv, buckets, sql, lakes, configMaps and secrets empty, and each store, Lake, ConfigMap and Secret its steps bind is one that the App's lists of those names declare. A step that sets function.image is written as a Function named <workflow>-<step>, a name that no functions entry or other step may take."`
	EventSources []AppEventSource `json:"eventSources,omitempty" doc:"The EventSources that the App declares or refers to; no two entries name the same one."`
	Sensors      []AppSensor      `json:"sensors,omitempty" doc:"The Sensors that the App declares or refers to; no two entries name the same one."`
	Routes       []AppRoute       `json:"routes,omitempty" doc:"The Routes that the App declares or refers to; no two entries name the same one, and none declares a Route under the name of a Site that sites declares, since each Site writes a Route of its own name."`
	Sites        []AppSite        `json:"sites,omitempty" doc:"The Sites that the App declares or refers to; no two entries name the same one. An entry leaves buckets empty: the Site refers to the Bucket it serves, which the App's buckets declare or which exists already. Each declared Site writes a Route of its own name, which no routes entry may declare."`
	Lakes        []LakeEntry      `json:"lakes,omitempty" doc:"The Lakes that the App declares or refers to; no two entries name the same one. An entry leaves buckets, configMaps and secrets empty; each Bucket and Secret it binds is declared in the App's buckets and secrets."`
	ConfigMaps   []ConfigMapEntry `json:"configMaps,omitempty" doc:"The ConfigMaps that the App defines or refers to, written before every other part; no two entries name the same one. A change to a defined entry's data writes a new ConfigMap, changes each part that names it to the new one, and prunes the old one with the other dropped parts."`
	// BackupSchedules backs up the App's stores (ADR-0222 Decision 2); an entry with an empty scope backs up this App.
	BackupSchedules []AppBackupSchedule `json:"backupSchedules,omitempty" doc:"The BackupSchedules that the App declares or refers to; no two entries name the same one. An entry with an empty scope backs up this App: each object that its kv, buckets, sql and lakes entries name, and its Functions' local volumes."`
	// Secrets declares the Secrets the parts name, never their values (ADR-0213 Decision 6).
	Secrets []SecretDeclaration `json:"secrets,omitempty" doc:"The Secrets that the App's parts read and the keys they read, never their values; no two entries name the same one. An apply whose parts name an undeclared Secret is refused, and while a declared Secret or key is missing, funcd writes no part and reports SecretNotFound or SecretKeyMissing. A Secret that one of the App's Jobs owns may lack a key without that stop: each part that names it, other than that Job and the preApply hook Functions, is Lagging with SecretKeyMissing and is not written until the Job writes the key."`
	// Hooks names the Functions of this App called before its parts change and after a new revision is current
	// (ADR-0214).
	Hooks *AppHooks `json:"hooks,omitempty" doc:"Functions of this App that funcd calls for each new revision whose spec has them: preApply before the revision's parts change, postApply once it is current. Each call is recorded in the revision's status.hooks; a call that ends during a stop of funcd, a hold or a pause is not recorded and is made again, so a hook must be safe to repeat."`
}

// AppHooks are the App's lifecycle hooks (ADR-0214 Decision 1), each list called in order: preApply before the parts
// change, postApply once the new revision is current.
type AppHooks struct {
	PreApply  []AppHook `json:"preApply,omitempty" doc:"Called in order, one at a time, before the revision's other parts change: until all have succeeded, funcd writes only the pre-hook Functions and what they bind. A failed call fails the revision with HookFailed, and funcdctl app retry calls it again; a pre-hook whose Function or SQL database is not ready when app.upgradeTimeout runs out fails it too. A pre-hook may not link to a functions entry that is neither a ref entry nor a pre-hook, which is written after them."`
	PostApply []AppHook `json:"postApply,omitempty" doc:"Called in order, one at a time, once the revision is current, with no deadline. A failed call makes the App Degraded with HookFailed and holds the later post-hooks until funcdctl app retry calls it again; dropped parts are deleted only once every post-hook has succeeded."`
}

// AppHook names the functions entry of this App, not a ref, that a hook point calls.
type AppHook struct {
	Function ObjectName `json:"function" doc:"The name of a functions entry of this App, not a ref entry, at most once per list. funcd calls it with a CloudEvent whose type is the list's name and whose data is the revision's spec.hookInput. The call fails on an answer of 400 or more, on a Function with protocol http, or when no answer starts within the Function's spec.timeout, else invoke.defaultTimeout, its wake included."`
}

// AppHookInput is the data of each hook call of one AppRevision, fixed at its stamp (ADR-0214 Decision 2).
type AppHookInput struct {
	Event       string     `json:"event" enum:"install,upgrade,rollback" doc:"install when the App had no current revision, rollback when the spec equals that of a kept revision that was current once, upgrade otherwise."`
	App         ObjectName `json:"app" doc:"The App's name."`
	From        ObjectName `json:"from,omitempty" doc:"The App's current revision when this one was created, empty on an install."`
	To          ObjectName `json:"to" doc:"This revision's name."`
	FromVersion string     `json:"fromVersion,omitempty" doc:"The spec.version of the from revision, empty on an install or when it sets none."`
	ToVersion   string     `json:"toVersion,omitempty" doc:"This revision's spec.version, empty when it sets none."`
	// AddonRevisions names each add-on part whose revision this App revision changes (ADR-0339 Decision 5).
	AddonRevisions []AppHookAddonRevision `json:"addonRevisions,omitempty" doc:"Each addons part whose AddonRevision this revision changes: the revision it runs when this one was created, and the one it runs once this one is applied. A pre-hook runs while the part runs from, a post-hook once it runs to."`
}

// AppHookAddonRevision is one add-on part's move in a hook's input (ADR-0339 Decision 5).
type AppHookAddonRevision struct {
	Kind   string     `json:"kind" doc:"The part's add-on kind."`
	Object ObjectName `json:"object" doc:"The part's name."`
	From   ObjectName `json:"from,omitempty" doc:"The AddonRevision the part ran when the App revision was created; empty for a part that ran none yet."`
	To     ObjectName `json:"to" doc:"The AddonRevision the part runs once the App revision is applied."`
}

// AppRequirement is a requires entry (ADR-0219 Decision 1): an App of the same namespace and an npm-style version range.
type AppRequirement struct {
	App ObjectName `json:"app" doc:"The name of an App of this namespace that this App needs; no two entries name the same App. It need not exist yet: the revision waits for it."`
	// Version is an npm-style range such as ^2.0.0; empty accepts any version, even none.
	Version string `json:"version,omitempty" doc:"An npm-style version range, such as ^2.0.0, that the required App's spec.version must be in; empty accepts any version, even none. A range matches only a SemVer 2.0.0 version, and a prerelease only when the range holds one."`
}

// Matches reports whether version satisfies the range (ADR-0219 Decision 1): always for an empty range; otherwise
// version must be a SemVer 2.0.0 version that the range accepts, by the library's prerelease rule.
func (r AppRequirement) Matches(version string) bool {
	if r.Version == "" {
		return true
	}
	c, err := semver.NewConstraint(r.Version)
	if err != nil {
		return false
	}
	v, err := semver.StrictNewVersion(version)
	return err == nil && c.Check(v)
}

// WithoutPause returns s with Paused cleared: what the stamp compares, an AppRevision freezes and rollback compares
// (ADR-0212 Decision 3).
func (s AppSpec) WithoutPause() AppSpec {
	s.Paused = false
	return s
}

// KVStoreEntry is a kv entry: a KVStore a resource declares by name at its root, or only the ref of an existing one
// (ADR-0248).
type KVStoreEntry struct {
	Name ObjectName `json:"name,omitempty"`
	Ref  ObjectName `json:"ref,omitempty"`
	// Deletion is retain (or empty, the default: the store and its data outlive the App) or delete.
	Deletion    DeletionPolicy `json:"deletion,omitempty"`
	KVStoreSpec `json:",inline"`
}

// BucketEntry is a buckets entry: a Bucket a resource declares by name at its root, or only the ref of an existing one
// (ADR-0248).
type BucketEntry struct {
	Name ObjectName `json:"name,omitempty"`
	Ref  ObjectName `json:"ref,omitempty"`
	// Deletion is retain (or empty, the default: the Bucket and its objects outlive the App) or delete.
	Deletion   DeletionPolicy `json:"deletion,omitempty"`
	BucketSpec `json:",inline"`
}

// SQLDatabaseEntry is a sql entry: a SQLDatabase a resource declares by name at its root, or only the ref of an existing
// one (ADR-0236, ADR-0248).
type SQLDatabaseEntry struct {
	Name ObjectName `json:"name,omitempty"`
	Ref  ObjectName `json:"ref,omitempty"`
	// Deletion is retain (or empty, the default: the database and its data outlive the App) or delete.
	Deletion        DeletionPolicy `json:"deletion,omitempty"`
	SQLDatabaseSpec `json:",inline"`
}

// AppAddon is an addons entry: an object of an add-on's kind the App declares by name, or only the ref of an existing
// one (ADR-0337 Decision 3).
type AppAddon struct {
	Name            ObjectName `json:"name,omitempty"`
	Ref             ObjectName `json:"ref,omitempty"`
	AddonObjectSpec `json:",inline"`
}

// AppOIDCClient is an oidcClients entry: an OIDCClient the App declares by name, or only the ref of an existing one
// (ADR-0376 Decision 2).
type AppOIDCClient struct {
	Name           ObjectName `json:"name,omitempty"`
	Ref            ObjectName `json:"ref,omitempty"`
	OIDCClientSpec `json:",inline"`
}

// AppFunction is a functions entry: a Function the App declares by name, or only the ref of an existing one.
type AppFunction struct {
	Name         ObjectName `json:"name,omitempty"`
	Ref          ObjectName `json:"ref,omitempty"`
	FunctionSpec `json:",inline"`
}

// AppJob is a jobs entry: a Job the App declares by name, or only the ref of an existing one (ADR-0350 Decision 1).
type AppJob struct {
	Name    ObjectName `json:"name,omitempty"`
	Ref     ObjectName `json:"ref,omitempty"`
	JobSpec `json:",inline"`
}

// AppWorkflow is a workflows entry: a Workflow the App declares by name, or only the ref of an existing one.
type AppWorkflow struct {
	Name         ObjectName `json:"name,omitempty"`
	Ref          ObjectName `json:"ref,omitempty"`
	WorkflowSpec `json:",inline"`
}

// AppEventSource is an eventSources entry: an EventSource the App declares by name, or only the ref of an existing one.
type AppEventSource struct {
	Name            ObjectName `json:"name,omitempty"`
	Ref             ObjectName `json:"ref,omitempty"`
	EventSourceSpec `json:",inline"`
}

// AppSensor is a sensors entry: a Sensor the App declares by name, or only the ref of an existing one.
type AppSensor struct {
	Name       ObjectName `json:"name,omitempty"`
	Ref        ObjectName `json:"ref,omitempty"`
	SensorSpec `json:",inline"`
}

// AppRoute is a routes entry: a Route the App declares by name, or only the ref of an existing one.
type AppRoute struct {
	Name      ObjectName `json:"name,omitempty"`
	Ref       ObjectName `json:"ref,omitempty"`
	RouteSpec `json:",inline"`
}

// AppSite is a sites entry: a Site the App declares by name, or only the ref of an existing one.
type AppSite struct {
	Name     ObjectName `json:"name,omitempty"`
	Ref      ObjectName `json:"ref,omitempty"`
	SiteSpec `json:",inline"`
}

// LakeEntry is a lakes entry: a Lake a resource declares by name at its root, or only the ref of an
// existing one (ADR-0248).
type LakeEntry struct {
	Name     ObjectName `json:"name,omitempty"`
	Ref      ObjectName `json:"ref,omitempty"`
	LakeSpec `json:",inline"`
}

// ConfigMapEntry is a configMaps entry: a ConfigMap a resource defines, stored as AppConfigMapName(name, spec), or only the
// ref of an existing one (ADR-0213 Decision 2).
type ConfigMapEntry struct {
	Name          ObjectName `json:"name,omitempty"`
	Ref           ObjectName `json:"ref,omitempty"`
	ConfigMapSpec `json:",inline"`
}

// SecretDeclaration is a secrets entry. With no type it declares a Secret of the namespace that a resource or its parts
// name, and the keys they read (ADR-0213 Decision 6, ADR-0248 Decision 6): the resource neither writes nor owns it. With
// type Store it defines the Store, as a kv entry defines a KVStore (ADR-0379 Decision 8).
type SecretDeclaration struct {
	Name        ObjectName `json:"name"`
	Description string     `json:"description,omitempty"`
	// Keys may be empty: then only the Secret must exist.
	Keys []string `json:"keys,omitempty"`
	// Type is Store in an entry that defines one, else empty; the fields below apply to such an entry only.
	Type  SecretType  `json:"type,omitempty"`
	Owner WorkloadRef `json:"owner,omitzero"`
	// Deletion is retain (or empty, the default: the Store and its entries outlive the resource) or delete.
	Deletion DeletionPolicy `json:"deletion,omitempty"`
	Quota    KVStoreQuota   `json:"quota,omitzero"`
}

// Defines reports whether d defines a Store, rather than declaring a Secret that exists.
func (d SecretDeclaration) Defines() bool { return d.Type == SecretTypeStore }

// StoreSpec is the spec of the Store d defines.
func (d SecretDeclaration) StoreSpec() SecretSpec {
	return SecretSpec{Type: SecretTypeStore, Owner: d.Owner, Quota: d.Quota}
}

// AppConfigMapName is the stored name of a configMaps entry the App defines (ADR-0213 Decision 2): "<name>-" and 10 hex
// characters, the first 5 bytes of SHA-256 over json.Marshal(spec), which writes the data keys sorted, so the name
// follows the data alone.
func AppConfigMapName(name ObjectName, spec ConfigMapSpec) ObjectName {
	b, _ := json.Marshal(spec) // a struct of a map[string]string always marshals
	sum := sha256.Sum256(b)
	return ObjectName(fmt.Sprintf("%s-%x", name, sum[:5]))
}

// Schema is ConfigMapSpec's schema plus name and ref (see entrySchema).
func (ConfigMapEntry) Schema(r huma.Registry) *huma.Schema {
	s := entrySchema(r, reflect.TypeFor[ConfigMapSpec](), false)
	s.Properties["name"].Description = "The ConfigMap's name, at most 52 characters. It is stored as <name>-<hash of data>, " +
		"and the config of each part that names it is set to that stored name."
	return s
}

// Schema is closed: a name, the keys read, each an env-var name, a free description (ADR-0213 Decision 6), and the
// fields of an entry that defines a Store (ADR-0379 Decision 8).
func (SecretDeclaration) Schema(r huma.Registry) *huma.Schema {
	name := dnsLabelSchema()
	name.Description = "The name of a Secret in the namespace of the resource that declares it: one that exists, or with type Store one that this entry defines."
	field := func(t reflect.Type, description string) *huma.Schema {
		s := *r.Schema(t, true, "")
		s.Description = description
		return &s
	}
	return &huma.Schema{
		Type: huma.TypeObject,
		Properties: map[string]*huma.Schema{
			"name":        name,
			"description": {Type: huma.TypeString, Description: "What the Secret is for, for the installer who provides it."},
			"keys": {
				Type: huma.TypeArray,
				Description: "The keys read from the Secret, which must hold each of them before what reads them starts. With none, only the Secret must exist. " +
					"An entry that defines a Store takes keys only in an App, for a Store that one of the App's Jobs owns: the parts that name the Store wait for them.",
				Items: &huma.Schema{Type: huma.TypeString, Pattern: envName.String()},
			},
			"type": {Type: huma.TypeString, Enum: toAny([]string{string(SecretTypeStore)}),
				Description: "Store, for an entry that defines the Secret: a Store, which starts empty and holds what workloads write. Without it, the entry declares a Secret that exists."},
			"owner": field(reflect.TypeFor[WorkloadRef](), "Only with type Store: the one Function or Job that may write the Store's keys, besides the writers that a RolesAssignment names. "+
				"In a Store that a Function or a Job defines, the owner defaults to that workload; in one that a Workflow defines, it is a Function and names one of the Workflow's steps."),
			"deletion": field(reflect.TypeFor[DeletionPolicy](), "Only with type Store: retain (the default) keeps the Store and its entries when the resource that defines it is deleted, and delete removes them."),
			"quota":    field(reflect.TypeFor[KVStoreQuota](), "Only with type Store: caps on the Store's total size, on each value and on each key."),
		},
		Required:             []string{"name"},
		AdditionalProperties: false,
	}
}

// Schema is KVStoreSpec's schema plus name, ref and deletion (see entrySchema).
func (KVStoreEntry) Schema(r huma.Registry) *huma.Schema {
	return entrySchema(r, reflect.TypeFor[KVStoreSpec](), true)
}

// Schema is BucketSpec's schema plus name, ref and deletion (see entrySchema).
func (BucketEntry) Schema(r huma.Registry) *huma.Schema {
	return entrySchema(r, reflect.TypeFor[BucketSpec](), true)
}

// Schema is SQLDatabaseSpec's schema plus name, ref and deletion (see entrySchema).
func (SQLDatabaseEntry) Schema(r huma.Registry) *huma.Schema {
	return entrySchema(r, reflect.TypeFor[SQLDatabaseSpec](), true)
}

// Schema is AddonObjectSpec's schema plus name and ref (see entrySchema); kind is the entry's own, which it must set.
func (AppAddon) Schema(r huma.Registry) *huma.Schema {
	s := entrySchema(r, reflect.TypeFor[AddonObjectSpec](), false)
	if k, ok := s.Properties["kind"]; ok {
		kind := *k
		kind.Description = "The add-on's kind: one that an Addon registers, as the Addon writes it. A ref entry leaves it unset."
		s.Properties["kind"] = &kind
	}
	return s
}

// Schema is OIDCClientSpec's schema plus name and ref (see entrySchema).
func (AppOIDCClient) Schema(r huma.Registry) *huma.Schema {
	return entrySchema(r, reflect.TypeFor[OIDCClientSpec](), false)
}

// Schema is FunctionSpec's schema plus name and ref (see entrySchema).
func (AppFunction) Schema(r huma.Registry) *huma.Schema {
	return entrySchema(r, reflect.TypeFor[FunctionSpec](), false)
}

// Schema is JobSpec's schema plus name and ref (see entrySchema).
func (AppJob) Schema(r huma.Registry) *huma.Schema {
	return entrySchema(r, reflect.TypeFor[JobSpec](), false)
}

// Schema is WorkflowSpec's schema plus name and ref (see entrySchema).
func (AppWorkflow) Schema(r huma.Registry) *huma.Schema {
	return entrySchema(r, reflect.TypeFor[WorkflowSpec](), false)
}

// Schema is EventSourceSpec's schema plus name and ref (see entrySchema).
func (AppEventSource) Schema(r huma.Registry) *huma.Schema {
	return entrySchema(r, reflect.TypeFor[EventSourceSpec](), false)
}

// Schema is SensorSpec's schema plus name and ref (see entrySchema).
func (AppSensor) Schema(r huma.Registry) *huma.Schema {
	return entrySchema(r, reflect.TypeFor[SensorSpec](), false)
}

// Schema is RouteSpec's schema plus name and ref (see entrySchema).
func (AppRoute) Schema(r huma.Registry) *huma.Schema {
	return entrySchema(r, reflect.TypeFor[RouteSpec](), false)
}

// Schema is SiteSpec's schema plus name and ref (see entrySchema).
func (AppSite) Schema(r huma.Registry) *huma.Schema {
	return entrySchema(r, reflect.TypeFor[SiteSpec](), false)
}

// Schema is LakeSpec's schema plus name and ref (see entrySchema).
func (LakeEntry) Schema(r huma.Registry) *huma.Schema {
	return entrySchema(r, reflect.TypeFor[LakeSpec](), false)
}

// Schema is BackupScheduleSpec's schema plus name and ref (see entrySchema).
func (AppBackupSchedule) Schema(r huma.Registry) *huma.Schema {
	return entrySchema(r, reflect.TypeFor[BackupScheduleSpec](), false)
}

// MarshalJSON writes a ref entry as its ref alone (see marshalEntry).
func (e AppBackupSchedule) MarshalJSON() ([]byte, error) {
	return marshalEntry(entryHead{Name: e.Name, Ref: e.Ref}, e.BackupScheduleSpec)
}

// MarshalJSON writes a ref entry as its ref alone (see marshalEntry).
func (e ConfigMapEntry) MarshalJSON() ([]byte, error) {
	return marshalEntry(entryHead{Name: e.Name, Ref: e.Ref}, e.ConfigMapSpec)
}

// MarshalJSON writes a ref entry as its ref alone (see marshalEntry).
func (e KVStoreEntry) MarshalJSON() ([]byte, error) {
	return marshalEntry(entryHead{e.Name, e.Ref, e.Deletion}, e.KVStoreSpec)
}

// MarshalJSON writes a ref entry as its ref alone (see marshalEntry).
func (e BucketEntry) MarshalJSON() ([]byte, error) {
	return marshalEntry(entryHead{e.Name, e.Ref, e.Deletion}, e.BucketSpec)
}

// MarshalJSON writes a ref entry as its ref alone (see marshalEntry).
func (e SQLDatabaseEntry) MarshalJSON() ([]byte, error) {
	return marshalEntry(entryHead{e.Name, e.Ref, e.Deletion}, e.SQLDatabaseSpec)
}

// MarshalJSON writes a ref entry as its ref alone (see marshalEntry).
func (e AppAddon) MarshalJSON() ([]byte, error) {
	return marshalEntry(entryHead{Name: e.Name, Ref: e.Ref}, e.AddonObjectSpec)
}

// MarshalJSON writes a ref entry as its ref alone (see marshalEntry).
func (e AppOIDCClient) MarshalJSON() ([]byte, error) {
	return marshalEntry(entryHead{Name: e.Name, Ref: e.Ref}, e.OIDCClientSpec)
}

// MarshalJSON writes a ref entry as its ref alone (see marshalEntry).
func (e AppFunction) MarshalJSON() ([]byte, error) {
	return marshalEntry(entryHead{Name: e.Name, Ref: e.Ref}, e.FunctionSpec)
}

// MarshalJSON writes a ref entry as its ref alone (see marshalEntry).
func (e AppJob) MarshalJSON() ([]byte, error) {
	return marshalEntry(entryHead{Name: e.Name, Ref: e.Ref}, e.JobSpec)
}

// MarshalJSON writes a ref entry as its ref alone (see marshalEntry).
func (e AppWorkflow) MarshalJSON() ([]byte, error) {
	return marshalEntry(entryHead{Name: e.Name, Ref: e.Ref}, e.WorkflowSpec)
}

// MarshalJSON writes a ref entry as its ref alone (see marshalEntry).
func (e AppEventSource) MarshalJSON() ([]byte, error) {
	return marshalEntry(entryHead{Name: e.Name, Ref: e.Ref}, e.EventSourceSpec)
}

// MarshalJSON writes a ref entry as its ref alone (see marshalEntry).
func (e AppSensor) MarshalJSON() ([]byte, error) {
	return marshalEntry(entryHead{Name: e.Name, Ref: e.Ref}, e.SensorSpec)
}

// MarshalJSON writes a ref entry as its ref alone (see marshalEntry).
func (e AppRoute) MarshalJSON() ([]byte, error) {
	return marshalEntry(entryHead{Name: e.Name, Ref: e.Ref}, e.RouteSpec)
}

// MarshalJSON writes a ref entry as its ref alone (see marshalEntry).
func (e AppSite) MarshalJSON() ([]byte, error) {
	return marshalEntry(entryHead{Name: e.Name, Ref: e.Ref}, e.SiteSpec)
}

// MarshalJSON writes a ref entry as its ref alone (see marshalEntry).
func (e LakeEntry) MarshalJSON() ([]byte, error) {
	return marshalEntry(entryHead{Name: e.Name, Ref: e.Ref}, e.LakeSpec)
}

// AppStatus is the observed state (ADR-0199 Decision 5): phase Deploying, Ready, Degraded or Failed (ADR-0200
// Decision 6), the Ready condition, the current and latest AppRevision, the state of each child, the last part the
// App wrote back (ADR-0212), when a part's wait last ended (ADR-0357 Decision 3), its requirements in both directions
// (ADR-0219) and, in a dry-run answer only, the plan (ADR-0220).
type AppStatus struct {
	Status          `json:",inline"`
	CurrentRevision ObjectName `json:"currentRevision,omitempty" doc:"The AppRevision whose rollout last completed, empty until one has. After a failed rollout the parts keep the newer spec, so it names the last complete rollout, not what runs."`
	LatestRevision  ObjectName `json:"latestRevision,omitempty" doc:"The newest AppRevision, created for the latest spec. It differs from currentRevision while a rollout waits or runs, and after one fails."`
	// Version is the spec.version of the current revision.
	Version      string       `json:"version,omitempty" doc:"The spec.version of the current revision."`
	Children     []AppChild   `json:"children,omitempty" doc:"One line per entry of configMaps, kv, buckets, sql, oidcClients, addons, functions, jobs, workflows, eventSources, sensors, routes, sites, lakes and backupSchedules, ref entries included, in that order, which is the order funcd writes them; an addons line names the add-on's kind. Then one Pruning line per dropped object not deleted yet."`
	LastSelfHeal *AppSelfHeal `json:"lastSelfHeal,omitempty" doc:"The last part that funcd wrote back after another writer changed or deleted it, and when."`
	// LagEndedAt is a start term of the rollout deadline (ADR-0357 Decision 3).
	LagEndedAt *Timestamp `json:"lagEndedAt,omitempty" doc:"When a part last stopped being Lagging while the latest revision was rolling out. The rollout's deadline counts from it too, so a part written once its wait ends has a full app.upgradeTimeout to turn Ready."`
	// Requires is the state of each spec.requires entry, in its order (ADR-0219 Decision 5).
	Requires []AppRequirementState `json:"requires,omitempty" doc:"The state of each spec.requires entry, in its order."`
	// RequiredBy is every App of the namespace whose spec.requires names this one, sorted by name.
	RequiredBy []ObjectName `json:"requiredBy,omitempty" doc:"The Apps of this namespace whose spec.requires names this App, sorted by name."`
	// Plan is what the write would do (ADR-0220 Decision 5), set only in a dry-run answer and never stored.
	Plan *AppPlan `json:"plan,omitempty" doc:"What the write would make the rollout do, set only in the answer to a dry-run write (dryRun=true) and never stored. It leaves timing out: a hold, a pause or an unmet requirement does not show."`
}

// AppPlan is what a write of the App would make its rollout do (ADR-0220 Decision 5): the revision the stamp would
// name, the parts it would create, update or prune, or the one part where a pass would stop, and the hook Functions in
// call order (ADR-0214 Decision 9). It says what, not when.
type AppPlan struct {
	// Revision is empty for an unchanged spec.
	Revision ObjectName `json:"revision,omitempty" doc:"The AppRevision the write would create. Empty when the latest revision has this spec already, or when an object of another owner holds that name, which parts then shows."`
	Parts    []PlanPart `json:"parts,omitempty" doc:"The parts the write would create or update, in the order of status.children, then the objects it would prune. Where the rollout would stop, it holds only the line of that stop."`
	Hooks    []string   `json:"hooks,omitempty" doc:"The hook Functions the new revision would call, in call order: preApply, then postApply, a Function in both lists twice. Empty when the write would create no revision."`
}

// PlanPart is one line of a plan: a part and its action, or the part where a pass would stop and the reason
// (ChildNotOwned, SecretNotFound or SecretKeyMissing); a Secret stop has no action.
type PlanPart struct {
	Kind   Kind       `json:"kind" doc:"The object's kind."`
	Name   ObjectName `json:"name" doc:"The object's name; for a defined ConfigMap, its stored name."`
	Action PlanAction `json:"action,omitempty" doc:"What the write would do to the object. Empty on the line of a declared Secret where the rollout would stop."`
	Reason string     `json:"reason,omitempty" doc:"Set only on the line where the rollout would stop: ChildNotOwned when an object of another owner holds the name, SecretNotFound or SecretKeyMissing for a declared Secret."`
}

// PlanAction is what the rollout does to a part (ADR-0220).
type PlanAction string

// The actions of a plan's part.
const (
	PlanCreate PlanAction = "create"
	PlanUpdate PlanAction = "update"
	PlanPrune  PlanAction = "prune"
)

// Schema carries PlanAction's enum into the generated OpenAPI (ADR-0048).
func (PlanAction) Schema(huma.Registry) *huma.Schema {
	return enumSchema(string(PlanCreate), string(PlanUpdate), string(PlanPrune))
}

// AppRequirementState is one requires entry's state: the required App's spec.version and whether it is met.
type AppRequirementState struct {
	App     ObjectName `json:"app" doc:"The required App, as its spec.requires entry names it."`
	Version string     `json:"version,omitempty" doc:"The required App's spec.version, empty when it sets none or does not exist."`
	Met     bool       `json:"met" doc:"Whether the required App exists, has a spec.version the range accepts, and is Ready with that spec rolled out."`
}

// AppSelfHeal is the last part the App wrote back (ADR-0212 Decision 2).
type AppSelfHeal struct {
	Kind Kind       `json:"kind" doc:"The kind of the part written back."`
	Name ObjectName `json:"name" doc:"The name of the part written back."`
	At   Timestamp  `json:"at" doc:"When funcd wrote it back."`
}

// AppChild is a declared part, or a dropped object not yet deleted (state Pruning), with its state and reason.
type AppChild struct {
	Kind   Kind          `json:"kind" doc:"The object's kind."`
	Name   ObjectName    `json:"name" doc:"The object's name: a ref entry's target, and for a defined ConfigMap its stored name."`
	State  AppChildState `json:"state" doc:"Ready when the part exists and is ready. NotStarted for a Function that has not run since it changed, such as one scaled to zero: it does not hold up the rollout, and it makes the App's Ready condition Unknown rather than True. Pending while the part is missing or not ready. Lagging for a part that waits for what funcd does not run: an add-on part whose kind runs no engine, such as a stack, while it is not Ready at its generation, or a part that names a Secret one of the App's Jobs owns while that Secret lacks a declared key, which funcd does not write until then. Pruning for a dropped object not deleted yet. The App's Ready condition, its rollout and its deadline leave out a Lagging part and a Pruning object, while its post-hooks and prune wait for every Lagging part."`
	Reason string        `json:"reason,omitempty" doc:"Why the part is not Ready, such as RefNotFound, Progressing, ChildNotOwned, ChildInvalid, StepNotReady or the part's own reason, such as AwaitingApproval for a stack. For a part that waits for a Secret's key, SecretKeyMissing: Secret/<name> <key>. For a Pruning object, why it is kept, such as NotCurrent until the new revision is current, RunHeld while a run holds the Function, or InUse: <Kind>/<name>."`
}

// AppChildState is the state of an App's child (Decision 5).
type AppChildState string

// The states of an App's child: a part counts toward the App's Ready condition; a Lagging part (ADR-0357 Decisions 1
// and 2) and a Pruning object do not.
const (
	AppChildReady      AppChildState = "Ready"
	AppChildNotStarted AppChildState = "NotStarted"
	AppChildPending    AppChildState = "Pending"
	AppChildLagging    AppChildState = "Lagging"
	AppChildPruning    AppChildState = "Pruning"
)

// Schema carries AppChildState's enum into the generated OpenAPI (ADR-0048).
func (AppChildState) Schema(huma.Registry) *huma.Schema {
	return enumSchema(string(AppChildReady), string(AppChildNotStarted), string(AppChildPending), string(AppChildLagging),
		string(AppChildPruning))
}

// GroupVersionKind returns the constant GVK for App.
func (a *App) GroupVersionKind() GroupVersionKind { return KindApp.GVK() }

// GetStatus returns the shared Status pointer, implementing StatusObject.
func (a *App) GetStatus() *Status { return &a.Status.Status }

// Parts returns each declared entry, in section order, as its kind's object: the entry's name and spec, the App's
// namespace and resource group, and no owner references. A ref entry is not a part.
func (a *App) Parts() []Object {
	var out []Object
	for _, e := range a.entries() {
		if e.part != nil {
			out = append(out, e.part)
		}
	}
	return out
}

// rootEntryField is the field of the first non-empty root entry list of a part, in the order kv, buckets, sql,
// lakes, configMaps, secrets, or "" when the part declares none.
func rootEntryField(kv, buckets, sql, lakes, configMaps, secrets int) string {
	for _, c := range []struct {
		field string
		n     int
	}{{"kv", kv}, {"buckets", buckets}, {"sql", sql}, {"lakes", lakes}, {"configMaps", configMaps}, {"secrets", secrets}} {
		if c.n > 0 {
			return c.field
		}
	}
	return ""
}

// validatePartRoots refuses a part that declares stores, lakes, ConfigMaps or Secrets of its own (ADR-0248 Decision
// 2): an App's parts bind what the App declares at its root.
func (a *App) validatePartRoots(op string) error {
	refuse := func(path, field string) error {
		return fault.Invalidf(op, "%s.%s: an App's part declares nothing at its root; declare it at the App's root", path, field)
	}
	for i := range a.Spec.Functions {
		f := &a.Spec.Functions[i]
		if field := rootEntryField(len(f.KVStores), len(f.Buckets), len(f.SQLDatabases), len(f.Lakes),
			len(f.ConfigMaps), len(f.SecretDeclarations)); field != "" {
			return refuse(fmt.Sprintf("spec.functions[%d]", i), field)
		}
	}
	for i := range a.Spec.Jobs {
		j := &a.Spec.Jobs[i]
		if field := rootEntryField(len(j.KVStores), len(j.Buckets), len(j.SQLDatabases), len(j.Lakes),
			len(j.ConfigMaps), len(j.SecretDeclarations)); field != "" {
			return refuse(fmt.Sprintf("spec.jobs[%d]", i), field)
		}
	}
	for i := range a.Spec.Workflows {
		w := &a.Spec.Workflows[i]
		if field := rootEntryField(len(w.KVStores), len(w.Buckets), len(w.SQLDatabases), len(w.Lakes),
			len(w.ConfigMaps), len(w.SecretDeclarations)); field != "" {
			return refuse(fmt.Sprintf("spec.workflows[%d]", i), field)
		}
	}
	for i := range a.Spec.Sites {
		if len(a.Spec.Sites[i].Buckets) > 0 {
			return refuse(fmt.Sprintf("spec.sites[%d]", i), "buckets")
		}
	}
	return nil
}

// Refs returns the object each ref entry names, in section order.
func (a *App) Refs() []ObjectRef {
	var out []ObjectRef
	for _, e := range a.entries() {
		if e.head.Ref != "" {
			out = append(out, ObjectRef{Kind: e.kind, Namespace: a.Namespace, Name: e.head.Ref})
		}
	}
	return out
}

// Validate enforces the store-free rules of Decision 3, each refusal naming its field path: a name of at most 52
// characters; each entry either a name or a ref alone; deletion retain or delete; no name repeated within a section;
// a defined ConfigMap name of at most 52 characters and no two entries with one stored name (ADR-0213 Decision 2);
// each part valid as its kind; no object that two parts would write (validateWriters); the secrets rules
// (ADR-0213 Decision 6); the requires rules (ADR-0219 Decision 1). The rules that need the store (quotas, a ref to an object this App controls) and the
// undeclared-Secret rule (ADR-0213 Decision 7) are the app-parts admission's.
func (a *App) Validate() error {
	const op = "App.Validate"
	if err := validateMeta(a.TypeMeta, &a.ObjectMeta, KindApp); err != nil {
		return err
	}
	if len(a.Name) > maxAppNameLength {
		return fault.Invalidf(op, "metadata.name %q is longer than %d characters", a.Name, maxAppNameLength)
	}
	if err := validateNestedLakes(op, "spec.lakes", "an App", a.Spec.Lakes); err != nil {
		return err
	}
	if err := a.validatePartRoots(op); err != nil {
		return err
	}
	seen := make(map[ObjectRef]string)
	stored := make(map[ObjectRef]string)
	declared := make(map[ObjectRef]string)
	for _, e := range a.entries() {
		if err := e.validate(op); err != nil {
			return err
		}
		id := ObjectRef{Kind: e.kind, Name: cmp.Or(e.head.Name, e.head.Ref)}
		if prev, dup := seen[id]; dup {
			return fault.Invalidf(op, "%s repeats the name %q of %s", e.path, id.Name, prev)
		}
		seen[id] = e.path
		if e.kind == KindConfigMap && e.part != nil && len(e.head.Name) > maxAppConfigMapNameLength {
			return fault.Invalidf(op, "%s.name %q is longer than %d characters", e.path, e.head.Name, maxAppConfigMapNameLength)
		}
		obj := ObjectRef{Kind: e.kind, Name: e.object()}
		if prev, dup := stored[obj]; dup {
			return fault.Invalidf(op, "%s and %s are both stored as %s/%s", prev, e.path, obj.Kind, obj.Name)
		}
		stored[obj] = e.path
		if e.part == nil {
			continue
		}
		declared[id] = e.path
		if err := e.part.Validate(); err != nil {
			return partError(op, e.path, err)
		}
	}
	if err := a.validateWriters(op, declared); err != nil {
		return err
	}
	if err := a.validateSecrets(op); err != nil {
		return err
	}
	if err := a.validateRequires(op); err != nil {
		return err
	}
	return a.validateHooks(op)
}

// validateRequires refuses a requires entry whose app is not a DNS label or repeats another's, or whose range the
// semver library refuses (ADR-0219 Decision 1). A self-requirement is the app-requires admission's cycle.
func (a *App) validateRequires(op string) error {
	seen := make(map[ObjectName]string, len(a.Spec.Requires))
	for i, r := range a.Spec.Requires {
		path := fmt.Sprintf("spec.requires[%d]", i)
		if !dnsLabel.MatchString(string(r.App)) {
			return fault.Invalidf(op, "%s.app %q is not a valid DNS-1123 label", path, r.App)
		}
		if prev, dup := seen[r.App]; dup {
			return fault.Invalidf(op, "%s repeats the app %q of %s", path, r.App, prev)
		}
		seen[r.App] = path
		if r.Version == "" {
			continue
		}
		if _, err := semver.NewConstraint(r.Version); err != nil {
			return fault.Invalidf(op, "%s.version %q is not a version range: %v", path, r.Version, err)
		}
	}
	return nil
}

// validateHooks refuses a hook that names no functions entry of this App or a ref entry, a name twice in one list, and
// a pre-hook Function linking to a functions entry that is neither a ref nor a pre-hook: that entry is written after
// the pre-hooks, so the link would reach no Function on an install and the old spec on an upgrade (ADR-0214 Decision
// 1).
func (a *App) validateHooks(op string) error {
	h := a.Spec.Hooks
	if h == nil {
		return nil
	}
	declared := make(map[ObjectName]*AppFunction, len(a.Spec.Functions))
	for i := range a.Spec.Functions {
		if f := &a.Spec.Functions[i]; f.Ref == "" {
			declared[f.Name] = f
		}
	}
	for _, point := range []struct {
		name  string
		hooks []AppHook
	}{{"preApply", h.PreApply}, {"postApply", h.PostApply}} {
		seen := make(map[ObjectName]string, len(point.hooks))
		for i, hk := range point.hooks {
			path := fmt.Sprintf("spec.hooks.%s[%d].function", point.name, i)
			if declared[hk.Function] == nil {
				return fault.Invalidf(op, "%s %q is not a function of this App", path, hk.Function)
			}
			if prev, dup := seen[hk.Function]; dup {
				return fault.Invalidf(op, "%s repeats %q of %s", path, hk.Function, prev)
			}
			seen[hk.Function] = path
		}
	}
	pre := make(map[ObjectName]bool, len(h.PreApply))
	for _, hk := range h.PreApply {
		pre[hk.Function] = true
	}
	for i, hk := range h.PreApply {
		for _, l := range declared[hk.Function].Bindings.Links {
			if declared[l.Target] != nil && !pre[l.Target] {
				return fault.Invalidf(op, "spec.hooks.preApply[%d].function %q links to %q, written after the pre-hooks", i, hk.Function, l.Target)
			}
		}
	}
	return nil
}

// validateSecrets checks the secrets entries (ADR-0213 Decision 6). Only an App's may define a Store with keys, which
// the parts that name it wait for: those of a Store that one of the App's Jobs owns (ADR-0379 Decision 8).
func (a *App) validateSecrets(op string) error {
	return validateSecretDeclarations(op, a.Spec.Secrets, func(owner WorkloadRef) bool {
		return owner.Kind == KindJob && slices.ContainsFunc(a.Spec.Jobs, func(j AppJob) bool { return cmp.Or(j.Name, j.Ref) == owner.Name })
	})
}

// validateWriters refuses two writers of one object, since they would overwrite each other (Decision 3, amended in
// place for #924): an entry named like an object another part's reconciler writes, a Site's Route (<site>) and a
// Workflow's step Function (<workflow>-<step>), and two such objects of one kind and name. A part declares no store
// of its own (validatePartRoots), so none is checked here. declared maps each declared entry's object to its path.
func (a *App) validateWriters(op string, declared map[ObjectRef]string) error {
	made := make(map[ObjectRef]string)
	clash := func(field string, kind Kind, name ObjectName) error {
		obj := ObjectRef{Kind: kind, Name: name}
		if p, ok := declared[obj]; ok {
			return fault.Invalidf(op, "%s and %s.name both write %s/%s: one object would have two writers", field, p, kind, name)
		}
		if p, ok := made[obj]; ok {
			return fault.Invalidf(op, "%s and %s both write %s/%s: one object would have two writers", p, field, kind, name)
		}
		made[obj] = field
		return nil
	}
	for i := range a.Spec.Sites {
		s := &a.Spec.Sites[i]
		if s.Ref != "" {
			continue
		}
		if err := clash(fmt.Sprintf("spec.sites[%d].name", i), KindRoute, s.Name); err != nil {
			return err
		}
	}
	for i := range a.Spec.Workflows {
		w := &a.Spec.Workflows[i]
		if w.Ref != "" {
			continue
		}
		for j := range w.Steps {
			st := &w.Steps[j]
			if st.Function == nil || st.Function.Image == "" {
				continue
			}
			if err := clash(fmt.Sprintf("spec.workflows[%d].steps[%d].name", i, j), KindFunction, StepFunctionName(w.Name, st.Name)); err != nil {
				return err
			}
		}
	}
	return nil
}

// appEntry is one section entry: its field path, its kind, the fields every section shares, whether it sets a spec
// field, and its part (nil for a ref entry).
type appEntry struct {
	path     string
	kind     Kind
	head     entryHead
	setsSpec bool
	part     Object
}

// entries lists every section entry in section order, configMaps first (ADR-0213 Decision 4). Each part is built from
// a copy of its entry's spec in which every config name of a defined configMaps entry is that entry's stored name
// (ADR-0213 Decision 3); the App's spec stays as declared.
func (a *App) entries() []appEntry {
	meta := func(n ObjectName) ObjectMeta {
		return ObjectMeta{Name: n, Namespace: a.Namespace, ResourceGroup: a.ResourceGroup}
	}
	s := &a.Spec
	var out []appEntry
	stored := make(map[ObjectName]ObjectName, len(s.ConfigMaps))
	for i, e := range s.ConfigMaps {
		name := e.Name
		if e.Ref == "" && e.Name != "" {
			name = AppConfigMapName(e.Name, e.ConfigMapSpec)
			stored[e.Name] = name
		}
		out = append(out, newEntry("configMaps", i, entryHead{Name: e.Name, Ref: e.Ref}, e.ConfigMapSpec,
			&ConfigMap{TypeMeta: typeMetaFor(KindConfigMap), ObjectMeta: meta(name), Spec: e.ConfigMapSpec}))
	}
	for i, e := range s.KV {
		out = append(out, newEntry("kv", i, entryHead{e.Name, e.Ref, e.Deletion}, e.KVStoreSpec,
			&KVStore{TypeMeta: typeMetaFor(KindKVStore), ObjectMeta: meta(e.Name), Spec: e.KVStoreSpec}))
	}
	for i, e := range s.Buckets {
		out = append(out, newEntry("buckets", i, entryHead{e.Name, e.Ref, e.Deletion}, e.BucketSpec,
			&Bucket{TypeMeta: typeMetaFor(KindBucket), ObjectMeta: meta(e.Name), Spec: e.BucketSpec}))
	}
	for i, e := range s.SQL {
		out = append(out, newEntry("sql", i, entryHead{e.Name, e.Ref, e.Deletion}, e.SQLDatabaseSpec,
			&SQLDatabase{TypeMeta: typeMetaFor(KindSQLDatabase), ObjectMeta: meta(e.Name), Spec: e.SQLDatabaseSpec}))
	}
	out = append(out, storeEntries(s.Secrets, meta)...)
	for i, e := range s.OIDCClients {
		out = append(out, newEntry("oidcClients", i, entryHead{Name: e.Name, Ref: e.Ref}, e.OIDCClientSpec,
			&OIDCClient{TypeMeta: typeMetaFor(KindOIDCClient), ObjectMeta: meta(e.Name), Spec: e.OIDCClientSpec}))
	}
	for i, e := range s.Addons {
		out = append(out, newEntry("addons", i, entryHead{Name: e.Name, Ref: e.Ref}, e.AddonObjectSpec,
			&AddonObject{TypeMeta: typeMetaFor(KindAddonObject), ObjectMeta: meta(e.Name), Spec: e.AddonObjectSpec}))
	}
	for i, e := range s.Functions {
		spec := e.FunctionSpec
		spec.Bindings.Config = repoint(spec.Bindings.Config, stored)
		out = append(out, newEntry("functions", i, entryHead{Name: e.Name, Ref: e.Ref}, e.FunctionSpec,
			&Function{TypeMeta: typeMetaFor(KindFunction), ObjectMeta: meta(e.Name), Spec: spec}))
	}
	for i, e := range s.Jobs {
		spec := e.JobSpec
		spec.Bindings.Config = repoint(spec.Bindings.Config, stored)
		out = append(out, newEntry("jobs", i, entryHead{Name: e.Name, Ref: e.Ref}, e.JobSpec,
			&Job{TypeMeta: typeMetaFor(KindJob), ObjectMeta: meta(e.Name), Spec: spec}))
	}
	for i, e := range s.Workflows {
		out = append(out, newEntry("workflows", i, entryHead{Name: e.Name, Ref: e.Ref}, e.WorkflowSpec,
			&Workflow{TypeMeta: typeMetaFor(KindWorkflow), ObjectMeta: meta(e.Name), Spec: repointSteps(e.WorkflowSpec, stored)}))
	}
	for i, e := range s.EventSources {
		out = append(out, newEntry("eventSources", i, entryHead{Name: e.Name, Ref: e.Ref}, e.EventSourceSpec,
			&EventSource{TypeMeta: typeMetaFor(KindEventSource), ObjectMeta: meta(e.Name), Spec: e.EventSourceSpec}))
	}
	for i, e := range s.Sensors {
		out = append(out, newEntry("sensors", i, entryHead{Name: e.Name, Ref: e.Ref}, e.SensorSpec,
			&Sensor{TypeMeta: typeMetaFor(KindSensor), ObjectMeta: meta(e.Name), Spec: e.SensorSpec}))
	}
	for i, e := range s.Routes {
		out = append(out, newEntry("routes", i, entryHead{Name: e.Name, Ref: e.Ref}, e.RouteSpec,
			&Route{TypeMeta: typeMetaFor(KindRoute), ObjectMeta: meta(e.Name), Spec: e.RouteSpec}))
	}
	for i, e := range s.Sites {
		spec := e.SiteSpec
		spec.RuntimeConfig = repointRuntimeConfig(spec.RuntimeConfig, stored)
		if len(spec.Buckets) == 0 && spec.ServedBucket() != "" {
			// a part binds the App's Bucket (ADR-0248 Decision 2), so its Site refers to it and never edits it
			spec.Buckets = []BucketEntry{{Ref: spec.ServedBucket()}}
		}
		out = append(out, newEntry("sites", i, entryHead{Name: e.Name, Ref: e.Ref}, e.SiteSpec,
			&Site{TypeMeta: typeMetaFor(KindSite), ObjectMeta: meta(e.Name), Spec: spec}))
	}
	for i, e := range s.Lakes {
		spec := e.LakeSpec
		spec.Bindings.Config = repoint(spec.Bindings.Config, stored)
		out = append(out, newEntry("lakes", i, entryHead{Name: e.Name, Ref: e.Ref}, e.LakeSpec,
			&Lake{TypeMeta: typeMetaFor(KindLake), ObjectMeta: meta(e.Name), Spec: spec}))
	}
	for i, e := range s.BackupSchedules {
		spec := e.BackupScheduleSpec
		if reflect.ValueOf(spec.Scope).IsZero() {
			spec.Scope.App = a.Name
		}
		out = append(out, newEntry("backupSchedules", i, entryHead{Name: e.Name, Ref: e.Ref}, e.BackupScheduleSpec,
			&BackupSchedule{TypeMeta: typeMetaFor(KindBackupSchedule), ObjectMeta: meta(e.Name), Spec: spec}))
	}
	return out
}

// repointRuntimeConfig returns rc with a configMap that names a defined configMaps entry set to that entry's stored
// name, in a copy, so the App's declared spec and the AppRevision built from it stay as written (ADR-0239 Decision 5).
func repointRuntimeConfig(rc *SiteRuntimeConfig, stored map[ObjectName]ObjectName) *SiteRuntimeConfig {
	if rc == nil {
		return nil
	}
	name, ok := stored[rc.ConfigMap]
	if !ok {
		return rc
	}
	c := *rc
	c.ConfigMap = name
	return &c
}

// repoint returns names with each name of a defined configMaps entry replaced by its stored name, in a new slice when
// one is replaced, so the entry's spec is not changed (ADR-0213 Decision 3).
func repoint(names []ObjectName, stored map[ObjectName]ObjectName) []ObjectName {
	var out []ObjectName
	for i, n := range names {
		if s, ok := stored[n]; ok {
			if out == nil {
				out = slices.Clone(names)
			}
			out[i] = s
		}
	}
	if out == nil {
		return names
	}
	return out
}

// repointSteps returns spec with each image step's function.bindings.config repointed on copies of its steps, the config that
// the Workflow copies into the step Function (ADR-0213 Decision 3).
func repointSteps(spec WorkflowSpec, stored map[ObjectName]ObjectName) WorkflowSpec {
	if len(stored) == 0 {
		return spec
	}
	spec.Steps = slices.Clone(spec.Steps)
	for j := range spec.Steps {
		if f := spec.Steps[j].Function; f != nil && f.Image != "" {
			fc := *f
			fc.Bindings.Config = repoint(f.Bindings.Config, stored)
			spec.Steps[j].Function = &fc
		}
	}
	return spec
}

func newEntry[S partSpec](section string, i int, head entryHead, spec S, part Object) appEntry {
	e := appEntry{
		path:     fmt.Sprintf("spec.%s[%d]", section, i),
		kind:     part.GroupVersionKind().Kind,
		head:     head,
		setsSpec: !reflect.ValueOf(spec).IsZero(),
	}
	if head.Ref == "" {
		e.part = part
	}
	return e
}

// object is the name of the object the entry names: its part's, which a defined ConfigMap stores under
// AppConfigMapName, or its ref.
func (e *appEntry) object() ObjectName {
	if e.part != nil {
		return e.part.GetObjectMeta().Name
	}
	return e.head.Ref
}

// validate checks the entry's own fields: a name, or a ref and nothing else (Decision 2).
func (e *appEntry) validate(op string) error {
	h := e.head
	switch {
	case h.Name == "" && h.Ref == "":
		return fault.Invalidf(op, "%s sets neither name nor ref", e.path)
	case h.Ref != "" && (h.Name != "" || h.Deletion != "" || e.setsSpec):
		return fault.Invalidf(op, "%s sets ref and another field: a ref entry only names an existing %s", e.path, e.kind)
	case h.Ref != "":
		if !dnsLabel.MatchString(string(h.Ref)) {
			return fault.Invalidf(op, "%s.ref %q is not a valid DNS-1123 label", e.path, h.Ref)
		}
		return nil
	}
	if !dnsLabel.MatchString(string(h.Name)) {
		return fault.Invalidf(op, "%s.name %q is not a valid DNS-1123 label", e.path, h.Name)
	}
	switch h.Deletion {
	case "", DeletionRetain, DeletionDelete:
		return nil
	default:
		return fault.Invalidf(op, "%s.deletion %q must be %q or %q", e.path, h.Deletion, DeletionRetain, DeletionDelete)
	}
}

// partError puts a part's refusal at its entry's path: a kind's Validate names fields from the root of its own
// spec, which the App holds at the entry (spec.tables[0].name of a KVStore is spec.kv[0].tables[0].name).
func partError(op, path string, err error) error {
	msg := err.Error()
	var fe *fault.Error
	if errors.As(err, &fe) {
		msg = strings.TrimPrefix(msg, fe.Op+": ")
	}
	if rooted := strings.ReplaceAll(msg, "spec.", path+"."); rooted != msg {
		return fault.Invalidf(op, "%s", rooted)
	}
	return fault.Invalidf(op, "%s: %s", path, msg)
}

// entryHead is the fields a section entry adds to its kind's spec.
type entryHead struct {
	Name     ObjectName     `json:"name,omitempty"`
	Ref      ObjectName     `json:"ref,omitempty"`
	Deletion DeletionPolicy `json:"deletion,omitempty"`
}

// partSpec is the spec of a kind that has a section.
type partSpec interface {
	ConfigMapSpec | KVStoreSpec | BucketSpec | FunctionSpec | JobSpec | WorkflowSpec | EventSourceSpec | SensorSpec |
		RouteSpec | SiteSpec | LakeSpec | BackupScheduleSpec | SQLDatabaseSpec | AddonObjectSpec | OIDCClientSpec | SecretSpec
}

// marshalEntry writes an entry's head, then its spec's fields only when the spec is set: a ref entry goes out as
// {"ref": …}, where a zero spec would carry required nested fields (a Site's bucket.name) the API schema refuses.
func marshalEntry[S partSpec](head entryHead, spec S) ([]byte, error) {
	h, err := json.Marshal(head)
	if err != nil || reflect.ValueOf(spec).IsZero() {
		return h, err
	}
	b, err := json.Marshal(spec)
	switch {
	case err != nil:
		return nil, err
	case len(h) == len("{}"):
		return b, nil
	case len(b) == len("{}"):
		return h, nil
	}
	return append(append(h[:len(h)-1:len(h)-1], ','), b[1:]...), nil
}

// entrySchema is a section entry's schema (Decision 2): the kind's spec fields plus name, ref and, for a store,
// deletion; additionalProperties false and no required list, since a ref entry sets no spec field.
func entrySchema(r huma.Registry, spec reflect.Type, deletion bool) *huma.Schema {
	base := r.Schema(spec, true, "")
	if base.Ref != "" {
		base = r.SchemaFromRef(base.Ref)
	}
	props := make(map[string]*huma.Schema, len(base.Properties)+3)
	maps.Copy(props, base.Properties)
	name := dnsLabelSchema()
	name.Description = "The object's name. It takes the namespace and resource group of the resource that declares it."
	ref := dnsLabelSchema()
	ref.Description = "The name of an existing object of this kind in the namespace of the resource that declares it. A ref entry sets no other field."
	props["name"], props["ref"] = name, ref
	if deletion {
		d := DeletionPolicy("").Schema(r)
		d.Description = "retain (the default) keeps the store and its data when the resource that declares it is deleted, and delete removes them. An App applies the same choice when it drops the entry."
		props["deletion"] = d
	}
	return &huma.Schema{Type: huma.TypeObject, Properties: props, AdditionalProperties: false}
}
