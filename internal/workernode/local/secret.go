package local

import (
	"context"
	"encoding/json"
	"log/slog"
	"net/http"
	"slices"

	"github.com/pyvvo/funcd/api/fault"
	v1 "github.com/pyvvo/funcd/api/types/v1alpha1"
	"github.com/pyvvo/funcd/internal/kvstore"
	"github.com/pyvvo/funcd/internal/quota"
	"github.com/pyvvo/funcd/internal/secrets"
)

// Secrets is the function-facing secret port the local API routes to (ADR-0249, ADR-0379): the Secrets the caller binds,
// checked on every call. As for KV, the caller's namespace and function come from the sandbox's fixed Ref, never from the
// request.
type Secrets interface {
	// List and Get read the bound config Secrets, merged.
	List(ctx context.Context, ns v1.NamespaceName, fn v1.WorkloadRef) ([]string, error)
	Get(ctx context.Context, ns v1.NamespaceName, fn v1.WorkloadRef, key string) (value string, found bool, err error)
	// GetFrom and ListFrom read one bound Secret, a config Secret or a Store.
	GetFrom(ctx context.Context, ns v1.NamespaceName, fn v1.WorkloadRef, binding, key string) (value string, found bool, err error)
	ListFrom(ctx context.Context, ns v1.NamespaceName, fn v1.WorkloadRef, binding, prefix string) ([]string, error)
	// Put and Delete write one key of Store binding, which the caller binds and may write.
	Put(ctx context.Context, ns v1.NamespaceName, fn v1.WorkloadRef, binding, key, value string) error
	Delete(ctx context.Context, ns v1.NamespaceName, fn v1.WorkloadRef, binding, key string) error
}

// maxSecretBytes caps a write's body, as SQL's does (ADR-0327 Decision 4).
const maxSecretBytes = 1 << 20

// SecretFacet serves the /secret routes over s (ADR-0249, ADR-0379).
func SecretFacet(s Secrets) Facet {
	return Facet{segment: "secret", register: func(mux facetMux, caller Ref, logger *slog.Logger) {
		registerSecrets(mux, caller, s, logger)
	}}
}

// secretKeys and secretValue are the bodies of a list and of a read.
type secretKeys struct {
	Keys []string `json:"keys"`
}

type secretValue struct {
	Value string `json:"value"`
}

// registerSecrets adds GET /secret and GET /secret/{key} over the config Secrets, and GET, PUT and DELETE
// /secret/{binding}/{key...} and GET /secret?binding=&prefix= over one Secret, routed to s with the sandbox's fixed
// namespace and function. 404 is only a key that does not exist (ADR-0379 Decision 6); a failed check is its problem
// document (403 on a deny). Values are never logged. Each endpoint declares its known causes (ADR-0330).
func registerSecrets(mux facetMux, caller Ref, s Secrets, logger *slog.Logger) {
	ns, fn := caller.Namespace, caller.Workload()
	read := []*fault.KnownCause{secrets.ErrCallerMissing, secrets.ErrReadDenied, secrets.ErrSecretMissing}
	named := []*fault.KnownCause{secrets.ErrNoBinding, secrets.ErrStoreNotReady}
	overLimit := []*fault.KnownCause{kvstore.ErrKeyOverLimit}
	write := []*fault.KnownCause{secrets.ErrCallerMissing, secrets.ErrNoBinding, secrets.ErrSecretMissing,
		secrets.ErrConfigReadOnly, secrets.ErrWriteDenied, secrets.ErrStoreNotReady}
	lookup := slices.Concat(read, []*fault.KnownCause{secrets.ErrValueNotText, ErrSecretKeyNotFound})
	put := slices.Concat([]*fault.KnownCause{ErrBodyTooLarge, ErrBodyUnreadable, ErrSecretBodyInvalid}, write,
		[]*fault.KnownCause{secrets.ErrValueNotText, kvstore.ErrValueOverCap, kvstore.ErrKeyOverCap, quota.ErrFloorReached,
			quota.ErrExceeded, quota.ErrUnreadable})
	handle(mux, logger, "GET /secret", slices.Concat(read, []*fault.KnownCause{secrets.ErrValueNotText}, named), func(w http.ResponseWriter, r *http.Request) error {
		q := r.URL.Query()
		var keys []string
		var err error
		if q.Has("binding") {
			keys, err = s.ListFrom(r.Context(), ns, fn, q.Get("binding"), q.Get("prefix"))
		} else {
			keys, err = s.List(r.Context(), ns, fn)
		}
		if err != nil {
			logger.Warn("secret list denied/failed", "caller", caller.String(), "err", err.Error())
			return err
		}
		writeSecret(w, secretKeys{Keys: keys})
		return nil
	})
	handle(mux, logger, "GET /secret/{key}", lookup, func(w http.ResponseWriter, r *http.Request) error {
		key := r.PathValue("key")
		value, found, err := s.Get(r.Context(), ns, fn, key)
		if err == nil && !found {
			err = ErrSecretKeyNotFound.Errorf("workernode.local.secret.get", "no Secret that %s binds holds key %q", fn, key)
		}
		if err != nil {
			logger.Warn("secret get denied/failed", "caller", caller.String(), "key", key, "err", err.Error())
			return err
		}
		writeSecret(w, secretValue{Value: value})
		return nil
	})
	handle(mux, logger, "GET /secret/{binding}/{key...}", slices.Concat(lookup, named, overLimit), func(w http.ResponseWriter, r *http.Request) error {
		binding, key := r.PathValue("binding"), r.PathValue("key")
		value, found, err := s.GetFrom(r.Context(), ns, fn, binding, key)
		if err == nil && !found {
			return ErrSecretKeyNotFound.Errorf("workernode.local.secret.get", "Secret %q holds no key %q", binding, key)
		}
		if err != nil {
			logger.Warn("secret get denied/failed", "caller", caller.String(), "binding", binding, "key", key, "err", err.Error())
			return err
		}
		writeSecret(w, secretValue{Value: value})
		return nil
	})
	handle(mux, logger, "PUT /secret/{binding}/{key...}", put, func(w http.ResponseWriter, r *http.Request) error {
		const op = "workernode.local.secret.put"
		binding, key := r.PathValue("binding"), r.PathValue("key")
		body, err := readBody(w, r, op, maxSecretBytes)
		var in secretValue
		if err == nil && json.Unmarshal(body, &in) != nil {
			err = ErrSecretBodyInvalid.Errorf(op, `the body must be {"value": "<text>"}`)
		}
		if err == nil {
			err = s.Put(r.Context(), ns, fn, binding, key, in.Value)
		}
		return writeSecretChange(w, logger, caller, "put", binding, key, err)
	})
	handle(mux, logger, "DELETE /secret/{binding}/{key...}", slices.Concat(write, overLimit), func(w http.ResponseWriter, r *http.Request) error {
		binding, key := r.PathValue("binding"), r.PathValue("key")
		return writeSecretChange(w, logger, caller, "delete", binding, key, s.Delete(r.Context(), ns, fn, binding, key))
	})
}

// writeSecretChange answers a write: 204, or returns its error, logged with no value.
func writeSecretChange(w http.ResponseWriter, logger *slog.Logger, caller Ref, verb, binding, key string, err error) error {
	if err != nil {
		logger.Warn("secret "+verb+" denied/failed", "caller", caller.String(), "binding", binding, "key", key, "err", err.Error())
		return err
	}
	w.WriteHeader(http.StatusNoContent)
	return nil
}

// writeSecret writes a successful secret read.
func writeSecret[T secretKeys | secretValue](w http.ResponseWriter, v T) {
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(v)
}
