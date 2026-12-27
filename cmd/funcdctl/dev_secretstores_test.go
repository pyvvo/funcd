//go:build dev

package main

import (
	"bytes"
	"encoding/json"
	"io"
	"io/fs"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/pyvvo/funcd/api/fault"
	v1 "github.com/pyvvo/funcd/api/types/v1alpha1"
)

// ADR-0379 Decision 13: dev writes the key of its Stores' values once, 32 bytes at mode 0600, and finds it again; a file
// of another length is refused, naming what to do.
func TestDevSecretsKeyIsWrittenOnce(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	first, err := devSecretsKey(dir)
	require.NoError(t, err)
	require.Len(t, first, 32)
	info, err := os.Stat(filepath.Join(dir, "secrets.key"))
	require.NoError(t, err)
	require.Equal(t, os.FileMode(0o600), info.Mode().Perm())
	again, err := devSecretsKey(dir)
	require.NoError(t, err)
	require.Equal(t, first, again)
	other, err := devSecretsKey(t.TempDir())
	require.NoError(t, err)
	require.NotEqual(t, first, other)

	require.NoError(t, os.WriteFile(filepath.Join(dir, "secrets.key"), []byte("short"), 0o600))
	_, err = devSecretsKey(dir)
	require.Equal(t, fault.Invalid, fault.KindOf(err), "%v", err)
	require.ErrorContains(t, err, "delete the persist directory")
}

// The persist root gets its key with the durable KV, and no key without --persist.
func TestPersistDriversGiveStoresAKey(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	plan, err := resolvePersistPlan(devConfig{persist: true, persistTo: root})
	require.NoError(t, err)
	_, kv, _, closeAll, err := buildPersistDrivers("t", plan)
	require.NoError(t, err)
	require.NotNil(t, kv)
	closeAll()
	require.FileExists(t, filepath.Join(root, "secrets.key"))
	opts, _, _, _, err := buildPersistDrivers("t", persistPlan{})
	require.NoError(t, err)
	require.Empty(t, opts)
}

// Dev gives a Store that a Function defines no value from the environment, nor a second Secret of its name to the
// Function that only declares it, whichever comes first in the folder (ADR-0379 Decision 13).
func TestDevLeavesDefinedStoresToTheirDefiner(t *testing.T) {
	t.Parallel()
	for _, definer := range []string{"connect", "sync"} {
		files := map[string]string{devConfigFile: "dev: {}\n"}
		for _, name := range []string{"connect", "sync"} {
			typ := ""
			if name == definer {
				typ = "      type: Store\n"
			}
			files = merge(files, nodeFunction(name, "  secrets:\n    - name: connections\n"+typ+"  bindings:\n    secret:\n      - connections\n",
				"export async function handle() { return {}; }\n"))
		}
		dir := devProject(t, files)
		folder, err := loadDevFolder("test", dir)
		require.NoError(t, err)
		objs, err := folder.declaredSecrets("test", devSecretSources{})
		require.NoError(t, err)
		require.Empty(t, objs, "defined by %s", definer)
	}

	app := &v1.App{Spec: v1.AppSpec{Secrets: []v1.SecretDeclaration{{Name: "connections", Type: v1.SecretTypeStore}, {Name: "outputs"}}}}
	app.Name, app.Namespace = "hub", "default"
	objs, err := devAppSecrets("test", app, devSecretSources{})
	require.NoError(t, err)
	require.Len(t, objs, 1)
	require.Equal(t, v1.ObjectName("outputs"), objs[0].GetName(), "a declared Secret with no key is made, empty")
	require.Equal(t, []v1.ObjectRef{{Kind: v1.KindSecret, Namespace: "default", Name: "connections"}}, ownStores(app))
}

// hubTemplate is App hub's template: the Store connections, owned by its Function connect, which puts, reads and lists
// one entry. The entry's value is joined at run time, so no file of the App holds it.
func hubTemplate(t *testing.T) string {
	t.Helper()
	return devProject(t, map[string]string{
		"app/app.yaml": "name: hub\nversion: 1.0.0\nregistry: registry.example\nimages:\n  connect: hub-connect:1.0.0\n",
		"app/resources/hub.yaml": "secrets:\n  - name: connections\n    type: Store\n    owner:\n      kind: Function\n      name: connect\n" +
			"functions:\n  - name: connect\n    runtime: nodejs22\n    handler: handle\n    image: ${{ images.connect }}\n" +
			"    bindings:\n      secret:\n        - connections\n",
		"build/connect.mjs": `const key = 'lea/drive/s42';
export async function handle(ctx, event) {
  if (event.data?.put) await ctx.secret.put('connections', key, ['kept', 'by', 'dev'].join('-'));
  return { build: 1, kept: (await ctx.secret.get('connections', key)) === ['kept', 'by', 'dev'].join('-'),
    keys: await ctx.secret.list('connections', 'lea/') };
}
`,
		"build/connect.contract.yaml": "runtime: nodejs22\ninput: {}\noutput: {}\n",
	})
}

type hubAnswer struct {
	Build int      `json:"build"`
	Kept  bool     `json:"kept"`
	Keys  []string `json:"keys"`
}

// connect calls App hub's Function with body, the zero answer when it does not answer 200.
func (r *appRun) connect(t *testing.T, body string) hubAnswer {
	t.Helper()
	resp, err := http.Post(r.inst.gatewayURL+"/function/connect", "application/json", strings.NewReader(body))
	if err != nil {
		return hubAnswer{}
	}
	defer func() { _ = resp.Body.Close() }()
	raw, _ := io.ReadAll(resp.Body)
	var out hubAnswer
	if resp.StatusCode != http.StatusOK || json.Unmarshal(raw, &out) != nil {
		return hubAnswer{}
	}
	return out
}

// scenario: dev-keeps-entries — an entry that App hub's Function puts under dev --persist outlasts a reload that
// rebuilds the Function and a restart of dev, and no file that dev keeps holds its value.
func TestScenarioDevKeepsEntries(t *testing.T) {
	requireNode(t)
	t.Parallel()
	root, state := hubTemplate(t), t.TempDir()
	cfg := func() devConfig { return devConfig{builds: []string{"build"}, persist: true, persistTo: state} }
	kept := []string{"lea/drive/s42"}
	r := startApp(t, root, cfg())
	r.eventually(t, func() bool { return r.connect(t, `{}`).Build == 1 }, "connect answers")
	require.Equal(t, hubAnswer{Build: 1, Keys: []string{}}, r.connect(t, `{}`), "a new Store is empty")
	require.Equal(t, hubAnswer{Build: 1, Kept: true, Keys: kept}, r.connect(t, `{"put":true}`))

	replaceIn(t, filepath.Join(root, "build", "connect.mjs"), "build: 1", "build: 2")
	r.eventually(t, func() bool { return r.connect(t, `{}`).Build == 2 }, "dev rebuilds connect")
	require.Equal(t, hubAnswer{Build: 2, Kept: true, Keys: kept}, r.connect(t, `{}`), "after a reload")
	r.stop()

	require.NoError(t, filepath.WalkDir(state, func(path string, d fs.DirEntry, err error) error {
		if err != nil || !d.Type().IsRegular() {
			return err
		}
		data, err := os.ReadFile(path)
		require.False(t, bytes.Contains(data, []byte("kept-by-dev")), "%s holds the value", path)
		return err
	}))

	r = startApp(t, root, cfg())
	r.eventually(t, func() bool { return r.connect(t, `{}`).Build == 2 }, "connect answers after the restart")
	require.Equal(t, hubAnswer{Build: 2, Kept: true, Keys: kept}, r.connect(t, `{}`), "after a restart")
}
