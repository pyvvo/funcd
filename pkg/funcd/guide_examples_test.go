//go:build !e2e

// These tests start one platform per guide manifest. The e2e build leaves them out, so that they do not compete with
// its timing-sensitive scenarios; `go test ./...` runs them.

package funcd_test

import (
	"context"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/pyvvo/funcd/api/fault"
	v1 "github.com/pyvvo/funcd/api/types/v1alpha1"
	"github.com/pyvvo/funcd/internal/testkit/langmod"
	"github.com/pyvvo/funcd/pkg/funcd"
	"github.com/pyvvo/funcd/pkg/sdk"
)

// The guide's examples are files that tests run (ADR-0325): every manifest a page shows applies to a fresh platform,
// and every ::include of a page names a file, and a region, that exist.

// scenario: examples-apply
// Not parallel: each manifest starts a platform, and the package's timing-sensitive tests must not run beside them.
func TestScenarioGuideExamplesApply(t *testing.T) {
	files := guideManifests(t)
	examples, err := filepath.Glob(filepath.Join("..", "..", "api", "types", "v1alpha1", "examples", "*", "*.yaml"))
	require.NoError(t, err)
	require.NotEmpty(t, examples, "the guide has no example manifest")
	for _, file := range examples {
		require.Contains(t, files, file, "every example file is applied")
	}
	for _, inc := range guideIncludes(t, filepath.Join("docs", "guide")) {
		if file, pinned := inc.target(t); pinned && laneManifest(file) {
			require.Contains(t, files, file, "every lane manifest that a page includes is applied")
		}
	}
	// One platform at a time: dozens of fresh platforms at once churn the ephemeral ports that other tests of the
	// package re-bind, such as TestShutdownReleasesTheLoopbackFeedPort.
	for _, file := range files {
		t.Run(filepath.Base(file), func(t *testing.T) {
			require.NoError(t, applyOnFreshPlatform(t, file))
		})
	}
}

// scenario: example-manifest-refused
func TestScenarioExampleManifestRefused(t *testing.T) {
	t.Parallel()
	file := filepath.Join("testdata", "guide-undeclared-binding.yaml")
	err := applyOnFreshPlatform(t, file)
	require.ErrorContains(t, err, file)
	require.ErrorContains(t, err, "binding-declared")
}

// scenario: include-resolves
func TestScenarioGuideIncludesResolve(t *testing.T) {
	t.Parallel()
	require.Empty(t, includeProblems(t, filepath.Join("docs", "guide")))
	problems := includeProblems(t, filepath.Join("pkg", "funcd", "testdata", "guide-broken"))
	require.Len(t, problems, 4, "%v", problems)
	require.Contains(t, problems[0], "no-such-file.yaml")
	require.Contains(t, problems[1], "kvstore.yaml#no-such-region")
	require.Contains(t, problems[2], "attributes")
	require.Contains(t, problems[3], "the docs site does not copy")
	for _, problem := range problems {
		require.Contains(t, problem, filepath.Join("guide-broken", "page.md"), "a problem names its page")
	}
}

// guideInclude is one ::include line of a guide page: the page's path, the file and region the line names, and the
// attributes it carries, which this check does not read.
type guideInclude struct{ page, path, region, attributes string }

func guideIncludes(t *testing.T, pages string) []guideInclude {
	t.Helper()
	line := regexp.MustCompile(`(?m)^\s*::include\[([^\]]+)\](\{[^}]*\})?\s*$`)
	var found []guideInclude
	err := filepath.WalkDir(filepath.Join("..", "..", pages), func(path string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() || (filepath.Ext(path) != ".md" && filepath.Ext(path) != ".mdx") {
			return err
		}
		data, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		for _, m := range line.FindAllStringSubmatch(string(data), -1) {
			file, region, _ := strings.Cut(m[1], "#")
			found = append(found, guideInclude{page: path, path: file, region: region, attributes: m[2]})
		}
		return nil
	})
	require.NoError(t, err)
	return found
}

// target returns the file an include names, relative to its page. A path under _repos/<repo>/ at funcd's root names
// a file of the repo that go.mod pins, read from the module cache; pinned reports that case.
func (inc guideInclude) target(t *testing.T) (file string, pinned bool) {
	t.Helper()
	file = filepath.Join(filepath.Dir(inc.page), inc.path)
	rel, err := filepath.Rel(filepath.Join("..", "..", "_repos"), file)
	require.NoError(t, err)
	if strings.HasPrefix(rel, "..") {
		return file, false
	}
	repo, path, _ := strings.Cut(filepath.ToSlash(rel), "/")
	return filepath.Join(langmod.Dir(t, "github.com/pyvvo/"+repo), filepath.FromSlash(path)), true
}

func includeProblems(t *testing.T, pages string) []string {
	t.Helper()
	var problems []string
	for _, inc := range guideIncludes(t, pages) {
		name := inc.path
		if inc.region != "" {
			name += "#" + inc.region
		}
		file, pinned := inc.target(t)
		data, err := os.ReadFile(file)
		switch {
		case inc.attributes != "":
			problems = append(problems, inc.page+": "+name+": an include with attributes is not checked; write it without")
		case err != nil:
			problems = append(problems, inc.page+": "+name+": "+err.Error())
		case inc.region != "" && !marksRegion(string(data), inc.region):
			problems = append(problems, inc.page+": "+name+": the file marks no such region")
		case !pinned && !inExamples(t, file):
			problems = append(problems, inc.page+": "+name+": the docs site does not copy this file; include an example manifest or a file of a pinned repo")
		}
	}
	return problems
}

// inExamples reports whether file is under api/types/v1alpha1/examples, the only files of funcd that the docs site
// copies for its pages to include (ADR-0325 Decisions 1 and 5).
func inExamples(t *testing.T, file string) bool {
	t.Helper()
	rel, err := filepath.Rel(filepath.Join("..", "..", "api", "types", "v1alpha1", "examples"), file)
	require.NoError(t, err)
	return !strings.HasPrefix(rel, "..")
}

// marksRegion reports whether content opens and closes region with the markers that fumadocs reads in // and #
// comments (ADR-0325 Decision 3).
func marksRegion(content, region string) bool {
	start := regexp.MustCompile(`^\s*(?://|#)\s*#?region\b\s*(.*?)\s*$`)
	end := regexp.MustCompile(`^\s*(?://|#)\s*#?endregion\b\s*(.*?)\s*$`)
	open := false
	for _, line := range strings.Split(content, "\n") {
		if m := start.FindStringSubmatch(line); m != nil && m[1] == region {
			open = true
		} else if m := end.FindStringSubmatch(line); open && m != nil && (m[1] == region || m[1] == "") {
			return true
		}
	}
	return false
}

// guideManifests lists the files under api/types/v1alpha1/examples and the YAML files that the guide's pages include
// from a pinned repo, except the files of an App template.
func guideManifests(t *testing.T) []string {
	t.Helper()
	var files []string
	err := filepath.WalkDir(filepath.Join("..", "..", "api", "types", "v1alpha1", "examples"),
		func(path string, d fs.DirEntry, err error) error {
			if err == nil && !d.IsDir() && filepath.Ext(path) == ".yaml" {
				files = append(files, path)
			}
			return err
		})
	require.NoError(t, err)
	for _, inc := range guideIncludes(t, filepath.Join("docs", "guide")) {
		if file, pinned := inc.target(t); pinned && laneManifest(file) {
			files = append(files, file)
		}
	}
	slices.Sort(files)
	return slices.Compact(files)
}

// laneManifest reports whether file, a YAML file of a pinned module that a page includes, is a manifest that funcdctl
// apply sends: not an artifact's contract file, <name>.contract.yaml (ADR-0247), and not a file of an App template.
func laneManifest(file string) bool {
	return filepath.Ext(file) == ".yaml" && !strings.HasSuffix(filepath.Base(file), ".contract.yaml") && !inAppTemplate(file)
}

// inAppTemplate reports whether file is a file of an App template: its app.yaml, beside a resources/ folder, or one of
// its resources, which sit in resources/ beside app.yaml. Neither is a manifest that funcdctl apply sends: the App
// renders them, so the template's own tests run them, as internal/testkit/langmod's TestExampleResourcesDecode leaves
// it to them.
func inAppTemplate(file string) bool {
	dir := filepath.Dir(file)
	if filepath.Base(file) == "app.yaml" {
		fi, err := os.Stat(filepath.Join(dir, "resources"))
		return err == nil && fi.IsDir()
	}
	if filepath.Base(dir) != "resources" {
		return false
	}
	fi, err := os.Stat(filepath.Join(filepath.Dir(dir), "app.yaml"))
	return err == nil && fi.Mode().IsRegular()
}

// An artifact's contract file, which a page may include beside its handler, is no manifest that the guide applies, and
// the Job's resource file beside it is one.
func TestContractIsNoGuideManifest(t *testing.T) {
	t.Parallel()
	ts := langmod.Dir(t, langmod.TypeScript)
	require.False(t, laneManifest(filepath.Join(ts, "examples", "log-burst", "log-burst.contract.yaml")))
	require.True(t, laneManifest(filepath.Join(ts, "examples", "log-burst", "burst.yaml")))
}

// An App template's app.yaml and its resources are left out of the manifests that the guide applies, and a lane
// manifest is not.
func TestAppTemplateResourceIsNoGuideManifest(t *testing.T) {
	t.Parallel()
	fns := langmod.Dir(t, langmod.Functions)
	require.True(t, inAppTemplate(filepath.Join(fns, "apps", "volumes", "app", "app.yaml")))
	require.True(t, inAppTemplate(filepath.Join(fns, "apps", "site-config", "app", "resources", "site.yaml")))
	require.False(t, inAppTemplate(filepath.Join(fns, "apps", "site-config", "sites", "preview.yaml")))
}

// The credentials an example applies with: a developer of the namespace default, as funcdctl dev's token is, and an
// admin, the only role that may apply what needsAdmin reports.
const (
	guideDeveloperToken = "guide-developer-token"
	guideAdminToken     = "guide-admin-token"
)

// needsAdmin reports whether only an admin may apply d: a cluster-scoped kind, such as a Namespace, or an in-place
// Restore, which needs the permission to update its Namespace.
func needsAdmin(d sdk.ManifestDocument) bool {
	if r, ok := d.Object.(*v1.Restore); ok {
		return slices.ContainsFunc(r.Spec.Members, func(m v1.RestoreMember) bool { return m.InPlace })
	}
	return !d.Object.GroupVersionKind().Kind.Namespaced()
}

// unreadImages reads no image of an add-on's kind.
type unreadImages struct{}

func (unreadImages) Read(_ context.Context, image string) (v1.RuntimeName, v1.WorkflowContract, error) {
	return "", v1.WorkflowContract{}, fault.Unavailablef("test", "%s is an example's", image)
}

// applyOnFreshPlatform applies file's documents in order, as funcdctl apply sends them, to a platform assembled over
// memory, whose write path runs the daemon's validation and admissions. InMemory sets no runtime shim, so the platform
// fetches no image and runs no function code. A file that only an admin may apply applies with the admin credential, and
// any other file with the developer's.
func applyOnFreshPlatform(t *testing.T, file string) error {
	t.Helper()
	data, err := os.ReadFile(file)
	require.NoError(t, err)
	docs, err := sdk.DecodeManifestDocuments(data)
	require.NoError(t, err, file)
	token := guideDeveloperToken
	if slices.ContainsFunc(docs, needsAdmin) {
		token = guideAdminToken
	}
	// An Addon's image comes from a registry that addons.registries lists (the add-ons examples), which no write reads.
	p, err := funcd.New(funcd.InMemory(), funcd.WithCredentials(
		funcd.Credential{Token: guideDeveloperToken, Role: "developer", Namespaces: []string{"default"}},
		funcd.Credential{Token: guideAdminToken, Role: "admin"},
	), funcd.WithAddonRegistries("ghcr.io"), funcd.WithAddonImages(unreadImages{}))
	require.NoError(t, err)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- p.Run(ctx) }()
	t.Cleanup(func() {
		cancel()
		select {
		case <-done:
		case <-time.After(10 * time.Second):
			t.Error("Run did not return")
		}
	})
	client, err := sdk.New("http://"+p.Addr(), sdk.WithToken(token))
	require.NoError(t, err)
	for _, doc := range docs {
		if _, err := client.Apply(ctx, doc.Object); err != nil {
			return fault.Wrapf(err, fault.KindOf(err), "guide example", "%s: document %d (%s %q)",
				file, doc.Number, doc.Object.GroupVersionKind().Kind, doc.Object.GetName())
		}
	}
	return nil
}
