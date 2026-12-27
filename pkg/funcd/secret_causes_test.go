//go:build !e2e

package funcd_test

import (
	"net/http"
	"strings"
	"testing"

	v1 "github.com/pyvvo/funcd/api/types/v1alpha1"
	"github.com/pyvvo/funcd/internal/kvstore"
	"github.com/pyvvo/funcd/internal/quota"
	"github.com/pyvvo/funcd/internal/secrets"
	"github.com/pyvvo/funcd/internal/secrets/aesgcm"
	secretsvc "github.com/pyvvo/funcd/internal/services/secret"
	"github.com/pyvvo/funcd/internal/workernode/local"
	"github.com/pyvvo/funcd/pkg/funcd"
)

// secretBodyCap is the local API's cap on a Secret write's body, maxSecretBytes.
const secretBodyCap = 1 << 20

// secretCauseEnv runs a platform with opts whose default namespace holds the secret matrix's objects: Stores s, small
// and unmeasured, which writer owns, small capped and unmeasured with a quota whose usage newUnmeasurableKV cannot read;
// config Secrets c and binary, whose value is not UTF-8 text; writer and reader bind s, small and c, and denied binds s,
// which a Policy forbids it to read; dangling binds nope, a Secret that does not exist, and binder binds binary.
func secretCauseEnv(t *testing.T, opts ...funcd.Option) *causeEnv {
	t.Helper()
	p := answersPlatform(t, opts...)
	c, base := answersClient(), "http://"+p.Addr()
	for name, bound := range map[v1.ObjectName][]v1.ObjectName{"writer": {"s", "small", "unmeasured", "c"}, "reader": {"s", "small", "c"},
		"denied": {"s"}, "dangling": {"nope"}, "binder": {"binary"}} {
		fn := function(name)
		for _, n := range bound {
			fn.Spec.SecretDeclarations = append(fn.Spec.SecretDeclarations, v1.SecretDeclaration{Name: n})
		}
		fn.Spec.Bindings.Secret = bound
		create(t, c, base, fn)
	}
	small := v1.KVStoreQuota{SizeQuota: v1.SizeQuota{MaxBytes: 100}, MaxKeyBytes: 4, MaxValueBytes: 80}
	for name, spec := range map[v1.ObjectName]v1.SecretSpec{
		"s":          {Type: v1.SecretTypeStore, Owner: v1.FunctionOwner("writer")},
		"small":      {Type: v1.SecretTypeStore, Owner: v1.FunctionOwner("writer"), Quota: small},
		"unmeasured": {Type: v1.SecretTypeStore, Owner: v1.FunctionOwner("writer"), Quota: small},
		"c":          {Data: map[string][]byte{"K": []byte("v")}},
		"binary":     {Data: map[string][]byte{"B": {0xff}}},
	} {
		create(t, c, base, &v1.Secret{TypeMeta: v1.TypeMeta{APIVersion: v1.KindSecret.GVK().APIVersion(), Kind: v1.KindSecret},
			ObjectMeta: v1.ObjectMeta{Name: name, Namespace: "default", ResourceGroup: "rg1"}, Spec: spec})
	}
	create(t, c, base, &v1.Policy{TypeMeta: v1.TypeMeta{APIVersion: v1.KindPolicy.GVK().APIVersion(), Kind: v1.KindPolicy},
		ObjectMeta: v1.ObjectMeta{Name: "no-reads", Namespace: "default", ResourceGroup: "rg1"},
		Spec:       v1.PolicySpec{Cedar: `forbid(principal == Function::"default/denied", action == Action::"secret::read", resource);`}})
	return &causeEnv{p: p}
}

// TestSecretCauseMatrix is the secret service's matrix: each cause that a secret endpoint declares, provoked by one
// request.
func TestSecretCauseMatrix(t *testing.T) {
	t.Parallel()
	runCauseMatrix(t, secretCauseRows(secretEnvs{
		main:    secretCauseEnv(t, funcd.WithKVStore(newUnmeasurableKV())),
		keyless: secretCauseEnv(t, funcd.WithSecretStores(secretsvc.ModeNoKey, aesgcm.Keys{})),
		floor:   secretCauseEnv(t, funcd.WithFreeSpaceFloor(func() (int64, error) { return 0, nil }, 1)),
	}))
}

// secretEnvs are the platforms of the secret matrix: main; keyless, whose Stores take no value; and floor, whose disk
// has no room left.
type secretEnvs struct {
	main, keyless, floor *causeEnv
}

// secretCauseRows is the secret matrix over envs.
func secretCauseRows(envs secretEnvs) []causeRow {
	const (
		list, key, named = "GET /secret", "GET /secret/{key}", "GET /secret/{binding}/{key...}"
		put, del         = "PUT /secret/{binding}/{key...}", "DELETE /secret/{binding}/{key...}"
		value            = `{"value": "v"}`
	)
	get := func(path string) causeRequest { return causeRequest{method: http.MethodGet, path: path} }
	write := func(path, body string) causeRequest {
		return causeRequest{method: http.MethodPut, path: path, body: body}
	}
	sized := func(n int) string { return `{"value": "` + strings.Repeat("v", n) + `"}` }
	long := "/secret/s/" + strings.Repeat("k", v1.MaxKeyBytesLimit+1)
	main, keyless := envs.main, envs.keyless
	var rows []causeRow
	for _, e := range []struct{ endpoint, path string }{{list, "/secret"}, {key, "/secret/K"}} {
		rows = append(rows,
			causeRow{endpoint: e.endpoint, cause: secrets.ErrCallerMissing, env: main, caller: "ghost", request: get(e.path)},
			causeRow{endpoint: e.endpoint, cause: secrets.ErrReadDenied, env: main, caller: "denied", request: get(e.path)},
			causeRow{endpoint: e.endpoint, cause: secrets.ErrSecretMissing, env: main, caller: "dangling", request: get(e.path)},
			causeRow{endpoint: e.endpoint, cause: secrets.ErrValueNotText, env: main, caller: "binder", request: get(e.path)})
	}
	rows = append(rows,
		causeRow{endpoint: key, cause: local.ErrSecretKeyNotFound, env: main, caller: "writer", request: get("/secret/NONE")},
		causeRow{endpoint: named, cause: local.ErrSecretKeyNotFound, env: main, caller: "writer", request: get("/secret/s/lea/none")},
		causeRow{endpoint: named, cause: secrets.ErrValueNotText, env: main, caller: "binder", request: get("/secret/binary/B")},
		causeRow{endpoint: named, cause: secrets.ErrReadDenied, env: main, caller: "denied", request: get("/secret/s/K")},
		causeRow{endpoint: named, cause: kvstore.ErrKeyOverLimit, env: main, caller: "writer", request: get(long)},
		causeRow{endpoint: del, cause: kvstore.ErrKeyOverLimit, env: main, caller: "writer", request: causeRequest{method: http.MethodDelete, path: long}},
		causeRow{endpoint: list, cause: secrets.ErrNoBinding, env: main, caller: "writer", request: get("/secret?binding=binary")},
		causeRow{endpoint: list, cause: secrets.ErrStoreNotReady, env: keyless, caller: "writer", request: get("/secret?binding=s")},

		causeRow{endpoint: put, cause: local.ErrBodyTooLarge, env: main, caller: "writer", request: write("/secret/s/K", sized(secretBodyCap+1))},
		causeRow{endpoint: put, cause: local.ErrBodyUnreadable, env: main, caller: "writer", request: causeRequest{
			raw: "PUT /secret/s/K HTTP/1.1\r\nHost: local\r\nTransfer-Encoding: chunked\r\n\r\nzz\r\n"}},
		causeRow{endpoint: put, cause: local.ErrSecretBodyInvalid, env: main, caller: "writer", request: write("/secret/s/K", `{"value": 5}`)},
		causeRow{endpoint: put, cause: secrets.ErrValueNotText, env: main, caller: "writer", request: write("/secret/s/K", `{"value": "v\u0000"}`)},
		causeRow{endpoint: put, cause: kvstore.ErrKeyOverCap, env: main, caller: "writer", request: write("/secret/small/12345", value)},
		causeRow{endpoint: put, cause: kvstore.ErrValueOverCap, env: main, caller: "writer", request: write("/secret/small/K", sized(81))},
		causeRow{endpoint: put, cause: quota.ErrExceeded, env: main, caller: "writer", request: write("/secret/small/K", sized(80))},
		causeRow{endpoint: put, cause: quota.ErrUnreadable, env: main, caller: "writer", request: write("/secret/unmeasured/K", value)},
		causeRow{endpoint: put, cause: quota.ErrFloorReached, env: envs.floor, caller: "writer", request: write("/secret/s/K", value)})
	for _, e := range []struct {
		endpoint string
		method   string
	}{{named, http.MethodGet}, {put, http.MethodPut}, {del, http.MethodDelete}} {
		at := func(binding string) causeRequest {
			r := causeRequest{method: e.method, path: "/secret/" + binding + "/K"}
			if e.method == http.MethodPut {
				r.body = value
			}
			return r
		}
		rows = append(rows,
			causeRow{endpoint: e.endpoint, cause: secrets.ErrCallerMissing, env: main, caller: "ghost", request: at("s")},
			causeRow{endpoint: e.endpoint, cause: secrets.ErrNoBinding, env: main, caller: "writer", request: at("binary")},
			causeRow{endpoint: e.endpoint, cause: secrets.ErrSecretMissing, env: main, caller: "dangling", request: at("nope")},
			causeRow{endpoint: e.endpoint, cause: secrets.ErrStoreNotReady, env: keyless, caller: "writer", request: at("s")})
		if e.method != http.MethodGet {
			rows = append(rows,
				causeRow{endpoint: e.endpoint, cause: secrets.ErrConfigReadOnly, env: main, caller: "writer", request: at("c")},
				causeRow{endpoint: e.endpoint, cause: secrets.ErrWriteDenied, env: main, caller: "reader", request: at("s")})
		}
	}
	return rows
}
