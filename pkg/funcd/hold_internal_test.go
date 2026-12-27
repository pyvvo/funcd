package funcd

import (
	"bytes"
	"context"
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	awsconfig "github.com/aws/aws-sdk-go-v2/config"
	awscreds "github.com/aws/aws-sdk-go-v2/credentials"
	awss3 "github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/stretchr/testify/require"

	"github.com/pyvvo/funcd/api/fault"
	v1 "github.com/pyvvo/funcd/api/types/v1alpha1"
	"github.com/pyvvo/funcd/internal/backup"
	"github.com/pyvvo/funcd/internal/backup/envelope"
	"github.com/pyvvo/funcd/internal/backup/runner"
	"github.com/pyvvo/funcd/internal/blob"
	"github.com/pyvvo/funcd/internal/blob/gocloud"
	"github.com/pyvvo/funcd/internal/blob/s3gateway"
	"github.com/pyvvo/funcd/internal/controlplane"
	"github.com/pyvvo/funcd/internal/eventing"
	"github.com/pyvvo/funcd/internal/eventing/deadletter"
	"github.com/pyvvo/funcd/internal/lifecycle"
	"github.com/pyvvo/funcd/internal/platform/clock"
	funcdconfig "github.com/pyvvo/funcd/internal/platform/config"
	"github.com/pyvvo/funcd/internal/platform/hold"
	"github.com/pyvvo/funcd/internal/provider"
	"github.com/pyvvo/funcd/internal/secrets/aesgcm"
	secretsvc "github.com/pyvvo/funcd/internal/services/secret"
	"github.com/pyvvo/funcd/internal/store"
	"github.com/pyvvo/funcd/internal/testkit/fakeaddon"
	"github.com/pyvvo/funcd/internal/workflow/runstate"
)

// bucketOrphans lists each <ns>/<bucket> holding objects or Lake catalogs without its Bucket, once, and skips a prefix
// that is not a pair of DNS labels; it deletes nothing.
func TestBucketOrphans(t *testing.T) {
	onEachSubstrate(t, func(t *testing.T, ctx context.Context, shared blob.Bucket, st store.Store) {
		createBucket(t, st, "team", "keep")
		for _, k := range []string{"s3/team/keep/a", "s3/team/gone/a", "s3/team/gone/b", "s3/Team_/x/y", "funclog/z",
			"lake-catalogs/team/keep/gold/_ducklake/catalog.db", "lake-catalogs/team/gone/gold/_ducklake/catalog.db",
			"lake-catalogs/team/inlined/gold/_ducklake/catalog.db"} {
			require.NoError(t, shared.Put(ctx, k, []byte("x"), blob.PutOptions{}))
		}
		got, err := bucketOrphans(ctx, shared, st)
		require.NoError(t, err)
		require.Equal(t, []v1.ObjectRef{
			{Kind: v1.KindBucket, Namespace: "team", Name: "gone"},
			{Kind: v1.KindBucket, Namespace: "team", Name: "inlined"},
		}, got, "a Bucket whose only data is a catalog is an orphan too")
		require.Len(t, keys(t, shared), 8)
	})
}

func tmeta(k v1.Kind) v1.TypeMeta { return v1.TypeMeta{APIVersion: k.GVK().APIVersion(), Kind: k} }

func teamMeta(name string) v1.ObjectMeta {
	return v1.ObjectMeta{Namespace: "team", ResourceGroup: "rg1", Name: v1.ObjectName(name)}
}

// runnerCase is one ADR-0206 Decision 6 runner: seed gives it work before the held platform runs, still checks that
// it did none.
type runnerCase struct {
	name  string
	seed  func(t *testing.T, p *Platform)
	still func(t *testing.T, p *Platform)
}

// scenario: a-held-boot-reclaims-nothing
// TestEveryRunnerConsultsHold: on a held platform every Decision 6 runner built so far, the App's and the platform
// backup's included, stays still; it fails when one acts. ADR-0208 and ADR-0209 add their backup loops' cases. The
// change of the Secrets key waits like them (ADR-0380 Decision 4).
func TestEveryRunnerConsultsHold(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	dir := t.TempDir()
	require.NoError(t, hold.Write(dir, hold.Marker{Reason: "restore", Since: v1.NewTimestamp(time.Now())}))
	h, err := hold.Open(dir)
	require.NoError(t, err)
	quiet := slog.New(slog.DiscardHandler)
	// The platform backup runner as cmd/funcd builds it, its Hold the daemon's (ADR-0205 and ADR-0206, wired by ADR-0207).
	tg, err := backup.Open(ctx, backup.Config{Target: gocloud.FileURL(t.TempDir()), DataDir: dir, Retention: backup.Retention{Hourly: 1}, Logger: quiet})
	require.NoError(t, err)
	t.Cleanup(func() { _ = tg.Close() })
	sealer, err := envelope.New(envelope.Config{None: true, NoSecrets: true, Logger: quiet})
	require.NoError(t, err)
	backups, err := runner.New(runner.Config{Target: tg, Sealer: sealer, Hold: h, Logger: quiet,
		Times: funcdconfig.BackupTimes{Interval: 50 * time.Millisecond, RPO: 100 * time.Millisecond, RetryInterval: 50 * time.Millisecond}})
	require.NoError(t, err)
	change := secretsvc.NewReplacement(aesgcm.Keys{Current: bytes.Repeat([]byte{2}, 32), Previous: bytes.Repeat([]byte{1}, 32)})
	p, err := New(InMemory(), WithLogger(quiet), WithHold(h), WithSecretsReplacement(change),
		WithWorkflow("", defaultWorkflowStepTimeout, 50*time.Millisecond, defaultWorkflowRetry, defaultWorkflowPayloadLimit),
		WithDeadLetterQueue("", 2, 50*time.Millisecond, 0), WithBlobPollInterval(50*time.Millisecond),
		WithPacing(Pacing{ReferentPollInterval: 50 * time.Millisecond}), WithPlatformBackup(backups), WithJobs(4, 1<<10, 50*time.Millisecond))
	require.NoError(t, err)
	st := p.cfg.store
	runsIn := func(t *testing.T) []string {
		l, err := st.List(ctx, v1.KindWorkflowRun.GVK(), store.ListOptions{Namespace: "team"})
		require.NoError(t, err)
		var names []string
		for _, o := range l.Items {
			names = append(names, string(o.GetName()))
		}
		return names
	}
	sensorRuns := func(t *testing.T) {
		for _, name := range runsIn(t) {
			require.False(t, strings.HasPrefix(name, "s-"), "the Sensor started run %s", name)
		}
	}
	var r1Version, j1Version string
	cases := []runnerCase{
		{name: "timers", seed: func(t *testing.T, p *Platform) {
			seedObjects(t, st, &v1.EventSource{TypeMeta: tmeta(v1.KindEventSource), ObjectMeta: teamMeta("tick"), Spec: v1.EventSourceSpec{
				Timer: &v1.TimerSource{Events: []v1.TimerEvent{{Name: "t", Interval: v1.Duration(100 * time.Millisecond)}}}}})
		}, still: func(t *testing.T, p *Platform) {
			l, err := st.List(ctx, v1.KindInvocation.GVK(), store.ListOptions{Namespace: "team"})
			require.NoError(t, err)
			require.Empty(t, l.Items, "a held timer fired")
		}},
		{name: "blob sources", seed: func(t *testing.T, p *Platform) {
			seedObjects(t, st, &v1.Bucket{TypeMeta: tmeta(v1.KindBucket), ObjectMeta: teamMeta("inbox")},
				&v1.EventSource{TypeMeta: tmeta(v1.KindEventSource), ObjectMeta: teamMeta("files"), Spec: v1.EventSourceSpec{
					Blob: &v1.BlobSource{Bucket: "inbox", Events: []v1.BlobEvent{{Name: "new"}}}}})
			require.NoError(t, p.cfg.blob.Put(ctx, bucketPrefix("team", "inbox")+"a", []byte("a"), blob.PutOptions{}))
		}, still: func(t *testing.T, p *Platform) {
			pending, err := p.eventing.blobWatcher.Pending(ctx, "team", "files")
			require.NoError(t, err)
			require.Equal(t, map[string]int{"new": 1}, pending, "a held blob source polled")
		}},
		{name: "Sensors", seed: func(t *testing.T, p *Platform) {
			seedObjects(t, st, &v1.Sensor{TypeMeta: tmeta(v1.KindSensor), ObjectMeta: teamMeta("s"), Spec: v1.SensorSpec{
				On: []v1.Dependency{{Name: "tick", Source: "tick", Event: "t"}, {Name: "file", Source: "files", Event: "new"}},
				Do: []v1.Action{{Name: "a", On: "tick", Workflow: "wf"}, {Name: "b", On: "file", Workflow: "wf"}}}})
		}, still: func(t *testing.T, p *Platform) {
			ev, err := eventing.NewNamedEvent("team", "tick", "t")
			require.NoError(t, err)
			require.NoError(t, p.eventFanout.Publish(ctx, ev))
			require.Eventually(t, func() bool {
				dls, err := p.eventing.deadLetters.List(ctx, "team")
				require.NoError(t, err)
				return len(dls) == 2 && strings.Contains(dls[0].Reason+dls[1].Reason, "held")
			}, 5*time.Second, 20*time.Millisecond, "the held Sensor parks the delivery")
			sensorRuns(t)
		}},
		{name: "runs", seed: func(t *testing.T, p *Platform) {
			seedObjects(t, st, &v1.WorkflowRun{TypeMeta: tmeta(v1.KindWorkflowRun), ObjectMeta: teamMeta("r1"), Spec: v1.WorkflowRunSpec{Workflow: "wf"}})
			obj, err := st.Get(ctx, v1.KindWorkflowRun.GVK(), "team", "r1")
			require.NoError(t, err)
			r1Version = obj.GetObjectMeta().ResourceVersion
		}, still: func(t *testing.T, p *Platform) {
			obj, err := st.Get(ctx, v1.KindWorkflowRun.GVK(), "team", "r1")
			require.NoError(t, err)
			require.Equal(t, r1Version, obj.GetObjectMeta().ResourceVersion, "a held run moved")
		}},
		{name: "job runs", seed: func(t *testing.T, p *Platform) {
			running := &v1.JobRun{TypeMeta: tmeta(v1.KindJobRun), ObjectMeta: teamMeta("j-running"), Spec: v1.JobRunSpec{Job: "hello"},
				Status: v1.JobRunStatus{Phase: v1.JobRunRunning}}
			seedObjects(t, st, &v1.JobRun{TypeMeta: tmeta(v1.KindJobRun), ObjectMeta: teamMeta("j1"), Spec: v1.JobRunSpec{Job: "hello"}}, running)
			obj, err := st.Get(ctx, v1.KindJobRun.GVK(), "team", "j1")
			require.NoError(t, err)
			j1Version = obj.GetObjectMeta().ResourceVersion
		}, still: func(t *testing.T, p *Platform) {
			obj, err := st.Get(ctx, v1.KindJobRun.GVK(), "team", "j1")
			require.NoError(t, err)
			require.Equal(t, j1Version, obj.GetObjectMeta().ResourceVersion, "a held JobRun moved")
			obj, err = st.Get(ctx, v1.KindJobRun.GVK(), "team", "j-running")
			require.NoError(t, err)
			require.Equal(t, v1.JobRunFailed, obj.(*v1.JobRun).Status.Phase, "the boot ends a Running run, held or not (ADR-0347 Decision 7)")
		}},
		{name: "job run retention", seed: func(t *testing.T, p *Platform) {
			seedObjects(t, st, endedJobRun("team"))
		}, still: func(t *testing.T, p *Platform) {
			_, err := st.Get(ctx, v1.KindJobRun.GVK(), "team", "j-old")
			require.NoError(t, err, "the retention sweep deleted a held JobRun")
		}},
		{name: "workflow retention", seed: func(t *testing.T, p *Platform) {
			require.NoError(t, p.workflowRuns.Put(ctx, &runstate.Record{Namespace: "team", Name: "no-run", Workflow: "wf", Phase: v1.RunRunning}))
		}, still: func(t *testing.T, p *Platform) {
			rec, err := p.workflowRuns.Get(ctx, "team", "no-run")
			require.NoError(t, err)
			require.False(t, rec.Terminal(), "the retention sweep closed a held record")
		}},
		{name: "dead-letter retention and replay", seed: func(t *testing.T, p *Platform) {
			payload, err := json.Marshal(eventing.CloudEvent{})
			require.NoError(t, err)
			require.NoError(t, p.eventing.deadLetters.Put(ctx, deadletter.DeadLetter{ID: "01JA0000000000000000000001", Namespace: "team",
				Sensor: "s", Source: "tick", Event: "t", Action: "a", Payload: payload, FailedAt: v1.NewTimestamp(time.Now().Add(-time.Hour))}))
		}, still: func(t *testing.T, p *Platform) {
			_, err := p.eventing.deadLetters.Get(ctx, "team", "01JA0000000000000000000001")
			require.NoError(t, err, "the retention sweep evicted a held dead letter")
			require.Equal(t, fault.Unavailable, fault.KindOf(p.eventing.sensorReconciler.Replay(ctx, "team", "01JA0000000000000000000001")))
			sensorRuns(t)
		}},
		{name: "App", seed: func(t *testing.T, p *Platform) {
			seedObjects(t, st, &v1.App{TypeMeta: tmeta(v1.KindApp), ObjectMeta: teamMeta("app"),
				Spec: v1.AppSpec{KV: []v1.KVStoreEntry{{Name: "appstore"}}}})
		}, still: func(t *testing.T, p *Platform) {
			_, err := st.Get(ctx, v1.KindKVStore.GVK(), "team", "appstore")
			require.Equal(t, fault.NotFound, fault.KindOf(err), "a held App wrote a part")
			obj, err := st.Get(ctx, v1.KindApp.GVK(), "team", "app")
			require.NoError(t, err)
			require.Empty(t, obj.(*v1.App).Status.Phase, "a held App wrote its status")
		}},
		{name: "KV reclaims", seed: func(t *testing.T, p *Platform) {
			seedObjects(t, st, &v1.KVStore{TypeMeta: tmeta(v1.KindKVStore), ObjectMeta: teamMeta("orders")})
			require.NoError(t, p.cfg.kvStore.Put(ctx, "team/gone/t/1", []byte("x")))
			require.NoError(t, p.cfg.kvStore.Put(ctx, "team/orders/old/1", []byte("x")))
		}, still: func(t *testing.T, p *Platform) {
			for _, k := range []string{"team/gone/t/1", "team/orders/old/1"} {
				_, found, err := p.cfg.kvStore.Get(ctx, k)
				require.NoError(t, err)
				require.True(t, found, "a held reclaim dropped %s", k)
			}
		}},
		{name: "platform backup", seed: func(*testing.T, *Platform) {}, still: func(t *testing.T, _ *Platform) {
			entries, err := tg.List(ctx)
			require.NoError(t, err)
			require.Empty(t, entries, "a held platform backup wrote a generation")
			st, err := backups.Status(ctx)
			require.NoError(t, err)
			require.True(t, st.Held)
		}},
		{name: "the change of the Secrets key", seed: func(*testing.T, *Platform) {}, still: func(t *testing.T, _ *Platform) {
			require.True(t, change.Pending(), "a held platform changed its Secrets key")
		}},
		{name: "Bucket reclaim", seed: func(t *testing.T, p *Platform) {
			require.NoError(t, p.cfg.blob.Put(ctx, bucketPrefix("team", "gone")+"x", []byte("x"), blob.PutOptions{}))
		}, still: func(t *testing.T, p *Platform) {
			ok, err := p.cfg.blob.Exists(ctx, bucketPrefix("team", "gone")+"x")
			require.NoError(t, err)
			require.True(t, ok, "the held boot purged a Bucket's objects")
		}},
	}
	for _, c := range cases {
		c.seed(t, p)
	}
	runCtx, cancel := context.WithCancel(ctx)
	done := make(chan error, 1)
	go func() { done <- p.Run(runCtx) }()
	t.Cleanup(func() { cancel(); <-done })
	require.Eventually(t, func() bool {
		pending, err := p.eventing.blobWatcher.Pending(ctx, "team", "files")
		return err == nil && pending["new"] == 1
	}, 5*time.Second, 10*time.Millisecond, "the blob source registers")
	// The timers tick every 100 ms; the sweeps, the held requeues and the blob polls every 50 ms.
	time.Sleep(500 * time.Millisecond)
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) { c.still(t, p) })
	}
}

// reclaimEvidence is the hold evidence of one provider whose boot reclaim drops data: seed leaves data its Reclaim
// drops, and listed is the hold.Evidence field that names that data as want.
type reclaimEvidence struct {
	seed   func(t *testing.T, p *Platform)
	listed func(e hold.Evidence) []string
	want   string
}

// TestEveryReclaimHasHoldEvidence: every provider whose boot reclaim drops data (ADR-0307) names that data in the hold's
// evidence (ADR-0206 Decision 1), so `funcdctl hold status` shows it before the release lets the first start move it
// into the quarantine (ADR-0288). It fails on a Reclaimer missing from the table and on an entry whose provider no
// longer reclaims; for each entry, the seeded data must be in the evidence, and its provider's Reclaim must take it.
func TestEveryReclaimHasHoldEvidence(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	addons := fakeaddon.New(t)
	p, err := New(InMemory(), WithLogger(slog.New(slog.DiscardHandler)), WithSQLProviderRuntime(newSQLRuntime(t, sqlRef("gone"))),
		WithAddonRuntime(addons))
	require.NoError(t, err)
	t.Cleanup(func() { _ = p.Shutdown(ctx) })
	evidence := map[string]reclaimEvidence{
		"kv": {seed: func(t *testing.T, p *Platform) {
			require.NoError(t, p.cfg.kvStore.Put(ctx, "default/gone/t/1", []byte("x")))
		}, listed: func(e hold.Evidence) []string { return e.Orphans }, want: "default/gone/"},
		"secrets": {seed: func(t *testing.T, p *Platform) {
			require.NoError(t, p.secrets.entries.Put(ctx, "default", "gone", "a", []byte("x")))
		}, listed: func(e hold.Evidence) []string { return e.SecretOrphans }, want: "default/gone"},
		"blob": {seed: func(t *testing.T, p *Platform) {
			require.NoError(t, p.cfg.blob.Put(ctx, bucketPrefix("default", "gone")+"x", []byte("x"), blob.PutOptions{}))
		}, listed: func(e hold.Evidence) []string { return e.BucketOrphans }, want: "default/gone"},
		// The SQL runtime above already lists gone's directory.
		"sql": {seed: func(*testing.T, *Platform) {},
			listed: func(e hold.Evidence) []string { return e.SQLOrphans }, want: "default/gone"},
		"addon": {seed: func(t *testing.T, _ *Platform) {
			dir := addons.Dir(provider.ProviderRef{Namespace: "default", Name: "gone"})
			require.NoError(t, os.MkdirAll(dir, 0o700))
			require.NoError(t, os.WriteFile(filepath.Join(dir, "data.json"), []byte("{}"), 0o600))
		}, listed: func(e hold.Evidence) []string { return e.AddonOrphans }, want: "default/gone"},
	}
	for _, e := range evidence {
		e.seed(t, p)
	}
	status := controlplane.NewHoldService(controlplane.HoldDeps{Store: p.cfg.store, Platform: holdPlatform{p}}).Status
	before, err := status(ctx)
	require.NoError(t, err)
	reclaims := map[string]bool{}
	for _, r := range lifecycle.Each[lifecycle.Reclaimer](p.phases) {
		reclaims[r.Name()] = true
		t.Run(r.Name(), func(t *testing.T) {
			e, ok := evidence[r.Name()]
			require.True(t, ok, "provider %s reclaims at boot but has no hold evidence: add a controlplane.HoldPlatform method "+
				"listing the data its Reclaim drops, implement it on holdPlatform, report it in a hold.Evidence field from "+
				"HoldService.Status, then add %s to this table", r.Name(), r.Name())
			require.Contains(t, e.listed(before), e.want, "the hold evidence names the data %s's reclaim drops", r.Name())
			require.NoError(t, r.Reclaim(ctx))
			after, err := status(ctx)
			require.NoError(t, err)
			require.NotContains(t, e.listed(after), e.want, "%s's reclaim takes the data its evidence names", r.Name())
		})
	}
	for name := range evidence {
		require.True(t, reclaims[name], "provider %s has hold evidence in this table but no longer reclaims at boot: remove "+
			"its entry, and its evidence once no boot reclaim drops that data", name)
	}
}

// The hold's evidence and its release reach the blob watcher eventing builds (ADR-0206 Decision 8): on a held
// platform, Pending counts a blob source's unseen objects, and Advance marks them seen, so a release replays none.
func TestHold_PendingAndAdvanceReachTheBlobWatcher(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	dir := t.TempDir()
	require.NoError(t, hold.Write(dir, hold.Marker{Reason: "restore", Since: v1.NewTimestamp(time.Now())}))
	h, err := hold.Open(dir)
	require.NoError(t, err)
	p, err := New(InMemory(), WithLogger(slog.New(slog.DiscardHandler)), WithHold(h), WithBlobPollInterval(50*time.Millisecond))
	require.NoError(t, err)
	seedObjects(t, p.cfg.store, &v1.Bucket{TypeMeta: tmeta(v1.KindBucket), ObjectMeta: teamMeta("inbox")},
		&v1.EventSource{TypeMeta: tmeta(v1.KindEventSource), ObjectMeta: teamMeta("files"), Spec: v1.EventSourceSpec{
			Blob: &v1.BlobSource{Bucket: "inbox", Events: []v1.BlobEvent{{Name: "new"}}}}})
	require.NoError(t, p.cfg.blob.Put(ctx, bucketPrefix("team", "inbox")+"a", []byte("a"), blob.PutOptions{}))
	runCtx, cancel := context.WithCancel(ctx)
	done := make(chan error, 1)
	go func() { done <- p.Run(runCtx) }()
	t.Cleanup(func() { cancel(); <-done })
	platform := holdPlatform{p}
	require.Eventually(t, func() bool {
		pending, err := platform.Pending(ctx, "team", "files")
		return err == nil && pending["new"] == 1
	}, 5*time.Second, 10*time.Millisecond, "the hold counts the held source's unseen object")
	require.NoError(t, platform.Advance(ctx, "team", "files"))
	pending, err := platform.Pending(ctx, "team", "files")
	require.NoError(t, err)
	require.Zero(t, pending["new"], "an advanced source has nothing left to replay")
}

// nsMeta is teamMeta in namespace ns.
func nsMeta(ns v1.NamespaceName, name string) v1.ObjectMeta {
	return v1.ObjectMeta{Namespace: ns, ResourceGroup: "rg1", Name: v1.ObjectName(name)}
}

// endedJobRun is JobRun j-old of ns, which ended an hour ago: past the tests' 50 ms job.retention.
func endedJobRun(ns v1.NamespaceName) *v1.JobRun {
	run := &v1.JobRun{TypeMeta: tmeta(v1.KindJobRun), ObjectMeta: nsMeta(ns, "j-old"), Spec: v1.JobRunSpec{Job: "hello"}}
	run.Status.End(v1.JobRunSucceeded, "", "", v1.NewTimestamp(time.Now().Add(-time.Hour)))
	return run
}

// TestEveryRunnerConsultsHoldInNamespace (ADR-0222 Decision 8): with team held by a restore's data marker and web
// free, every per-namespace runner acts in web only: timers and Sensors start runs, a run moves, a blob source polls,
// an App writes its part, a schedule's slot creates a Backup, and a dead-letter replay is not refused; in team none
// does.
func TestEveryRunnerConsultsHoldInNamespace(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	dir, err := os.MkdirTemp("", "funcd")
	require.NoError(t, err)
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	require.NoError(t, hold.MarkNamespaces(dir, []v1.NamespaceName{"team"}, hold.Marker{Reason: hold.ReasonData, Since: v1.NewTimestamp(time.Now())}))
	h, err := hold.Open(dir)
	require.NoError(t, err)
	clk := clock.NewManual(time.Now().UTC())
	p, err := New(InMemory(), WithLogger(slog.New(slog.DiscardHandler)), WithHold(h),
		WithWorkflow("", defaultWorkflowStepTimeout, 50*time.Millisecond, defaultWorkflowRetry, defaultWorkflowPayloadLimit),
		WithDeadLetterQueue("", 2, 50*time.Millisecond, 0), WithBlobPollInterval(50*time.Millisecond),
		WithPacing(Pacing{ReferentPollInterval: 50 * time.Millisecond, SupervisionPeriod: 50 * time.Millisecond}), withBackupClock(clk, nil),
		WithJobs(4, 1<<10, 50*time.Millisecond))
	require.NoError(t, err)
	st := p.cfg.store
	versions, jobRunVersions := map[v1.NamespaceName]string{}, map[v1.NamespaceName]string{}
	for _, ns := range []v1.NamespaceName{"team", "web"} {
		seedObjects(t, st,
			&v1.EventSource{TypeMeta: tmeta(v1.KindEventSource), ObjectMeta: nsMeta(ns, "tick"), Spec: v1.EventSourceSpec{
				Timer: &v1.TimerSource{Events: []v1.TimerEvent{{Name: "t", Interval: v1.Duration(100 * time.Millisecond)}}}}},
			&v1.Sensor{TypeMeta: tmeta(v1.KindSensor), ObjectMeta: nsMeta(ns, "s"), Spec: v1.SensorSpec{
				On: []v1.Dependency{{Name: "tick", Source: "tick", Event: "t"}}, Do: []v1.Action{{Name: "a", On: "tick", Workflow: "wf"}}}},
			&v1.Bucket{TypeMeta: tmeta(v1.KindBucket), ObjectMeta: nsMeta(ns, "inbox")},
			&v1.EventSource{TypeMeta: tmeta(v1.KindEventSource), ObjectMeta: nsMeta(ns, "files"), Spec: v1.EventSourceSpec{
				Blob: &v1.BlobSource{Bucket: "inbox", Events: []v1.BlobEvent{{Name: "new"}}}}},
			&v1.WorkflowRun{TypeMeta: tmeta(v1.KindWorkflowRun), ObjectMeta: nsMeta(ns, "r1"), Spec: v1.WorkflowRunSpec{Workflow: "wf"}},
			&v1.App{TypeMeta: tmeta(v1.KindApp), ObjectMeta: nsMeta(ns, "app"), Spec: v1.AppSpec{KV: []v1.KVStoreEntry{{Name: "appstore"}}}},
			&v1.BackupSchedule{TypeMeta: tmeta(v1.KindBackupSchedule), ObjectMeta: nsMeta(ns, "every-minute"), Spec: v1.BackupScheduleSpec{
				Schedule: "* * * * *", Scope: v1.BackupScope{KVStores: []v1.ObjectName{"appstore"}},
				Target: v1.BackupTarget{URL: "s3://unreachable", CredentialsSecret: "none"}, Encryption: v1.BackupEncryption{Recipients: []string{"a", "b"}}}},
			&v1.JobRun{TypeMeta: tmeta(v1.KindJobRun), ObjectMeta: nsMeta(ns, "j1"), Spec: v1.JobRunSpec{Job: "hello"}},
			endedJobRun(ns),
		)
		require.NoError(t, p.cfg.blob.Put(ctx, bucketPrefix(ns, "inbox")+"a", []byte("a"), blob.PutOptions{}))
		obj, err := st.Get(ctx, v1.KindWorkflowRun.GVK(), ns, "r1")
		require.NoError(t, err)
		versions[ns] = obj.GetObjectMeta().ResourceVersion
		obj, err = st.Get(ctx, v1.KindJobRun.GVK(), ns, "j1")
		require.NoError(t, err)
		jobRunVersions[ns] = obj.GetObjectMeta().ResourceVersion
	}
	runCtx, cancel := context.WithCancel(ctx)
	done := make(chan error, 1)
	go func() { done <- p.Run(runCtx) }()
	t.Cleanup(func() { cancel(); <-done })
	clk.Advance(2 * time.Minute)

	sensorRuns := func(ns v1.NamespaceName) int {
		l, err := st.List(ctx, v1.KindWorkflowRun.GVK(), store.ListOptions{Namespace: ns})
		require.NoError(t, err)
		n := 0
		for _, o := range l.Items {
			if strings.HasPrefix(string(o.GetName()), "s-") {
				n++
			}
		}
		return n
	}
	acted := func(ns v1.NamespaceName) map[string]bool {
		out := map[string]bool{}
		out["timers and Sensors"] = sensorRuns(ns) > 0
		obj, err := st.Get(ctx, v1.KindWorkflowRun.GVK(), ns, "r1")
		require.NoError(t, err)
		out["runs"] = obj.GetObjectMeta().ResourceVersion != versions[ns]
		pending, err := p.eventing.blobWatcher.Pending(ctx, ns, "files")
		require.NoError(t, err)
		out["blob sources"] = pending["new"] == 0 && len(pending) == 1
		_, err = st.Get(ctx, v1.KindKVStore.GVK(), ns, "appstore")
		out["App"] = err == nil
		l, err := st.List(ctx, v1.KindBackup.GVK(), store.ListOptions{Namespace: ns})
		require.NoError(t, err)
		out["schedule slots"] = len(l.Items) > 0
		out["dead-letter replay"] = fault.KindOf(p.eventing.sensorReconciler.Replay(ctx, ns, "01JA0000000000000000000001")) != fault.Unavailable
		obj, err = st.Get(ctx, v1.KindJobRun.GVK(), ns, "j1")
		require.NoError(t, err)
		out["job runs"] = obj.GetObjectMeta().ResourceVersion != jobRunVersions[ns]
		_, err = st.Get(ctx, v1.KindJobRun.GVK(), ns, "j-old")
		out["job run retention"] = fault.KindOf(err) == fault.NotFound
		return out
	}
	all := map[string]bool{"timers and Sensors": true, "runs": true, "blob sources": true, "App": true, "schedule slots": true,
		"dead-letter replay": true, "job runs": true, "job run retention": true}
	require.Eventually(t, func() bool { return reflect.DeepEqual(all, acted("web")) }, 10*time.Second, 20*time.Millisecond,
		"every per-namespace runner acts in web")
	require.Eventually(t, func() bool {
		pending, err := p.eventing.blobWatcher.Pending(ctx, "team", "files")
		return err == nil && pending["new"] == 1
	}, 5*time.Second, 10*time.Millisecond, "team's blob source registers")
	for name, did := range acted("team") {
		require.False(t, did, "%s acted in the held namespace", name)
	}
}

// TestDataPlaneAsksTheNamespaceHold (ADR-0290 Decision 5): the daemon hands its hold to the data plane, so a data marker
// that restore run wrote refuses calls into its namespace until the release, and another namespace is not refused.
func TestDataPlaneAsksTheNamespaceHold(t *testing.T) {
	t.Parallel()
	dir, err := os.MkdirTemp("", "funcd")
	require.NoError(t, err)
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	require.NoError(t, hold.MarkNamespaces(dir, []v1.NamespaceName{"team"}, hold.Marker{Reason: hold.ReasonData, Since: v1.NewTimestamp(time.Now())}))
	h, err := hold.Open(dir)
	require.NoError(t, err)
	p, err := New(InMemory(), WithLogger(slog.New(slog.DiscardHandler)), WithHold(h))
	require.NoError(t, err)
	t.Cleanup(func() { _ = p.Shutdown(context.Background()) })
	for _, ns := range []v1.NamespaceName{"team", "web"} {
		seedObjects(t, p.cfg.store,
			&v1.Namespace{TypeMeta: tmeta(v1.KindNamespace), ObjectMeta: v1.ObjectMeta{Name: v1.ObjectName(ns)}, Spec: v1.NamespaceSpec{
				DefaultExposure: v1.ExposureImplicit, EdgeDefaults: &v1.EdgeDefaults{Auth: &v1.EdgeAuth{Mode: v1.AuthOpen}}}},
			&v1.Function{TypeMeta: tmeta(v1.KindFunction), ObjectMeta: nsMeta(ns, "api"), Spec: v1.FunctionSpec{
				Runtime: "nodejs22", Handler: "handle", Image: "file:///fn"}})
	}
	call := func(ns string) (int, string) {
		ctx, cancel := context.WithTimeout(context.Background(), 250*time.Millisecond)
		defer cancel()
		req := httptest.NewRequestWithContext(ctx, http.MethodPost, "/function/api", nil)
		req.Header.Set("X-Funcd-Namespace", ns)
		rec := httptest.NewRecorder()
		p.dataPlaneServer.Handler.ServeHTTP(rec, req)
		return rec.Code, rec.Body.String()
	}
	code, body := call("team")
	require.Equal(t, http.StatusServiceUnavailable, code, body)
	require.Contains(t, body, "namespace team is held for its data since ")
	_, body = call("web")
	require.Contains(t, body, "activating web/api", "a call into web passes the hold and reaches the activator")
	require.NoError(t, h.ReleaseNamespace("team", hold.ReasonData))
	_, body = call("team")
	require.Contains(t, body, "activating team/api", "after the release a call into team reaches the activator")
}

// TestS3GatewayAsksTheNamespaceHold (ADR-0290 Decision 6): the daemon hands its hold to the S3 gateway, so the owner's
// write into a namespace that restore run held for its data gets 503 until the release.
func TestS3GatewayAsksTheNamespaceHold(t *testing.T) {
	ctx := context.Background()
	dir, err := os.MkdirTemp("", "funcd")
	require.NoError(t, err)
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	require.NoError(t, hold.MarkNamespaces(dir, []v1.NamespaceName{"default"}, hold.Marker{Reason: hold.ReasonData, Since: v1.NewTimestamp(time.Now())}))
	h, err := hold.Open(dir)
	require.NoError(t, err)
	p, addr := startS3Gateway(t, freeLoopbackAddr, func(addr string) (*Platform, error) {
		return New(InMemory(), WithLogger(slog.New(slog.DiscardHandler)), WithHold(h), WithS3Gateway(addr, "", 0, "", dir))
	}, s3GatewayRun)
	seedObjects(t, p.cfg.store,
		&v1.Function{TypeMeta: tmeta(v1.KindFunction), ObjectMeta: nsMeta("default", "etl")},
		&v1.Bucket{TypeMeta: tmeta(v1.KindBucket), ObjectMeta: nsMeta("default", "lakehouse"), Spec: v1.BucketSpec{
			Prefixes: []v1.BucketPrefix{{Name: "raw", Owner: v1.FunctionOwner("etl")}}}})

	master, err := s3gateway.LoadOrCreateMaster("", dir)
	require.NoError(t, err)
	kp := s3gateway.DeriveKeypair(master, v1.KindFunction, "default", "etl")
	cfg, err := awsconfig.LoadDefaultConfig(ctx, awsconfig.WithRegion("us-east-1"),
		awsconfig.WithCredentialsProvider(awscreds.NewStaticCredentialsProvider(kp.AccessKey, kp.SecretKey, "")))
	require.NoError(t, err)
	endpoint := "http://" + addr
	client := awss3.NewFromConfig(cfg, func(o *awss3.Options) {
		o.BaseEndpoint = &endpoint
		o.UsePathStyle = true
		o.RetryMaxAttempts = 1
		o.RequestChecksumCalculation = aws.RequestChecksumCalculationWhenRequired
		o.ResponseChecksumValidation = aws.ResponseChecksumValidationWhenRequired
	})
	put := func() error {
		_, err := client.PutObject(ctx, &awss3.PutObjectInput{Bucket: aws.String("lakehouse"), Key: aws.String("raw/x"),
			Body: strings.NewReader("x")})
		return err
	}

	err = put()
	require.Error(t, err)
	require.Contains(t, err.Error(), "StatusCode: 503")
	require.Contains(t, err.Error(), "namespace default is held for its data since ")
	require.NoError(t, h.ReleaseNamespace("default", hold.ReasonData))
	require.NoError(t, put(), "after the release the owner's write lands")
}
