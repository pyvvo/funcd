package v1alpha1

import (
	"crypto/rand"
	"encoding/hex"
	"fmt"

	"github.com/pyvvo/funcd/api/fault"
)

// Group and Version are the wire identity of every funcd resource.
const (
	Group   = "funcd.io"
	Version = "v1alpha1"
)

// Kind is the typed set of resource kinds.
type Kind string

const (
	KindNamespace     Kind = "Namespace"
	KindResourceGroup Kind = "ResourceGroup"
	KindFunction      Kind = "Function"
	KindRevision      Kind = "Revision"
	KindRoute         Kind = "Route"
	KindService       Kind = "Service"
	KindEventSource   Kind = "EventSource"
	KindConfigMap     Kind = "ConfigMap"
	KindSecret        Kind = "Secret"
	KindGrant         Kind = "Grant"
	KindEgressPolicy  Kind = "EgressPolicy"
	KindInvocation    Kind = "Invocation"
	KindRuntimeClass  Kind = "RuntimeClass"
	KindWorkerNode    Kind = "WorkerNode"
	KindGateway       Kind = "Gateway"
	KindKVStore       Kind = "KVStore"
	KindBucket        Kind = "Bucket"
	KindLake          Kind = "Lake"
	// KindSQLDatabase is a SQL database served by its own rqlite engine (ADR-0232).
	KindSQLDatabase Kind = "SQLDatabase"
	KindPolicy      Kind = "Policy"
	KindWorkflow    Kind = "Workflow"
	KindWorkflowRun Kind = "WorkflowRun"
	KindSensor      Kind = "Sensor"
	// KindIdentity is a user-assigned managed identity (ADR-0135, F100): a stored, status-bearing CRUD
	// resource whose reconciler issues a credential. It resolves on the wire to an S3Identity Cedar
	// principal (KindS3Identity below is the auth-only wire principal; Identity is the CRUD resource).
	KindIdentity Kind = "Identity"
	// KindRole (ADR-0136, F101) is a named data-plane permission set (a stored value-type, like Grant).
	KindRole Kind = "Role"
	// KindRolesAssignment (ADR-0136, F101) grants many (principal, role, scope) entries in one stored
	// value-type; the PDP compiles it to Cedar permits + the single-writer `writers` set.
	KindRolesAssignment Kind = "RolesAssignment"
	// KindSite (ADR-0139, F103) is a declarative static web app: an immutable bundle materialized into a
	// digest-scoped Bucket prefix, owning its Bucket + Route inline; Ready only once servable.
	KindSite Kind = "Site"
	// KindApp (ADR-0199, F113) declares a whole app in typed sections: its parts are applied, reported, pruned and
	// deleted as one.
	KindApp Kind = "App"
	// KindAppRevision (ADR-0200, F114) is an App's history and rollout record: one per changed spec, written only by
	// the App reconciler and served read-only.
	KindAppRevision Kind = "AppRevision"
	// KindBackupSchedule, KindBackup and KindRestore (ADR-0222, F111) are an app owner's backups: a schedule's
	// definition, a run record, and a request to load a run's data.
	KindBackupSchedule Kind = "BackupSchedule"
	KindBackup         Kind = "Backup"
	KindRestore        Kind = "Restore"
	// KindAddon (ADR-0332, F258) registers an add-on built outside funcd, cluster-scoped; KindAddonObject is how an
	// object of an add-on's kind is stored, the API showing it under that kind.
	KindAddon       Kind = "Addon"
	KindAddonObject Kind = "AddonObject"
	// KindAddonRevision (ADR-0339, F265) is one frozen Addon spec, cluster-scoped, written only by the Addon reconciler
	// and served read-only.
	KindAddonRevision Kind = "AddonRevision"
	// KindOIDCProvider is an OpenID Connect provider the edge signs users in with (ADR-0335, F261), whose client funcd
	// registers under client.registration (ADR-0336, F262).
	KindOIDCProvider Kind = "OIDCProvider"
	// KindOIDCClient is a sign-in client funcd registers at an OIDCProvider, which an App declares (ADR-0376, F281).
	KindOIDCClient Kind = "OIDCClient"
	// KindJob is work that runs to completion, built as a Function is; KindJobRun is one execution of a Job, which calls
	// its handler at most once (ADR-0347, F137).
	KindJob    Kind = "Job"
	KindJobRun Kind = "JobRun"
	// KindS3Identity is the external SigV4 S3 principal (ADR-0080): NOT a stored/CRUD resource —
	// it has no metastore registration (no NewObject/AllKinds/handlers), it exists only as a Cedar
	// principal type the cedar driver materializes for the external-sigv4 authz path. It is excluded
	// from Kind.Validate's known-CRUD set by design.
	KindS3Identity Kind = "S3Identity"
	// KindNetDestination is the ephemeral egress destination a worker connects to (ADR-0117, F81):
	// an AUTHORIZATION-ONLY kind (the exact KindS3Identity precedent) — NOT a stored/CRUD resource, so
	// it has no metastore registration (excluded from Kind.Validate's CRUD set / NewObject / AllKinds).
	// It exists only as the Cedar resource type the egress capability materializes for an egress::connect
	// decision. Its EntityRef reinterprets the fields: the destination rides the plain-string Path,
	// PINNED encoding Path = "<dst-ip>:<port>#<domain1>,<domain2>,…" (the "#…" domain segment is the
	// forwarder-attested set, empty for a pure-IP/CIDR target); Name/Namespace are unused.
	KindNetDestination Kind = "NetDestination"
)

// Validate returns fault.Invalid if the Kind is not one of the known kinds.
func (k Kind) Validate() error {
	switch k {
	case KindNamespace, KindResourceGroup, KindFunction, KindRevision,
		KindRoute, KindService, KindEventSource, KindConfigMap,
		KindSecret, KindGrant, KindEgressPolicy, KindInvocation,
		KindRuntimeClass, KindWorkerNode, KindGateway, KindKVStore, KindBucket,
		KindLake, KindPolicy, KindWorkflow, KindWorkflowRun, KindSensor,
		KindIdentity, KindRole, KindRolesAssignment, KindSite, KindApp, KindAppRevision,
		KindBackupSchedule, KindBackup, KindRestore, KindSQLDatabase, KindAddon, KindAddonObject, KindAddonRevision,
		KindOIDCProvider, KindOIDCClient, KindJob, KindJobRun:
		return nil
	default:
		return fault.Invalidf("Kind.Validate", "unknown kind %q", k)
	}
}

// Namespaced reports whether this kind is namespaced. Cluster-scoped kinds:
// Namespace, RuntimeClass, WorkerNode, Gateway, Addon, AddonRevision.
func (k Kind) Namespaced() bool {
	switch k {
	case KindNamespace, KindRuntimeClass, KindWorkerNode, KindGateway, KindAddon, KindAddonRevision:
		return false
	default:
		return true
	}
}

// GVK returns the GroupVersionKind for this kind.
func (k Kind) GVK() GroupVersionKind {
	return GroupVersionKind{Group: Group, Version: Version, Kind: k}
}

// GroupVersionKind is the (Group, Version, Kind) triple used for registry lookup,
// ObjectRef identity, and codegen.
type GroupVersionKind struct {
	Group   string
	Version string
	Kind    Kind
}

// APIVersion returns the wire apiVersion string, e.g. "funcd.io/v1alpha1".
func (gvk GroupVersionKind) APIVersion() string {
	return fmt.Sprintf("%s/%s", gvk.Group, gvk.Version)
}

// String returns a human-readable representation.
func (gvk GroupVersionKind) String() string {
	return fmt.Sprintf("%s/%s, Kind=%s", gvk.Group, gvk.Version, gvk.Kind)
}

// TypeMeta carries the wire identity of a resource.
type TypeMeta struct {
	APIVersion string `json:"apiVersion"`
	Kind       Kind   `json:"kind"`
}

// ObjectMeta is the shared metadata embedded by every resource kind.
// resourceGroup is required for namespaced kinds (F22); tags are optional.
// Carrier bookkeeping fields (UID, Generation, ResourceVersion, …) are
// set by the store; their lifecycle semantics are owned by the store/controller ADRs.
type ObjectMeta struct {
	// Name is the resource name. omitempty (not "required") so a create may omit it in favour of
	// GenerateName; the store still requires a non-empty Name (ObjectMeta.Validate) once assigned.
	Name ObjectName `json:"name,omitempty" doc:"The object's name, unique among the objects of its kind in its namespace. A create may leave it empty and set generateName instead."`
	// GenerateName is an optional NAME PREFIX for server-side name generation (the k8s pattern): when Name
	// is empty and GenerateName is set, the create path fills Name = GenerateName + a random suffix
	// (GenerateObjectName), retrying on the rare collision. Ignored once Name is set. A plain prefix string
	// (a trailing '-' is idiomatic and allowed — the generated Name is what must be a valid label).
	GenerateName  string            `json:"generateName,omitempty" pattern:"^[a-z0-9][a-z0-9-]{0,62}$" doc:"A prefix from which funcd makes the name, adding a random suffix, when a create leaves name empty."`
	Namespace     NamespaceName     `json:"namespace,omitempty" doc:"The namespace the object belongs to. A cluster-scoped kind has none."`
	ResourceGroup ResourceGroupName `json:"resourceGroup,omitempty" doc:"The resource group the object belongs to, within its namespace."`
	Tags          Tags              `json:"tags,omitempty" doc:"Labels on the object, as keys and values."`
	UID           UID               `json:"uid,omitempty" doc:"The object's unique ID, which funcd sets when it creates the object."`
	Generation    int64             `json:"generation,omitempty" doc:"Set by funcd: 1 when the object is created, then one more each time its spec changes."`
	// ResourceVersion is opaque: "<timeline>-<n>", or a plain "<n>" on an object written before timelines
	// (ADR-0202). Compare it for equality only; a version minted by another store or before a restore
	// matches none this store holds.
	ResourceVersion string           `json:"resourceVersion,omitempty" doc:"An opaque version of the stored object, which funcd sets. An update that sends it gets a conflict when the object changed since; compare it for equality only."`
	CreationTime    Timestamp        `json:"creationTimestamp,omitzero" doc:"When funcd created the object."`
	DeletionTime    *Timestamp       `json:"deletionTimestamp,omitempty" doc:"When funcd held the object at its deletion: an object of an Engineless add-on kind with deletion: delete stays, deleting, until its Function has destroyed what it holds. funcd sets it on no other object, and a write keeps it."`
	OwnerReferences []OwnerReference `json:"ownerReferences,omitempty" doc:"The objects that own this one. funcd deletes an owned object when its owner goes."`
	Finalizers      []string         `json:"finalizers,omitempty" doc:"funcd does not read it."`
}

// Validate checks the ObjectMeta against envelope rules. Scope is derived from
// k.Namespaced() — the kind is the single source of scope.
func (m *ObjectMeta) Validate(k Kind) error {
	if err := m.Name.Validate(); err != nil {
		return fault.Invalidf("ObjectMeta.Validate", "invalid name: %v", err)
	}
	if k.Namespaced() {
		if m.Namespace == "" {
			return fault.Invalidf("ObjectMeta.Validate", "namespace is required for namespaced kind %q", k)
		}
		if err := m.Namespace.Validate(); err != nil {
			return fault.Invalidf("ObjectMeta.Validate", "invalid namespace: %v", err)
		}
		if m.ResourceGroup == "" {
			return fault.Invalidf("ObjectMeta.Validate", "resourceGroup is required for kind %q", k)
		}
		if err := m.ResourceGroup.Validate(); err != nil {
			return fault.Invalidf("ObjectMeta.Validate", "invalid resourceGroup: %v", err)
		}
	} else {
		if m.Namespace != "" {
			return fault.Invalidf("ObjectMeta.Validate", "namespace must be empty for cluster-scoped kind %q", k)
		}
		// cluster-scoped kinds do not require a resourceGroup
		if m.ResourceGroup != "" {
			if err := m.ResourceGroup.Validate(); err != nil {
				return fault.Invalidf("ObjectMeta.Validate", "invalid resourceGroup: %v", err)
			}
		}
	}
	return nil
}

// Promoted accessors — pointer receiver so they satisfy the Object interface on *Kind.

// GetObjectMeta returns the ObjectMeta pointer for generic store/admission stamping.
func (m *ObjectMeta) GetObjectMeta() *ObjectMeta { return m }

// GetName returns the resource name.
func (m *ObjectMeta) GetName() ObjectName { return m.Name }

// nameSuffixHexBytes is the random-suffix width for GenerateObjectName: 4 crypto/rand bytes → 8 hex chars,
// i.e. 16^8 ≈ 4.3e9 names per prefix (uniqueness is still enforced by store.Create's conflict retry).
const nameSuffixHexBytes = 4

// GenerateObjectName builds a unique object name from a prefix: the prefix (truncated so the whole name
// stays within the 63-char DNS-1123 label limit) followed by a random 8-hex-char suffix. It is the single
// name-generation convention for server-side ObjectMeta.GenerateName and the Sensor's WorkflowRun names.
func GenerateObjectName(prefix string) ObjectName {
	if max := 63 - nameSuffixHexBytes*2; len(prefix) > max {
		prefix = prefix[:max]
	}
	b := make([]byte, nameSuffixHexBytes)
	if _, err := rand.Read(b); err != nil { // crypto/rand failure is near-impossible; degrade to a fixed suffix
		return ObjectName(prefix + "00000000")
	}
	return ObjectName(prefix + hex.EncodeToString(b))
}

// GetNamespace returns the namespace (empty for cluster-scoped kinds).
func (m *ObjectMeta) GetNamespace() NamespaceName { return m.Namespace }

// GetResourceGroup returns the resource group.
func (m *ObjectMeta) GetResourceGroup() ResourceGroupName { return m.ResourceGroup }

// GetGeneration returns the current generation.
func (m *ObjectMeta) GetGeneration() int64 { return m.Generation }

// ObjectRef addresses an object within the single v1alpha1 group/version.
// Cross-version refs (the v1 graduation) would add an apiVersion field.
type ObjectRef struct {
	Kind      Kind          `json:"kind" doc:"The kind of the object it names."`
	Namespace NamespaceName `json:"namespace,omitempty" doc:"The namespace of the object it names."`
	Name      ObjectName    `json:"name" doc:"The name of the object it names."`
}

// OwnerReference establishes a parent-child relationship between resources.
type OwnerReference struct {
	ObjectRef          `json:",inline"`
	UID                UID  `json:"uid" doc:"The owner's unique ID."`
	Controller         bool `json:"controller,omitempty" doc:"Whether this owner is the one that manages the object."`
	BlockOwnerDeletion bool `json:"blockOwnerDeletion,omitempty" doc:"funcd does not read it."`
}

// ControllerOf returns the controller OwnerReference of refs, the first one marked Controller.
func ControllerOf(refs []OwnerReference) (OwnerReference, bool) {
	for _, r := range refs {
		if r.Controller {
			return r, true
		}
	}
	return OwnerReference{}, false
}

// ControlledBy reports whether refs' controller reference is the object of kind with uid.
func ControlledBy(refs []OwnerReference, kind Kind, uid UID) bool {
	r, ok := ControllerOf(refs)
	return ok && r.Kind == kind && r.UID == uid
}

// Object is the generic interface satisfied by every resource kind. The store
// persists and the controller watches through this interface — no per-kind switch.
type Object interface {
	GroupVersionKind() GroupVersionKind
	GetObjectMeta() *ObjectMeta
	GetName() ObjectName
	GetNamespace() NamespaceName
	GetResourceGroup() ResourceGroupName
	GetGeneration() int64
	Validate() error
}

// StatusObject is the optional extension implemented by kinds with observed state,
// giving the controller a generic status write-back seam.
// ConfigMap, Secret, Grant, and EgressPolicy do NOT implement it.
type StatusObject interface {
	Object
	GetStatus() *Status
}

// validateMeta is the shared envelope check every kind's Validate() calls.
// It verifies TypeMeta matches the kind's GVK, then delegates to ObjectMeta.Validate.
func validateMeta(tm TypeMeta, m *ObjectMeta, k Kind) error {
	expectedGVK := k.GVK()
	if tm.APIVersion != expectedGVK.APIVersion() {
		return fault.Invalidf("validateMeta", "apiVersion %q does not match kind %q", tm.APIVersion, k)
	}
	if tm.Kind != k {
		return fault.Invalidf("validateMeta", "kind %q does not match expected kind %q", tm.Kind, k)
	}
	return m.Validate(k)
}

// Registry — stateless (no package-level mutable state; ADR-0002 §5).

// NewObject returns a zero-valued typed Object for the given kind with TypeMeta stamped.
// Returns false if the kind is unknown.
func NewObject(k Kind) (Object, bool) {
	switch k {
	case KindNamespace:
		ns := &Namespace{}
		ns.TypeMeta = typeMetaFor(k)
		return ns, true
	case KindResourceGroup:
		rg := &ResourceGroup{}
		rg.TypeMeta = typeMetaFor(k)
		return rg, true
	case KindFunction:
		fn := &Function{}
		fn.TypeMeta = typeMetaFor(k)
		return fn, true
	case KindRevision:
		rev := &Revision{}
		rev.TypeMeta = typeMetaFor(k)
		return rev, true
	case KindRoute:
		r := &Route{}
		r.TypeMeta = typeMetaFor(k)
		return r, true
	case KindService:
		svc := &Service{}
		svc.TypeMeta = typeMetaFor(k)
		return svc, true
	case KindEventSource:
		es := &EventSource{}
		es.TypeMeta = typeMetaFor(k)
		return es, true
	case KindConfigMap:
		cfg := &ConfigMap{}
		cfg.TypeMeta = typeMetaFor(k)
		return cfg, true
	case KindSecret:
		s := &Secret{}
		s.TypeMeta = typeMetaFor(k)
		return s, true
	case KindGrant:
		g := &Grant{}
		g.TypeMeta = typeMetaFor(k)
		return g, true
	case KindEgressPolicy:
		ep := &EgressPolicy{}
		ep.TypeMeta = typeMetaFor(k)
		return ep, true
	case KindInvocation:
		inv := &Invocation{}
		inv.TypeMeta = typeMetaFor(k)
		return inv, true
	case KindRuntimeClass:
		rc := &RuntimeClass{}
		rc.TypeMeta = typeMetaFor(k)
		return rc, true
	case KindWorkerNode:
		w := &WorkerNode{}
		w.TypeMeta = typeMetaFor(k)
		return w, true
	case KindGateway:
		gw := &Gateway{}
		gw.TypeMeta = typeMetaFor(k)
		return gw, true
	case KindKVStore:
		ks := &KVStore{}
		ks.TypeMeta = typeMetaFor(k)
		return ks, true
	case KindBucket:
		b := &Bucket{}
		b.TypeMeta = typeMetaFor(k)
		return b, true
	case KindLake:
		cs := &Lake{}
		cs.TypeMeta = typeMetaFor(k)
		return cs, true
	case KindSQLDatabase:
		d := &SQLDatabase{}
		d.TypeMeta = typeMetaFor(k)
		return d, true
	case KindPolicy:
		pol := &Policy{}
		pol.TypeMeta = typeMetaFor(k)
		return pol, true
	case KindWorkflow:
		wf := &Workflow{}
		wf.TypeMeta = typeMetaFor(k)
		return wf, true
	case KindSensor:
		se := &Sensor{}
		se.TypeMeta = typeMetaFor(k)
		return se, true
	case KindWorkflowRun:
		wr := &WorkflowRun{}
		wr.TypeMeta = typeMetaFor(k)
		return wr, true
	case KindIdentity:
		id := &Identity{}
		id.TypeMeta = typeMetaFor(k)
		return id, true
	case KindRole:
		ro := &Role{}
		ro.TypeMeta = typeMetaFor(k)
		return ro, true
	case KindRolesAssignment:
		ra := &RolesAssignment{}
		ra.TypeMeta = typeMetaFor(k)
		return ra, true
	case KindSite:
		si := &Site{}
		si.TypeMeta = typeMetaFor(k)
		return si, true
	case KindApp:
		app := &App{}
		app.TypeMeta = typeMetaFor(k)
		return app, true
	case KindAppRevision:
		ar := &AppRevision{}
		ar.TypeMeta = typeMetaFor(k)
		return ar, true
	case KindBackupSchedule:
		bs := &BackupSchedule{}
		bs.TypeMeta = typeMetaFor(k)
		return bs, true
	case KindBackup:
		bk := &Backup{}
		bk.TypeMeta = typeMetaFor(k)
		return bk, true
	case KindRestore:
		rs := &Restore{}
		rs.TypeMeta = typeMetaFor(k)
		return rs, true
	case KindAddon:
		a := &Addon{}
		a.TypeMeta = typeMetaFor(k)
		return a, true
	case KindAddonObject:
		o := &AddonObject{}
		o.TypeMeta = typeMetaFor(k)
		return o, true
	case KindAddonRevision:
		r := &AddonRevision{}
		r.TypeMeta = typeMetaFor(k)
		return r, true
	case KindOIDCProvider:
		p := &OIDCProvider{}
		p.TypeMeta = typeMetaFor(k)
		return p, true
	case KindOIDCClient:
		c := &OIDCClient{}
		c.TypeMeta = typeMetaFor(k)
		return c, true
	case KindJob:
		j := &Job{}
		j.TypeMeta = typeMetaFor(k)
		return j, true
	case KindJobRun:
		r := &JobRun{}
		r.TypeMeta = typeMetaFor(k)
		return r, true
	default:
		return nil, false
	}
}

// AllKinds returns all kinds in a stable order.
func AllKinds() []Kind {
	return []Kind{
		KindNamespace,
		KindResourceGroup,
		KindFunction,
		KindRevision,
		KindRoute,
		KindService,
		KindEventSource,
		KindConfigMap,
		KindSecret,
		KindGrant,
		KindEgressPolicy,
		KindInvocation,
		KindRuntimeClass,
		KindWorkerNode,
		KindGateway,
		KindKVStore,
		KindBucket,
		KindLake,
		KindPolicy,
		KindWorkflow,
		KindWorkflowRun,
		KindSensor,
		KindIdentity,
		KindRole,
		KindRolesAssignment,
		KindSite,
		KindApp,
		KindAppRevision,
		KindBackupSchedule,
		KindBackup,
		KindRestore,
		KindSQLDatabase,
		KindAddon,
		KindAddonObject,
		KindAddonRevision,
		KindOIDCProvider,
		KindOIDCClient,
		KindJob,
		KindJobRun,
	}
}

// typeMetaFor returns a TypeMeta with the apiVersion and kind pre-filled.
func typeMetaFor(k Kind) TypeMeta {
	return TypeMeta{
		APIVersion: k.GVK().APIVersion(),
		Kind:       k,
	}
}
