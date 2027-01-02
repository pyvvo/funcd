//go:build dev

package main

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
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

// A run that waits for its approval keeps the build it previewed while a new one is saved, and then its copy goes.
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

// A Job keeps its build and its runs across a --persist restart.
func TestIssue1673_PersistRestartRunsAJob(t *testing.T) {
	requireNode(t)
	t.Parallel()
	root := t.TempDir()
	dir := devProject(t, nodeJob("report", bypass, okBuild))
	for range 2 {
		ctx, cancel := context.WithCancel(context.Background())
		inst, err := (&cli{out: &lockedBuffer{}}).startDev(ctx, dir, devConfig{persist: true, persistTo: root})
		require.NoError(t, err)
		waitJob(t, inst, "report", "report-v1")
		require.JSONEq(t, `{"ok":true}`, string(succeeds(t, inst, "report", `{}`).Status.Result))
		cancel()
		require.NoError(t, inst.stop())
	}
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
// with such a Job alone starts; with a build it runs from it, and two builds still stop dev.
func TestIssue1673_AJobOnAnAddonsRuntimeNeedsNoBuild(t *testing.T) {
	t.Parallel()
	stack := map[string]string{"stack.yaml": jobDoc("stack", "opentofu1", "")}
	folder, err := loadDevFolder("test", devProject(t, stack))
	require.NoError(t, err)
	require.Empty(t, folder.builds())
	require.Equal(t, []string{"stack"}, folder.jobNames())
	require.Equal(t, "registry:stack", folder.resources[0].obj.(*v1.Job).Spec.Image)

	built := merge(stack, map[string]string{"stack.mjs": okBuild, "stack.contract.yaml": strings.Replace(permissiveContract, "nodejs22", "opentofu1", 1)})
	folder, err = loadDevFolder("test", devProject(t, built))
	require.NoError(t, err)
	require.Len(t, folder.builds(), 1)
	_, err = loadDevFolder("test", devProject(t, merge(built, map[string]string{"dist/stack.mjs": okBuild})))
	require.ErrorContains(t, err, "two builds")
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
