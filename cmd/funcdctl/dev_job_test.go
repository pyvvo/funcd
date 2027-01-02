//go:build dev

package main

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/pyvvo/funcd/api/fault"
	v1 "github.com/pyvvo/funcd/api/types/v1alpha1"
	"github.com/pyvvo/funcd/internal/blob/s3gateway"
	"github.com/pyvvo/funcd/pkg/sdk"
)

// The Jobs of a folder (#1673): dev runs each from its build, as it runs a Function (ADR-0247 Decisions 5, 6 and 8).

// jobRunWithin bounds the wait for a run or for the revision of a saved build.
const jobRunWithin = 30 * time.Second

// bypass is the spec line of a Job whose runs wait for no approval.
const bypass = "  approval:\n    bypass: true\n"

// jobDoc is the Job document name on runtime, its spec lines (indented two spaces) appended.
func jobDoc(name, runtime, spec string) string {
	return strings.Replace(fnDoc(name, runtime, spec), "kind: Function", "kind: Job", 1)
}

// nodeJob is the files of a node Job name: its resource file (spec lines appended), its build and its permissive
// contract file.
func nodeJob(name, spec, build string) map[string]string {
	files := nodeFunction(name, "", build)
	files[name+".yaml"] = jobDoc(name, "nodejs22", spec)
	return files
}

// createRun creates a run of Job job with input.
func createRun(c *sdk.Client, job v1.ObjectName, input string) (*v1.JobRun, error) {
	obj, err := c.Create(context.Background(), &v1.JobRun{
		TypeMeta:   v1.TypeMeta{APIVersion: v1.KindJobRun.GVK().APIVersion(), Kind: v1.KindJobRun},
		ObjectMeta: v1.ObjectMeta{GenerateName: string(job) + "-", Namespace: devNamespace, ResourceGroup: devResourceGroup},
		Spec:       v1.JobRunSpec{Job: job, Input: json.RawMessage(input)},
	})
	if err != nil {
		return nil, err
	}
	return obj.(*v1.JobRun), nil
}

// waitRun waits until run name is as until wants and returns it.
func waitRun(t *testing.T, inst *devInstance, name v1.ObjectName, until func(*v1.JobRun) bool) *v1.JobRun {
	t.Helper()
	var run *v1.JobRun
	require.Eventually(t, func() bool {
		obj, err := inst.client.Get(context.Background(), v1.KindJobRun, devNamespace, name)
		if err != nil {
			return false
		}
		run = obj.(*v1.JobRun)
		return until(run)
	}, jobRunWithin, 20*time.Millisecond, "run %s", name)
	return run
}

// succeeds runs Job job with input to its end and returns the run, which must succeed.
func succeeds(t *testing.T, inst *devInstance, job v1.ObjectName, input string) *v1.JobRun {
	t.Helper()
	created, err := createRun(inst.client, job, input)
	require.NoError(t, err)
	run := waitRun(t, inst, created.Name, func(r *v1.JobRun) bool { return r.Status.Phase.Ended() })
	require.Equal(t, v1.JobRunSucceeded, run.Status.Phase, "%+v", run.Status.Conditions)
	return run
}

// waitJob waits until Job name is Ready on revision and returns it.
func waitJob(t *testing.T, inst *devInstance, name, revision v1.ObjectName) *v1.Job {
	t.Helper()
	var job *v1.Job
	require.Eventually(t, func() bool {
		obj, err := inst.client.Get(context.Background(), v1.KindJob, devNamespace, name)
		if err != nil {
			return false
		}
		job = obj.(*v1.Job)
		return job.Status.Phase == v1.PhaseReady && job.Status.CurrentRevision == revision
	}, jobRunWithin, 20*time.Millisecond, "Job %s is Ready on %s", name, revision)
	return job
}

// buildOf is the directory that holds the build job runs.
func buildOf(job *v1.Job) string { return filepath.Dir(strings.TrimPrefix(job.Spec.Image, "file://")) }

// goes waits until dir is gone.
func goes(t *testing.T, dir, what string) {
	t.Helper()
	require.Eventually(t, func() bool { _, err := os.Stat(dir); return os.IsNotExist(err) }, jobRunWithin, 50*time.Millisecond, what)
}

// A folder that holds only a Job starts, the Job's run answers from its build and its input is checked against its
// contract file; a saved build stamps a new revision, which the next run takes, and the old copy goes.
func TestIssue1673_DevRunsAJobFromItsBuild(t *testing.T) {
	requireNode(t)
	t.Parallel()
	files := nodeJob("report", bypass, "export function handle(ctx, event) { return { v: 1, n: event.data.n }; }\n")
	files["report.contract.yaml"] = "runtime: nodejs22\ninput:\n  type: object\n  properties:\n    n:\n      type: integer\n" +
		"  required:\n    - n\noutput:\n  type: object\n"
	dir := devProject(t, files)
	inst := runDev(t, dir)
	require.Equal(t, []string{"report"}, inst.jobs, "the banner names it")
	require.Equal(t, s3gateway.DeriveKeypair([]byte(devS3Master), v1.KindJob, devNamespace, "report").AccessKey, inst.s3AccessKey)
	_, err := inst.client.Get(context.Background(), v1.KindRolesAssignment, devNamespace, "dev-blob-job-writer-report")
	require.NoError(t, err, "the Job has the writer grant of a Function dev runs")
	job := waitJob(t, inst, "report", "report-v1")
	first := buildOf(job)
	run := succeeds(t, inst, "report", `{"n":4}`)
	require.JSONEq(t, `{"v":1,"n":4}`, string(run.Status.Result))
	require.NotEmpty(t, job.Spec.ImageDigest)
	require.Equal(t, job.Spec.ImageDigest, run.Status.ImageDigest, "the run records the build it ran")
	_, err = createRun(inst.client, "report", `{"n":"four"}`)
	require.Equal(t, fault.Invalid, fault.KindOf(err), "an input off the contract is refused: %v", err)

	replaceIn(t, filepath.Join(dir, "report.mjs"), "v: 1", "v: 2")
	waitJob(t, inst, "report", "report-v2")
	run = succeeds(t, inst, "report", `{"n":4}`)
	require.JSONEq(t, `{"v":2,"n":4}`, string(run.Status.Result))
	goes(t, first, "the old copy goes once no run needs it")
}

// A run that waits for its approval keeps the build that it previewed, and that build's contract, while others are saved,
// and then its copy goes.
func TestIssue1673_AnApprovedRunKeepsItsBuild(t *testing.T) {
	requireNode(t)
	t.Parallel()
	dir := devProject(t, nodeJob("report", "", "const v = 1;\nexport function preview() { return { v }; }\nexport function handle() { return { v }; }\n"))
	inst := runDev(t, dir)
	first := buildOf(waitJob(t, inst, "report", "report-v1"))
	created, err := createRun(inst.client, "report", `{}`)
	require.NoError(t, err)
	run := waitRun(t, inst, created.Name, func(r *v1.JobRun) bool { return r.Status.Phase == v1.JobRunAwaitingApproval })

	replaceIn(t, filepath.Join(dir, "report.mjs"), "v = 1", "v = 2")
	replaceIn(t, filepath.Join(dir, "report.contract.yaml"), "input:\n  type: object\n", "input:\n  type: object\n  required:\n    - month\n")
	waitJob(t, inst, "report", "report-v2")
	time.Sleep(3 * devReloadPoll)
	run.Spec.Approve = run.Status.Preview.Digest
	_, err = inst.client.Apply(context.Background(), run)
	require.NoError(t, err)
	run = waitRun(t, inst, created.Name, func(r *v1.JobRun) bool { return r.Status.Phase.Ended() })
	require.Equal(t, v1.JobRunSucceeded, run.Status.Phase, "%+v", run.Status.Conditions)
	require.Equal(t, v1.ObjectName("report-v1"), run.Status.JobRevision)
	require.JSONEq(t, `{"v":1}`, string(run.Status.Result))
	goes(t, first, "the copy goes once the run has ended")
}

// A Python Job runs beside Node Functions, and a save rolls its revision.
func TestIssue1673_APythonJobRunsBesideNodeFunctions(t *testing.T) {
	requireNode(t)
	requirePython(t)
	t.Parallel()
	dir := devProject(t, merge(nodeFunction("api", "", okBuild), map[string]string{
		"intake.yaml":          jobDoc("intake", "python314", bypass),
		"intake.contract.yaml": strings.Replace(permissiveContract, "nodejs22", "python314", 1),
		"intake.py":            pythonBuild(1),
	}))
	inst := runDev(t, dir)
	waitJob(t, inst, "intake", "intake-v1")
	require.JSONEq(t, `{"v":1}`, string(succeeds(t, inst, "intake", `{}`).Status.Result))
	writeProject(t, dir, map[string]string{"intake.py": pythonBuild(22)})
	waitJob(t, inst, "intake", "intake-v2")
	require.JSONEq(t, `{"v":22}`, string(succeeds(t, inst, "intake", `{}`).Status.Result))
}

// A Job whose interpreter is missing stops dev at its start, as a Function does, rather than fail each run.
func TestIssue1673_AMissingPythonStopsDev(t *testing.T) {
	requireNode(t)
	node, err := exec.LookPath("node")
	require.NoError(t, err)
	t.Setenv("FUNCD_NODE", node)
	t.Setenv("FUNCD_PYTHON", "")
	t.Setenv("PATH", t.TempDir())
	_, err = tryStartDev(t, devProject(t, merge(nodeFunction("api", "", okBuild), map[string]string{
		"intake.yaml":          jobDoc("intake", "python314", bypass),
		"intake.contract.yaml": strings.Replace(permissiveContract, "nodejs22", "python314", 1),
		"intake.py":            pythonBuild(1),
	})))
	require.ErrorContains(t, err, "no python interpreter found")
}

// Dev applies a Job after the Function it binds, whatever their files are named, and the run calls it.
func TestIssue1673_AJobCallsTheFunctionItBinds(t *testing.T) {
	requireNode(t)
	t.Parallel()
	inst := runDev(t, devProject(t, merge(
		nodeJob("a-job", bypass+"  bindings:\n    links:\n      - alias: greeter\n        target: greeter\n",
			"export async function handle(ctx) { return await ctx.invoke('greeter', { data: { name: 'ada' } }); }\n"),
		nodeFunction("greeter", "", "export function handle(ctx, event) { return { greeting: `Hello, ${event.data.name}!` }; }\n"),
	)))
	waitFunction(t, inst, "greeter")
	require.JSONEq(t, `{"greeting":"Hello, ada!"}`, string(succeeds(t, inst, "a-job", `{}`).Status.Result))
}

// startPersist boots funcdctl dev --persist over dir on root and returns the instance and its stop, run at the test's end too.
func startPersist(t *testing.T, dir, root string) (*devInstance, func()) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	inst, err := (&cli{out: io.Discard}).startDev(ctx, dir, devConfig{persist: true, persistTo: root})
	require.NoError(t, err)
	stop := sync.OnceFunc(func() {
		cancel()
		require.NoError(t, inst.stop())
	})
	t.Cleanup(stop)
	return inst, stop
}

// A Job keeps its build across a --persist restart. A build changed while dev was stopped stamps a new revision, and then
// the earlier session's copy goes; what dev did not write in that folder stays.
func TestIssue1673_PersistRestartRunsAJob(t *testing.T) {
	requireNode(t)
	t.Parallel()
	root := t.TempDir()
	dir := devProject(t, nodeJob("report", bypass, okBuild))
	for range 2 {
		inst, stop := startPersist(t, dir, root)
		waitJob(t, inst, "report", "report-v1")
		require.JSONEq(t, `{"ok":true}`, string(succeeds(t, inst, "report", `{}`).Status.Result))
		stop()
	}
	copies := filepath.Join(root, "bundles", "jobs")
	writeProject(t, copies, map[string]string{"mine/keep.txt": "the developer's own"})
	replaceIn(t, filepath.Join(dir, "report.mjs"), "ok: true", "ok: 2")
	inst, _ := startPersist(t, dir, root)
	current := buildOf(waitJob(t, inst, "report", "report-v2"))
	require.Eventually(t, func() bool {
		entries, err := os.ReadDir(copies)
		return err == nil && len(entries) == 2
	}, jobRunWithin, 50*time.Millisecond, "the earlier session's copy goes")
	require.DirExists(t, current)
	require.FileExists(t, filepath.Join(copies, "mine", "keep.txt"))
}

// A copy stays while it is a Job's current one, or while a stored Job names it whose Revision is not stamped yet.
func TestIssue1673_ACopyWaitsForItsRevision(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	at := func(digit string) string {
		return filepath.Join(root, jobCopies, copyName("report", "sha256:"+strings.Repeat(digit, 64)))
	}
	current, old, stored := at("a"), at("b"), at("c")
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		body := `[]`
		if strings.HasSuffix(r.URL.Path, "/jobs") {
			body = `[{"apiVersion":"funcd.io/v1alpha1","kind":"Job","metadata":{"name":"report","namespace":"default"},"spec":{"image":"file://` + stored + `/report.mjs"}}]`
		}
		_, _ = io.WriteString(w, body)
	}))
	t.Cleanup(srv.Close)
	noRevision, err := sdk.New(srv.URL)
	require.NoError(t, err)
	for _, dir := range []string{current, old, stored} {
		writeProject(t, dir, map[string]string{"report.mjs": okBuild})
	}
	s := &devSession{copyRoot: root, sweepJobs: true, jobDirs: map[v1.ObjectName]string{"report": current}}
	s.collectOldJobs(context.Background(), noRevision)
	require.DirExists(t, current)
	require.DirExists(t, stored)
	require.NoDirExists(t, old)
}

// A --persist restart deletes a Job whose files went while dev was stopped, and so the Function it linked to.
func TestIssue1673_PersistRestartPrunesAJob(t *testing.T) {
	requireNode(t)
	t.Parallel()
	root := t.TempDir()
	dir := devProject(t, merge(nodeFunction("api", "", okBuild), nodeFunction("greeter", "", okBuild),
		nodeJob("a-job", bypass+"  bindings:\n    links:\n      - alias: greeter\n        target: greeter\n", okBuild)))
	inst, stop := startPersist(t, dir, root)
	waitJob(t, inst, "a-job", "a-job-v1")
	stop()
	for _, name := range []string{"greeter", "a-job"} {
		for _, ext := range []string{".yaml", ".mjs", ".contract.yaml"} {
			require.NoError(t, os.Remove(filepath.Join(dir, name+ext)))
		}
	}
	inst, _ = startPersist(t, dir, root)
	for kind, name := range map[v1.Kind]v1.ObjectName{v1.KindJob: "a-job", v1.KindFunction: "greeter", v1.KindRolesAssignment: "dev-blob-job-writer-a-job"} {
		require.Eventually(t, func() bool {
			_, err := inst.client.Get(context.Background(), kind, devNamespace, name)
			return fault.KindOf(err) == fault.NotFound
		}, jobRunWithin, 50*time.Millisecond, "the start deletes %s %s", kind, name)
	}
	require.Eventually(t, func() bool {
		entries, err := os.ReadDir(filepath.Join(root, "bundles", "jobs"))
		return err == nil && len(entries) == 0
	}, jobRunWithin, 50*time.Millisecond, "its copy goes with its Revisions")
}

// runDoc is the JobRun document name of Job job.
func runDoc(name, job string) string {
	return "apiVersion: funcd.io/v1alpha1\nkind: JobRun\nmetadata:\n  name: " + name + "\nspec:\n  job: " + job + "\n  input:\n    note: a < b & c\n"
}

// A JobRun of the folder starts with dev. What a person decided on it since, an approval or a cancel, stays through a save
// and through a --persist restart, which neither fails on it nor runs it again. A restart deletes one whose file went.
func TestIssue1673_AFoldersRunKeepsItsDecision(t *testing.T) {
	requireNode(t)
	t.Parallel()
	ctx, root := context.Background(), t.TempDir()
	dir := devProject(t, merge(nodeJob("report", "  concurrency: 2\n", "const v = 1;\nexport function preview() { return { v }; }\nexport function handle() { return { v }; }\n"),
		map[string]string{"a-run.yaml": runDoc("approved", "report"), "b-run.yaml": runDoc("cancelled", "report")}))
	inst, stop := startPersist(t, dir, root)
	waits := func(r *v1.JobRun) bool { return r.Status.Phase == v1.JobRunAwaitingApproval }
	ended := func(r *v1.JobRun) bool { return r.Status.Phase.Ended() }
	run := waitRun(t, inst, "approved", waits)
	run.Spec.Approve = run.Status.Preview.Digest
	_, err := inst.client.Apply(ctx, run)
	require.NoError(t, err)
	run = waitRun(t, inst, "cancelled", waits)
	run.Spec.Cancel = true
	_, err = inst.client.Apply(ctx, run)
	require.NoError(t, err)
	approved := waitRun(t, inst, "approved", ended)
	require.Equal(t, v1.JobRunSucceeded, approved.Status.Phase, "%+v", approved.Status.Conditions)
	waitRun(t, inst, "cancelled", ended)

	replaceIn(t, filepath.Join(dir, "report.mjs"), "v = 1", "v = 2")
	waitJob(t, inst, "report", "report-v2")
	require.Equal(t, v1.JobRunCancelled, waitRun(t, inst, "cancelled", ended).Status.Phase)
	replaceIn(t, filepath.Join(dir, "b-run.yaml"), "  name: cancelled\n", "  name: cancelled\n  tags:\n    why: too-slow\n")
	waitRun(t, inst, "cancelled", func(r *v1.JobRun) bool { return r.Tags["why"] == "too-slow" })
	stop()
	require.NoError(t, os.Remove(filepath.Join(dir, "b-run.yaml")))
	inst, _ = startPersist(t, dir, root)
	waitJob(t, inst, "report", "report-v2")
	after := waitRun(t, inst, "approved", ended)
	require.Equal(t, approved.Status, after.Status, "the run ran once")
	require.Equal(t, approved.ResourceVersion, after.ResourceVersion, "neither the save nor the restart wrote it")
	_, err = inst.client.Get(ctx, v1.KindJobRun, devNamespace, "cancelled")
	require.Equal(t, fault.NotFound, fault.KindOf(err))
}

// A JobRun added in the save that changes its Job's build takes the new build.
func TestIssue1673_ARunAddedWithASaveTakesItsBuild(t *testing.T) {
	requireNode(t)
	t.Parallel()
	dir := devProject(t, nodeJob("report", bypass, "export function handle() { return { v: 1 }; }\n"))
	inst := runDev(t, dir)
	waitJob(t, inst, "report", "report-v1")
	writeProject(t, dir, map[string]string{"report.mjs": "export function handle() { return { v: 2 }; }\n", "a-run.yaml": runDoc("first", "report")})
	run := waitRun(t, inst, "first", func(r *v1.JobRun) bool { return r.Status.Phase.Ended() })
	require.JSONEq(t, `{"v":2}`, string(run.Status.Result), "%+v", run.Status.Conditions)
}

// A Secret that a Job declares and no document defines takes its value as a Function's does, and a missing one stops dev,
// naming the Job.
func TestIssue1673_AJobsDeclaredSecretComesFromTheEnvironment(t *testing.T) {
	t.Parallel()
	folder, err := loadDevFolder("test", devProject(t, nodeJob("report", bypass+"  secrets:\n    - name: report-keys\n      keys:\n"+
		"        - REPORT_KEY_1673\n", okBuild)))
	require.NoError(t, err)
	objs, err := folder.declaredSecrets("test", devSecretSources{env: map[string]string{"REPORT_KEY_1673": "k"}})
	require.NoError(t, err)
	require.Len(t, objs, 1)
	require.Equal(t, map[string][]byte{"REPORT_KEY_1673": []byte("k")}, objs[0].(*v1.Secret).Spec.Data)
	_, err = folder.declaredSecrets("test", devSecretSources{})
	require.ErrorContains(t, err, "Job report of ")
	require.ErrorContains(t, err, "REPORT_KEY_1673")
}

// A Job with no build, or whose contract file names another runtime or the http protocol, stops dev as a Function does.
func TestIssue1673_JobBuildChecks(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		files map[string]string
		want  []string
	}{
		"no-build": {files: map[string]string{"report.yaml": jobDoc("report", "nodejs22", ""), "report.contract.yaml": permissiveContract},
			want: []string{`Job "report"`, "report.mjs", filepath.Join("dist", "report.mjs")}},
		"runtime-mismatch": {files: merge(nodeJob("report", "", okBuild), map[string]string{
			"report.contract.yaml": strings.Replace(permissiveContract, "nodejs22", "python314", 1)}),
			want: []string{"report.yaml", "report.contract.yaml", "disagree"}},
		"http": {files: merge(nodeJob("report", "", okBuild), map[string]string{"report.contract.yaml": "runtime: nodejs22\nprotocol: http\n"}),
			want: []string{"report.yaml", "report.contract.yaml", "disagree"}},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			_, err := loadDevFolder("test", devProject(t, tc.files))
			require.Error(t, err)
			for _, w := range tc.want {
				require.ErrorContains(t, err, w)
			}
		})
	}
}

// A Job on an Addon's runtime with no build keeps its image, which dev pulls by its digest as a server does, and a folder
// with such a Job alone is not refused. A Function's build of its name changes nothing for it. With a build of its own, it
// runs from it, and two builds stop dev. A Node Job needs its build, whatever digest it names.
func TestIssue1673_AJobOnAnAddonsRuntimeNeedsNoBuild(t *testing.T) {
	t.Parallel()
	digest := "  imageDigest: sha256:" + strings.Repeat("a", 64) + "\n"
	stack := map[string]string{"stack-job.yaml": jobDoc("stack", "opentofu1", digest)}
	for name, files := range map[string]map[string]string{"alone": stack, "beside a Function of its name": merge(stack, nodeFunction("stack", "", okBuild))} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			folder, err := loadDevFolder("test", devProject(t, files))
			require.NoError(t, err)
			require.Empty(t, folder.jobs)
			require.Equal(t, []string{"stack"}, folder.jobNames())
			job := folder.resources[slices.IndexFunc(folder.resources, func(d devDoc) bool { return d.obj.GroupVersionKind().Kind == v1.KindJob })]
			require.Equal(t, "registry:stack", job.obj.(*v1.Job).Spec.Image)
		})
	}

	built := merge(stack, map[string]string{"stack.mjs": okBuild, "stack.contract.yaml": strings.Replace(permissiveContract, "nodejs22", "opentofu1", 1)})
	folder, err := loadDevFolder("test", devProject(t, built))
	require.NoError(t, err)
	require.Len(t, folder.jobs, 1)
	_, err = loadDevFolder("test", devProject(t, merge(built, map[string]string{"dist/stack.mjs": okBuild})))
	require.ErrorContains(t, err, "two builds")
	_, err = loadDevFolder("test", devProject(t, map[string]string{"report.yaml": jobDoc("report", "nodejs22", digest)}))
	require.ErrorContains(t, err, `no build of "report"`)
}

// A reload that finds a Job's build gone fails and keeps the last copy, though the Job's runtime needs none; a build that a
// Job of the start gets later is delivered, and a Job added later waits for a restart.
func TestIssue1673_ABuildThatGoesAndComes(t *testing.T) {
	t.Parallel()
	dir := devProject(t, map[string]string{"stack.yaml": jobDoc("stack", "deno2", "")})
	s := &devSession{images: &devImages{}, copyRoot: t.TempDir()}
	image := func() (string, error) {
		folder, err := loadDevFolder("test", dir)
		require.NoError(t, err)
		objs, err := s.prepare("test", &devInstance{}, folder, nil, slog.New(slog.DiscardHandler))
		if err != nil {
			return "", err
		}
		for _, o := range objs {
			if job, ok := o.(*v1.Job); ok && job.Name == "stack" {
				return job.Spec.Image, nil
			}
		}
		return "left out", nil
	}
	got, err := image()
	require.NoError(t, err)
	require.Equal(t, "registry:stack", got, "no build yet")

	build := map[string]string{"stack.mjs": okBuild, "stack.contract.yaml": strings.Replace(permissiveContract, "nodejs22", "deno2", 1)}
	writeProject(t, dir, build)
	got, err = image()
	require.NoError(t, err)
	require.Equal(t, filepath.Join(s.jobDirs["stack"], "stack.mjs"), strings.TrimPrefix(got, "file://"), "the build that came is delivered")

	require.NoError(t, os.Remove(filepath.Join(dir, "stack.mjs")))
	_, err = image()
	require.ErrorContains(t, err, `the build of Job "stack" is gone`)
	writeProject(t, dir, build)
	got, err = image()
	require.NoError(t, err)
	require.Contains(t, got, "file://")

	delete(s.bootJobs, "stack")
	got, err = image()
	require.NoError(t, err)
	require.Equal(t, "left out", got)
}

// A Job's SQL database and Lake bindings start dev's engines as a Function's do.
func TestIssue1673_AJobsBindingsStartTheEngines(t *testing.T) {
	t.Parallel()
	folder, err := loadDevFolder("test", devProject(t, nodeJob("report", "  bindings:\n    sql:\n      - database: notes\n    lake:\n"+
		"      - alias: warehouse\n        lake: analytics\n", okBuild)))
	require.NoError(t, err)
	require.True(t, folder.bindsSQL())
	require.True(t, folder.bindsLake())
}

// A folder with a Job alone prints the Job's own S3 keypair, and the banner names the Job and how to run it.
func TestIssue1673_AFolderWithAJobAlonePrintsItsKeypair(t *testing.T) {
	t.Parallel()
	dir := devProject(t, nodeJob("report", bypass, okBuild))
	var env, banner bytes.Buffer
	require.NoError(t, (&cli{out: &env}).printDevEnv(dir, devConfig{}))
	require.Contains(t, env.String(), "export AWS_ACCESS_KEY_ID="+
		s3gateway.DeriveKeypair([]byte(devS3Master), v1.KindJob, devNamespace, "report").AccessKey)
	require.NoError(t, (&cli{out: &banner}).printBanner(&devInstance{jobs: []string{"report"}}))
	require.Contains(t, banner.String(), "funcdctl job run report")
	require.NotContains(t, banner.String(), "FUNCTIONS")
}

// A Job added after dev started is left out with one warning, and the folder does not reload at every poll.
func TestIssue1673_AJobAddedAfterStartNeedsARestart(t *testing.T) {
	requireNode(t)
	t.Parallel()
	dir := devProject(t, nodeFunction("api", "", okBuild))
	var logs lockedBuffer
	inst, err := tryStartDevTo(t, dir, &logs)
	require.NoError(t, err)
	writeProject(t, dir, nodeJob("report", bypass, okBuild))
	const warning = "restart funcdctl dev to run a Job added after it started"
	require.Eventually(t, func() bool { return strings.Contains(logs.String(), warning) }, jobRunWithin, 50*time.Millisecond)
	time.Sleep(4 * devReloadPoll)
	require.Equal(t, 1, strings.Count(logs.String(), warning), "the folder reloads once; dev printed:\n%s", &logs)
	_, err = inst.client.Get(context.Background(), v1.KindJob, devNamespace, "report")
	require.Equal(t, fault.NotFound, fault.KindOf(err))
}
