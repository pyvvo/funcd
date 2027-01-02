//go:build dev

// dev.go is the `-tags dev` implementation of `funcdctl dev` (ADR-0125, ADR-0247): run a folder's resource files
// locally, from their builds. It embeds the real platform via `funcd.InMemory()` (memory store/KV, mem:// blob,
// in-proc NATS, the PROCESS runtime) and drives the real reconcile → materialize → shim → invoke path; only the
// driver implementations are the in-memory ones (ADR-0125, "reuse don't rebuild").
//
// Dev applies the files production applies (ADR-0247 Decision 4) and changes only what Decision 5 lists: each
// Function runs its local build with one replica, each Workflow image step runs a copy of the build its tag stem
// names through the real workflow materializer (Decision 7), and every object lands in namespace default, tagged as
// dev's. It creates the Secrets a Function declares that no document defines, from the environment, and the
// write-only Role and one RolesAssignment per Function and step (ADR-0128 Decision 2). It synthesizes nothing else.
//
// Around that core: the ADR-0080/0085 S3 frontend over the blob substrate, `--persist` durable drivers (ADR-0125
// Decision 7), the embedded process-mode DuckDB+Quack lake engine and rqlite SQL engine, a services banner,
// colorized function log streaming, fixed ports, and a polling reload (ADR-0247 Decision 8).
package main

import (
	"cmp"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"maps"
	"net"
	"net/netip"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"reflect"
	"regexp"
	goruntime "runtime"
	"slices"
	"sort"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/charmbracelet/lipgloss"
	"github.com/spf13/cobra"

	shimpython "github.com/pyvvo/funcd-python/shim"
	shimnode "github.com/pyvvo/funcd-typescript/shim"
	"github.com/pyvvo/funcd/api/fault"
	v1 "github.com/pyvvo/funcd/api/types/v1alpha1"
	"github.com/pyvvo/funcd/internal/artifact"
	"github.com/pyvvo/funcd/internal/blob"
	"github.com/pyvvo/funcd/internal/blob/gocloud"
	"github.com/pyvvo/funcd/internal/blob/s3gateway"
	"github.com/pyvvo/funcd/internal/function"
	"github.com/pyvvo/funcd/internal/kvstore"
	kvbadger "github.com/pyvvo/funcd/internal/kvstore/badger"
	"github.com/pyvvo/funcd/internal/lake/devengine"
	"github.com/pyvvo/funcd/internal/lake/embedengine"
	"github.com/pyvvo/funcd/internal/platform/durable"
	"github.com/pyvvo/funcd/internal/platform/observability"
	"github.com/pyvvo/funcd/internal/platform/stopsignal"
	fnruntime "github.com/pyvvo/funcd/internal/runtime"
	"github.com/pyvvo/funcd/internal/runtime/process"
	"github.com/pyvvo/funcd/internal/secrets/aesgcm"
	addonsvc "github.com/pyvvo/funcd/internal/services/addon"
	secretsvc "github.com/pyvvo/funcd/internal/services/secret"
	sqldevengine "github.com/pyvvo/funcd/internal/sql/devengine"
	sqlembedengine "github.com/pyvvo/funcd/internal/sql/embedengine"
	"github.com/pyvvo/funcd/internal/store"
	badgerstore "github.com/pyvvo/funcd/internal/store/badger"
	"github.com/pyvvo/funcd/internal/volume"
	"github.com/pyvvo/funcd/pkg/funcd"
	"github.com/pyvvo/funcd/pkg/sdk"
)

// devCmd runs a folder's resource files locally, from their builds (ADR-0125, ADR-0247). Only compiled under
// `-tags dev` (the release build gets the rebuild-hint stub in dev_stub.go), so the platform embed never fattens the
// release `funcdctl`.
func (a *cli) devCmd() *cobra.Command {
	var cfg devConfig
	cmd := &cobra.Command{
		Use: "dev [dir]",
		// The Spec page marks it as a command of funcdctl-dev only (ADR-0324).
		Annotations: map[string]string{"build": "dev"},
		Short:       "Run a folder's resource files, or an App template, locally from their builds on the embedded platform",
		Long: "funcdctl dev runs a folder's resource files from their local builds. A directory that holds app.yaml " +
			"beside resources/ runs as an App template instead: dev pushes each image's build, renders the " +
			"template as funcdctl app deploy does and applies the App, then again on each save.\n\n" +
			"A " + devConfigFile + " in the current directory holds what dev is run with: its dev keys are these " +
			"flags in camelCase (dir, values, build, hooks, apply, persist, persistTo, gport, s3port, cport, containers, " +
			"lan), plus env and " +
			"envFile for the values of a declared Secret no document defines, platform for runtime.handOutSettle, " +
			"eventing.blobPollInterval, funclog.segmentMaxAge, and server.edgePublicScheme and server.edgePublicPort, the " +
			"address browsers sign in at behind an https proxy, and addons.runtime, docker or containerd, the container " +
			"engine that runs the add-ons' engines, Docker first when it is unset. A flag given here replaces its key, and " +
			"a dir argument replaces dev.dir.\n\n" +
			"For an App template the file also takes watch, a list of name, run and dir: dev starts each command, waits " +
			"for the builds they write and keeps their output in log files; and liveReload: true, which reloads open " +
			"Site pages after a Site change.",
		Args: lanArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			dir, _, rerr := resolveDevRun("funcdctl dev", ".", args, cmd.Flags(), &cfg)
			if rerr != nil {
				return rerr
			}
			// --print-env: emit the dev S3 creds as `export …` lines and exit, no server (for
			// `eval "$(funcdctl dev <dir> --s3port <p> --print-env)"`).
			if cfg.printEnv {
				return a.printDevEnv(dir, cfg)
			}
			ctx, stop := signal.NotifyContext(cmd.Context(), stopsignal.Signals()...)
			defer stop()

			inst, err := a.startDev(ctx, dir, cfg)
			if err != nil {
				// A stop asked for during the start ends dev as one after it does (#1143); startDev has undone the start.
				if ctx.Err() != nil {
					return nil
				}
				return err
			}
			if werr := a.printBanner(inst); werr != nil {
				return werr
			}
			<-ctx.Done()
			return inst.stop()
		},
	}
	cmd.Flags().BoolVar(&cfg.persist, "persist", false,
		"keep the metastore, KV, blob, SQL, lake and volume data between runs, in the --persist-to directory "+
			"(default: in memory or in temporary directories, gone when dev stops)")
	cmd.Flags().StringVar(&cfg.persistTo, "persist-to", devPersistDir,
		"directory for --persist state, one subdirectory per service: metastore, kv, blob, lake, sql, volumes and "+
			"bundles")
	cmd.Flags().IntVar(&cfg.gport, "gport", 0,
		"fixed gateway (function-invoke) port; 0 ⇒ a random free port")
	cmd.Flags().IntVar(&cfg.s3port, "s3port", 0,
		"fixed S3-frontend port; 0 ⇒ a random free port")
	cmd.Flags().IntVar(&cfg.cport, "cport", 0,
		"fixed control-plane port (for `funcdctl --server`: apply, workflow run); 0 ⇒ a random free port")
	cmd.Flags().StringArrayVarP(&cfg.values, "values", "f", nil,
		"an App template's values file; repeat it to merge files in order (App mode)")
	cmd.Flags().StringArrayVar(&cfg.builds, "build", nil,
		"an App's builds: a folder each image key is looked up in, or <key>=<path> (App mode; repeatable)")
	cmd.Flags().BoolVar(&cfg.hooks, "hooks", false,
		"keep the App's preApply and postApply hooks, called on each new revision (App mode)")
	cmd.Flags().StringArrayVar(&cfg.apply, "apply", nil,
		"a file of resource documents applied before the App, again when it changes (App mode; repeatable)")
	cmd.Flags().StringVar(&cfg.lan, "lan", "",
		"serve the gateway on every address too, with no authentication, or with --lan=<IP address> on that one "+
			"address only; the control plane and the S3 frontend stay on 127.0.0.1")
	cmd.Flags().Lookup("lan").NoOptDefVal = devLANAll
	cmd.Flags().BoolVar(&cfg.containers, "containers", false,
		"run the workers of nodejs22 and python314 in containers on the engine dev runs add-ons on, from the images "+
			"funcdctl carries, so the host needs no Node or Python")
	cmd.Flags().BoolVar(&cfg.printEnv, "print-env", false,
		"print the dev S3 credentials as `export …` lines and exit (no server); pair with a fixed --s3port. "+
			"Use: eval \"$(funcdctl dev <dir> --s3port 3006 --print-env)\"")
	return cmd
}

// devConfig carries the `funcdctl dev` flags that shape the substrate (ADR-0125 Decision 7). The zero value is the
// ephemeral in-memory default; persist opts into durable-local drivers.
type devConfig struct {
	persist    bool   // swap memory store/KV/blob for durable-local Badger + fileblob
	persistTo  string // the --persist state dir (empty ⇒ devPersistDir)
	gport      int    // fixed gateway (data-plane) port; 0 ⇒ a random free port
	s3port     int    // fixed S3-frontend port; 0 ⇒ a random free port
	cport      int    // fixed control-plane port (apply / workflow run); 0 ⇒ a random free port
	containers bool   // run funcd's own runtimes in containers on the engine dev runs add-ons on (ADR-0359)
	printEnv   bool   // print the dev S3 creds as `export …` lines and exit (no server)
	// lan is --lan or dev.lan (ADR-0361): "" on loopback, devLANAll on every address, else one IP address. findLAN lists
	// the LAN addresses the banner prints; nil is lanAddrs, and a test passes its own.
	lan     string
	findLAN func() ([]netip.Addr, error)
	// App mode (ADR-0253): the template's values files, where its builds are, whether its hooks stay, and the files of
	// resource documents applied beside it.
	values []string
	builds []string
	hooks  bool
	apply  []string
	// pickS3Addr picks the S3-frontend address when s3port is 0; nil ⇒ freeLocalAddr. A test hands out a taken one (#627).
	pickS3Addr func() (string, error)
	// beforeSitePush runs as dev is about to push a Site's build; a test empties the folder there, as a watch build can
	// (#1171).
	beforeSitePush func(key string)
	// cacheDir holds the state dir without --persist (ADR-0167); "" ⇒ os.UserCacheDir. A test passes its own.
	cacheDir string
	server   devFileServer    // the edge sign-in's public scheme and port (ADR-0335 Decision 9); zero ⇒ the gateway's own
	pace     devPace          // the three cadences (ADR-0254 Decision 4); zero ⇒ dev's defaults
	secrets  devSecretSources // where a declared Secret no document defines takes its values (ADR-0254 Decision 5)
	file     *devFileState    // funcdctl.config.yaml as read at start, nil without one; the reload re-reads it
	// ADR-0255: the watch commands dev supervises, each dir made absolute from the file's, and Site live reload.
	watch      []devWatchEntry
	liveReload bool
	// addonsRuntime is dev.addons.runtime, the container engine add-on engines run on, "" for Docker first
	// (ADR-0334 Decision 1); addonDrivers find the engines, replaced by a test.
	addonsRuntime string
	addonDrivers  devAddonDrivers
	// addonImages reads the images of the add-ons' kinds in place of their registries; a test's.
	addonImages addonsvc.ImageReader
	// platform is more options for dev's platform; a test's, for the sign-in's provider.
	platform []funcd.Option
}

// startDev is the entry seam tests drive (no signal handling, no blocking): it reads dir (ADR-0247 Decision 4), boots
// the embedded platform, applies the folder as Decision 5 changes it and starts serving. It returns once the platform
// is running (resources reconcile asynchronously to Ready); the caller cancels ctx to stop.
func (a *cli) startDev(ctx context.Context, dir string, cfg devConfig) (*devInstance, error) {
	const op = "funcdctl dev"
	lg, err := observability.NewLogger(observability.Config{Format: observability.FormatText}, a.out)
	if err != nil {
		return nil, err
	}
	if cfg.pace == (devPace{}) {
		cfg.pace = defaultDevPace()
	}
	if isAppTemplate(dir) {
		return a.startDevApp(ctx, dir, cfg, lg.Root())
	}
	if len(cfg.values) > 0 || len(cfg.builds) > 0 || cfg.hooks || len(cfg.apply) > 0 {
		return nil, fault.Invalidf(op, "-f, --build, --hooks and --apply run an App template; %s holds no app.yaml beside resources/", dir)
	}
	folder, err := loadDevFolder(op, dir)
	if err != nil {
		return nil, err
	}
	return a.bootDev(ctx, op, folder, cfg, lg.Root())
}

// printDevEnv prints the dev S3 credentials of the folder's first Function (or step, or Job: devS3Principal), or of an
// App template's keypair name (appKeypairName), as `export …` lines and returns;
// NO server is booted. The keypair is the FIXED devS3Master derived over that function's identity (the banner's;
// deterministic across restarts, ADR-0128 Decision 6). The endpoint port is --s3port (default 3006).
func (a *cli) printDevEnv(dir string, cfg devConfig) error {
	const op = "funcdctl dev --print-env"
	kind, name := v1.KindFunction, ""
	if isAppTemplate(dir) {
		n, err := appDevEnvName(op, dir, cfg)
		if err != nil {
			return err
		}
		name = n
	} else {
		folder, err := loadDevFolder(op, dir)
		if err != nil {
			return err
		}
		if len(folder.names()) == 0 && len(folder.jobNames()) == 0 {
			return fault.NotFoundf(op, "%s holds no Function, Job or Workflow image step", dir)
		}
		kind, name = devS3Principal(folder.names(), folder.jobNames())
	}
	kp := s3gateway.DeriveKeypair([]byte(devS3Master), kind, devNamespace, name)
	port := cfg.s3port
	if port == 0 {
		port = 3006
	}
	_, werr := fmt.Fprintf(a.out,
		"export AWS_ACCESS_KEY_ID=%s\nexport AWS_SECRET_ACCESS_KEY=%s\nexport AWS_REGION=%s\nexport AWS_ENDPOINT_URL_S3=http://127.0.0.1:%d\n",
		kp.AccessKey, kp.SecretKey, devS3Region, port)
	return werr
}

// names are the Functions dev runs, in folder order: each Function, then each Workflow image step's.
func (f *devFolder) names() []string {
	var out []string
	for _, fn := range f.functions {
		out = append(out, string(fn.fn.Name))
	}
	for _, st := range f.steps {
		out = append(out, string(st.name))
	}
	return out
}

// jobNames are the folder's Jobs, those with no build included.
func (f *devFolder) jobNames() []string {
	var out []string
	for _, d := range f.resources {
		if d.obj.GroupVersionKind().Kind == v1.KindJob {
			out = append(out, string(d.obj.GetName()))
		}
	}
	return out
}

// devS3Principal is whose S3 keypair dev prints: the first Function's or step's, or the first Job's in a folder with
// neither.
func devS3Principal(functions, jobs []string) (v1.Kind, string) {
	switch {
	case len(functions) > 0:
		return v1.KindFunction, functions[0]
	case len(jobs) > 0:
		return v1.KindJob, jobs[0]
	}
	return v1.KindFunction, ""
}

// workflowNames are the folder's Workflows.
func (f *devFolder) workflowNames() []string {
	var out []string
	for _, d := range f.resources {
		if d.obj.GroupVersionKind().Kind == v1.KindWorkflow {
			out = append(out, string(d.obj.GetName()))
		}
	}
	return out
}

// lakeNames are the folder's Lakes, which the embedded duckdb+quack engine serves (ADR-0125 Decision 5).
func (f *devFolder) lakeNames() []string {
	var out []string
	for _, d := range f.resources {
		if d.obj.GroupVersionKind().Kind == v1.KindLake {
			out = append(out, string(d.obj.GetName()))
		}
	}
	sort.Strings(out)
	return out
}

// bindsSQL reports whether the folder holds a SQLDatabase or a Function, Job or step that binds one.
func (f *devFolder) bindsSQL() bool {
	for _, d := range f.resources {
		switch o := d.obj.(type) {
		case *v1.SQLDatabase:
			return true
		case *v1.Function:
			if len(o.Spec.Bindings.SQL) > 0 {
				return true
			}
		case *v1.Job:
			if len(o.Spec.Bindings.SQL) > 0 {
				return true
			}
		case *v1.Workflow:
			for _, st := range o.Spec.Steps {
				if st.Function != nil && len(st.Function.Bindings.SQL) > 0 {
					return true
				}
			}
		}
	}
	return false
}

// bindsLake reports whether a Function or a Job that runs from a build binds a Lake.
func (f *devFolder) bindsLake() bool {
	return slices.ContainsFunc(f.functions, func(fn *devFunction) bool { return len(fn.fn.Spec.Bindings.Lake) > 0 }) ||
		slices.ContainsFunc(f.jobs, func(j *devJob) bool { return len(j.job.Spec.Bindings.Lake) > 0 })
}

// bootDev boots the embedded platform for folder and applies it: the declared Secrets are resolved from the
// environment FIRST, failing fast before any side effect; then each build and contract is delivered (before the
// platform starts: over a durable metastore it starts the stored Functions at once, and a replica started without its
// contract runs unvalidated, #1053); then the platform starts, the folder is applied, and over a durable metastore what
// an earlier session applied that the folder no longer holds is pruned. It returns once serving.
func (a *cli) bootDev(ctx context.Context, op string, folder *devFolder, cfg devConfig, logger *slog.Logger) (_ *devInstance, err error) {
	names, jobs := folder.names(), folder.jobNames()
	if len(names) == 0 && len(jobs) == 0 {
		return nil, fault.NotFoundf(op, "%s holds no Function, Job or Workflow image step to run", folder.dir)
	}
	secrets, serr := folder.declaredSecrets(op, cfg.secrets)
	if serr != nil {
		return nil, serr
	}
	// A database this build cannot serve would only fail later, at the first call (ADR-0237 Decision 4).
	if folder.bindsSQL() && !sqlembedengine.Bundled() {
		return nil, fault.Unavailablef(op, "the folder holds a SQL database, but this funcdctl has no SQL engine: build it with "+
			"just build-sql-engine %s %s, then go build -tags dev ./cmd/funcdctl", goruntime.GOOS, goruntime.GOARCH)
	}
	plan, perr := resolvePersistPlan(cfg)
	if perr != nil {
		return nil, perr
	}
	processDir, derr := devStateDir(cfg, folder.dir)
	if derr != nil {
		return nil, derr
	}

	inst := &devInstance{runErr: make(chan error, 1), logger: logger, functions: names, jobs: jobs,
		workflows: folder.workflowNames(), images: &devImages{}}
	// On any error after this point, run the cleanups we accumulated so a failed boot leaves nothing behind.
	defer func() {
		if err != nil {
			inst.unwind(0)
		}
	}()
	sess := &devSession{folder: folder, plan: plan, stateDirs: plan.watchSkips(processDir), images: inst.images,
		bundles: map[v1.ObjectName]string{}, seen: map[v1.ObjectName]string{}, file: cfg.file, secrets: cfg.secrets}
	desired, berr := sess.prepare(op, inst, folder, secrets, logger)
	if berr != nil {
		return nil, berr
	}
	cancelRun, perr := a.startPlatform(ctx, op, folder, plan, cfg, inst)
	if perr != nil {
		return nil, perr
	}
	// A boot that fails once Run is up stops the platform (Run's Shutdown closes its drivers) before the cleanups run,
	// so no controller outlives the boot on a released driver.
	defer func() {
		if err != nil {
			cancelRun()
			<-inst.runErr
		}
	}()

	client, admin, cerr := devClients(inst.controlURL)
	if cerr != nil {
		return nil, cerr
	}
	inst.client = client
	applied, aerr := applyBoot(ctx, op, client, admin, desired, plan, inst.logger)
	if aerr != nil {
		return nil, aerr
	}
	inst.watchDone = make(chan struct{})
	go watchFolder(ctx, op, client, admin, sess, applied, inst.logger, inst.watchDone)
	return inst, nil
}

// devClients are the clients dev applies with: its developer token's, and its admin token's, which registers the
// Addons and deletes them and their objects (ADR-0334 Decision 5).
func devClients(controlURL string) (dev, admin *sdk.Client, err error) {
	if dev, err = sdk.New(controlURL, sdk.WithToken(funcd.DevToken)); err != nil {
		return nil, nil, err
	}
	if admin, err = sdk.New(controlURL, sdk.WithToken(funcd.DevAdminToken)); err != nil {
		return nil, nil, err
	}
	return dev, admin, nil
}

// declaredSecrets creates each Secret a Function or a Job declares (ADR-0248) that no document or root defines, each key
// from the shell's environment, else the envFile, else dev.env (ADR-0254 Decision 5). A key none holds stops dev, naming
// the three places.
func (f *devFolder) declaredSecrets(op string, src devSecretSources) ([]v1.Object, error) {
	type declarer struct {
		who   string
		decls []v1.SecretDeclaration
	}
	var fns, jobs []declarer
	defined := map[v1.ObjectName]bool{}
	stores := func(decls []v1.SecretDeclaration) { // a Store that a root defines is written by what defines it, and starts empty
		for _, decl := range decls {
			if decl.Defines() {
				defined[decl.Name] = true
			}
		}
	}
	for _, d := range f.resources {
		switch o := d.obj.(type) {
		case *v1.Secret:
			defined[o.Name] = true
		case *v1.Job:
			stores(o.Spec.SecretDeclarations)
			jobs = append(jobs, declarer{fmt.Sprintf("Job %s of %s", o.Name, d.file), o.Spec.SecretDeclarations})
		case *v1.Workflow:
			stores(o.Spec.SecretDeclarations)
		}
	}
	for _, fn := range f.functions {
		stores(fn.fn.Spec.SecretDeclarations)
		fns = append(fns, declarer{fmt.Sprintf("Function %s of %s", fn.fn.Name, fn.file), fn.fn.Spec.SecretDeclarations})
	}
	var out []v1.Object
	for _, d := range append(fns, jobs...) {
		for _, decl := range d.decls {
			if defined[decl.Name] {
				continue
			}
			defined[decl.Name] = true
			data := make(map[string][]byte, len(decl.Keys))
			for _, k := range decl.Keys {
				v, ok := src.lookup(k)
				if !ok {
					return nil, src.missing(op, d.who, string(decl.Name), k)
				}
				data[k] = []byte(v)
			}
			obj, _ := v1.NewObject(v1.KindSecret)
			s := obj.(*v1.Secret)
			setMeta(&s.ObjectMeta, decl.Name)
			s.Spec.Data = data
			out = append(out, s)
		}
	}
	return out, nil
}

// maxDevObjectName is a DNS-1123 label's limit, which the name of a grant keeps: past it, the Function's or Job's name goes
// as 16 hex digits of its SHA-256.
const maxDevObjectName = 63

// writerGrants is the write-only Role and one RolesAssignment per Function and per Job dev runs (ADR-0128 Decision 2, as
// amended): each is a member of every prefix's writers set in the dev namespace, so the developer can seed an ownerless
// prefix through the real single-writer forbid, while reads stay binding-gated.
func writerGrants(functions, jobs []string) []v1.Object {
	robj, _ := v1.NewObject(v1.KindRole)
	role := robj.(*v1.Role)
	setMeta(&role.ObjectMeta, devBlobWriterRole)
	role.Spec.Actions = []string{"s3::write"} // data-plane action token (ADR-0136); write only
	out := []v1.Object{role}
	grant := func(assignment string, kind v1.PrincipalKind, name string) {
		obj, _ := v1.NewObject(v1.KindRolesAssignment)
		ra := obj.(*v1.RolesAssignment)
		if len(assignment)+len(name) > maxDevObjectName {
			sum := sha256.Sum256([]byte(name))
			assignment += hex.EncodeToString(sum[:])[:16]
		} else {
			assignment += name
		}
		setMeta(&ra.ObjectMeta, v1.ObjectName(assignment))
		ra.Spec = v1.RolesAssignmentSpec{
			Principal: &v1.PrincipalRef{Kind: kind, Name: v1.ObjectName(name)},
			Assignments: []v1.AssignmentEntry{{
				RoleRef: v1.RoleRef{Kind: v1.RoleRefKindRole, Name: string(devBlobWriterRole)},
				Scope:   &v1.ScopeRef{Kind: v1.ScopeKindNamespace},
			}},
		}
		out = append(out, ra)
	}
	for _, name := range functions {
		grant("dev-blob-writer-", v1.PrincipalKindFunction, name)
	}
	for _, name := range jobs {
		grant("dev-blob-job-writer-", v1.PrincipalKindJob, name)
	}
	return out
}

// devImages is dev's workflow.RuntimeResolver and workflow.ContractResolver (ADR-0247 Decision 7): an image names a
// build dev delivered, a step's file:// copy or a Function's bundle entry, and its runtime and I/O contract come from
// the build's contract file, since there is no OCI manifest to read them from. The Workflow reconciler checks a
// Workflow against them as it checks one against pushed artifacts (ADR-0098).
type devImages struct {
	mu      sync.Mutex
	byImage map[string]devBuild
}

func (r *devImages) set(image string, b devBuild) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.byImage == nil {
		r.byImage = map[string]devBuild{}
	}
	r.byImage[image] = b
}

// build returns the build image names.
func (r *devImages) build(image string) (devBuild, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	b, ok := r.byImage[image]
	if !ok {
		return devBuild{}, fault.NotFoundf("funcdctl dev", "%s is not a build of this session", image)
	}
	return b, nil
}

// Runtime returns the runtime of the build image names.
func (r *devImages) Runtime(_ context.Context, image string) (v1.RuntimeName, error) {
	b, err := r.build(image)
	if err != nil {
		return "", err
	}
	return b.contract.Runtime, nil
}

// Contract returns the contract push would bake from the build image names (an http Function's has none), and no
// digest, since the image path names the build.
func (r *devImages) Contract(_ context.Context, image string) (v1.WorkflowContract, string, error) {
	var c v1.WorkflowContract
	b, err := r.build(image)
	if err != nil {
		return c, "", err
	}
	blob, err := b.contractBlob()
	if err != nil || blob == nil {
		return c, "", err
	}
	if err := json.Unmarshal(blob, &c); err != nil {
		return c, "", fault.Wrapf(err, fault.Internal, "funcdctl dev", "decode the contract of %s", image)
	}
	return c, "", nil
}

// devMaterializer runs the folder mode's Functions: a build that dev delivered, from its path, and any other image, that
// of an add-on's kind, pulled as a server pulls it (ADR-0358).
type devMaterializer struct {
	builds *function.FileMaterializer
	pulled *artifact.OrasMaterializer
}

var (
	_ function.PlatformMaterializer = devMaterializer{}
	_ function.PlatformResolver     = devMaterializer{}
)

// devBuilt reports whether image is a build that dev delivered.
func devBuilt(image string) bool { return strings.HasPrefix(image, "file://") }

func (m devMaterializer) Materialize(ctx context.Context, fn *v1.Function) (string, error) {
	if devBuilt(fn.Spec.Image) {
		return m.builds.Materialize(ctx, fn)
	}
	return m.pulled.Materialize(ctx, fn)
}

// MaterializeFor is a build, which has one bundle, or the bundle of a pulled image for p.
func (m devMaterializer) MaterializeFor(ctx context.Context, fn *v1.Function, p v1.OCIPlatform) (string, error) {
	if devBuilt(fn.Spec.Image) {
		return m.builds.Materialize(ctx, fn)
	}
	return m.pulled.MaterializeFor(ctx, fn, p)
}

// Platforms names the platforms image runs on, nil for a build, which dev runs as it is.
func (m devMaterializer) Platforms(ctx context.Context, image, digest string) ([]v1.OCIPlatform, error) {
	if devBuilt(image) {
		return nil, nil
	}
	return m.pulled.Platforms(ctx, image, digest)
}

// devArtifacts is where dev keeps the artifacts it pulls, beside its process dir.
func devArtifacts(processDir string) string {
	return filepath.Join(filepath.Dir(processDir), "artifacts")
}

// applyBoot applies desired in dependency order (applyOrdered) and, over a durable metastore, prunes what an earlier
// session applied that the folder no longer holds. It returns the objects the reload starts from.
func applyBoot(ctx context.Context, op string, c, admin *sdk.Client, desired []v1.Object, plan persistPlan, logger *slog.Logger) ([]v1.Object, error) {
	if err := applyOrdered(ctx, op, c, admin, desired); err != nil {
		return nil, err
	}
	if plan.storeDir == "" {
		return desired, nil
	}
	stale, lerr := pruneStale(ctx, c, admin, desired, logger)
	if lerr != nil {
		return nil, fault.Wrapf(lerr, fault.KindOf(lerr), op, "prune the objects an earlier session applied")
	}
	return slices.Concat(desired, stale), nil
}

// lateKinds reference Functions, Jobs or Workflows, so they apply after them.
//
//nolint:gochecknoglobals // an immutable lookup table
var lateKinds = []v1.Kind{v1.KindRoute, v1.KindEventSource, v1.KindSensor, v1.KindSite, v1.KindWorkflowRun, v1.KindJobRun}

// applyOrdered applies desired as production would order it: the Addons first, with admin, before any object of their
// kinds (ADR-0334 Decision 5), the backing resources (stageResources keeps a table or prefix a Function still binds
// until the Functions no longer bind it, ADR-0073), the Functions with a link's target before its caller, the Jobs, whose
// links name Functions, the resources staging held back, the Workflows, then what references them.
func applyOrdered(ctx context.Context, op string, c, admin *sdk.Client, desired []v1.Object) error {
	var addons, base, fns, jobs, wfs, late []v1.Object
	for _, obj := range desired {
		switch kind := obj.GroupVersionKind().Kind; {
		case kind == v1.KindAddon:
			addons = append(addons, obj)
		case kind == v1.KindFunction:
			fns = append(fns, obj)
		case kind == v1.KindJob:
			jobs = append(jobs, obj)
		case kind == v1.KindWorkflow:
			wfs = append(wfs, obj)
		case slices.Contains(lateKinds, kind):
			late = append(late, obj)
		default:
			base = append(base, obj)
		}
	}
	for _, obj := range addons {
		if aerr := applyDesired(ctx, admin, obj); aerr != nil {
			return fault.Wrapf(aerr, fault.KindOf(aerr), op, "apply Addon %q", obj.GetName())
		}
	}
	first, last, serr := stageResources(ctx, op, c, base)
	if serr != nil {
		return serr
	}
	for _, group := range [][]v1.Object{first, orderFunctionsByLinks(fns), jobs, last, wfs, late} {
		for _, obj := range group {
			if run, ok := obj.(*v1.JobRun); ok && runSettled(ctx, c, run) {
				continue
			}
			if aerr := applyDesired(ctx, c, obj); aerr != nil {
				return fault.Wrapf(aerr, fault.KindOf(aerr), op, "apply %s %q", obj.GroupVersionKind().Kind, obj.GetName())
			}
		}
	}
	return nil
}

// runSettled reports whether the stored run of run's name already holds all that run, a document, asks. A run's approval,
// rejection and cancel are records that no update clears (ADR-0348 Decision 3), so run takes the stored ones first: a
// reload neither undoes what a person decided on the run since, nor is refused for it.
func runSettled(ctx context.Context, c *sdk.Client, run *v1.JobRun) bool {
	obj, err := c.Get(ctx, v1.KindJobRun, devNamespace, run.Name)
	stored, ok := obj.(*v1.JobRun)
	if err != nil || !ok {
		return false
	}
	was, is := stored.Spec, &run.Spec
	is.Cancel, is.Reject = is.Cancel || was.Cancel, is.Reject || was.Reject
	is.Approve, is.RejectReason = cmp.Or(is.Approve, was.Approve), cmp.Or(is.RejectReason, was.RejectReason)
	return reflect.DeepEqual(was, *is) && maps.Equal(stored.Tags, run.Tags) && stored.ResourceGroup == run.ResourceGroup
}

// devSession is the state the boot and each reload share: the folder last applied, the durable layout, the bundle of
// each Function (a private directory, the same across reloads), the fingerprint each was last delivered at, the copy
// directory of each step and of each Job, and the old copies that go once nothing runs them (Decision 7).
type devSession struct {
	folder    *devFolder
	plan      persistPlan
	stateDirs []string
	images    *devImages
	bundles   map[v1.ObjectName]string // Function → its bundle directory
	seen      map[v1.ObjectName]string // Function or step → the fingerprint last delivered
	copyRoot  string                   // where the copies of the steps and of the Jobs live
	stepDirs  map[v1.ObjectName]string // step → its current copy directory
	oldSteps  []oldStep
	bootJobs  map[v1.ObjectName]bool   // the Jobs of the boot, those with no build included; a later one needs a restart
	jobDirs   map[v1.ObjectName]string // Job → its current copy directory; a Job with no build has none
	sweepJobs bool                     // whether jobCopies may hold a copy that is no Job's current one
	started   map[v1.ObjectName]bool   // the Functions and steps the boot started; a later one needs a restart
	file      *devFileState            // funcdctl.config.yaml, nil without one (ADR-0254 Decision 6)
	secrets   devSecretSources
	settle    devSettle
}

// oldStep is a step copy that goes once its step's Function serves image.
type oldStep struct {
	fn    v1.ObjectName
	dir   string
	image string
}

// prepare delivers folder's builds and changes its objects as Decision 5 lists, and returns the desired objects: the
// documents, the declared Secrets and the writer grants. At boot it records which Functions, Jobs and steps started; on
// a reload a new one is left out with a warning, since dev starts none after boot.
func (s *devSession) prepare(op string, inst *devInstance, folder *devFolder, secrets []v1.Object, logger *slog.Logger) ([]v1.Object, error) {
	boot := s.started == nil
	if boot {
		s.started = map[v1.ObjectName]bool{}
		s.stepDirs = map[v1.ObjectName]string{}
		s.bootJobs, s.jobDirs = map[v1.ObjectName]bool{}, map[v1.ObjectName]string{}
		for _, name := range folder.jobNames() {
			s.bootJobs[v1.ObjectName(name)] = true
		}
		s.sweepJobs = true // an earlier --persist session may have left some
	}
	skip := map[v1.ObjectName]bool{}
	for _, fn := range folder.functions {
		if !boot && !s.started[fn.fn.Name] {
			logger.Warn("restart funcdctl dev to run a Function added after it started", "function", fn.fn.Name)
			skip[fn.fn.Name] = true
			continue
		}
		s.started[fn.fn.Name] = true
		if err := s.deliverFunction(op, inst, folder, fn); err != nil {
			return nil, err
		}
	}
	for _, st := range folder.steps {
		if !boot && !s.started[st.name] {
			logger.Warn("restart funcdctl dev to run a Workflow step added after it started", "function", st.name)
			continue
		}
		s.started[st.name] = true
		if err := s.deliverStep(op, inst, folder, st); err != nil {
			return nil, err
		}
	}
	skipJobs, err := s.deliverJobs(op, inst, folder, logger)
	if err != nil {
		return nil, err
	}
	var desired []v1.Object
	var jobs []string
	for _, d := range folder.resources {
		name := d.obj.GetName()
		switch d.obj.(type) {
		case *v1.Function:
			if skip[name] {
				continue
			}
		case *v1.Job:
			if skipJobs[name] {
				continue
			}
			jobs = append(jobs, string(name))
		}
		desired = append(desired, d.obj)
	}
	var grantees []string
	for _, name := range folder.names() {
		if s.started[v1.ObjectName(name)] {
			grantees = append(grantees, name)
		}
	}
	return slices.Concat(desired, secrets, writerGrants(grantees, jobs)), nil
}

// deliverFunction delivers fn's build into its bundle when it changed and points the Function at it, with one replica
// and the build's fingerprint as its imageDigest, so a rebuild rolls a new revision (ADR-0143). A Workflow step that
// refs the Function is checked against the build's contract file.
func (s *devSession) deliverFunction(op string, inst *devInstance, folder *devFolder, fn *devFunction) error {
	name := fn.fn.Name
	dir, ok := s.bundles[name]
	if !ok {
		d, kept, err := privateBundleDir(op, s.plan.bundleDir, name, fn.build.srcDir)
		if err != nil {
			return err
		}
		if !kept {
			inst.cleanup = append(inst.cleanup, func() { _ = os.RemoveAll(d) })
		}
		s.bundles[name], dir = d, d
	}
	fp, err := fn.build.fingerprint(s.stateDirs)
	if err != nil {
		return fault.Wrapf(err, fault.Internal, op, "fingerprint the build of %s", name)
	}
	if fp != s.seen[name] {
		if derr := deliverBuild(op, fn.build, dir, folder.dir); derr != nil {
			return derr
		}
		s.seen[name] = fp
	}
	fn.fn.Spec.Image = "file://" + filepath.Join(dir, fn.build.entry)
	fn.fn.Spec.ImageDigest = fp
	fn.fn.Spec.Replicas = 1
	fn.fn.Spec.Scaling.MinReplicas = 1
	s.images.set(fn.fn.Spec.Image, fn.build)
	return nil
}

// deliverStep copies st's build to a directory named after its fingerprint and points the step at it: a run compares
// the image reference, so only a new path rolls the step (Decision 7). The previous copy goes once the step's
// Function serves the new one; under --persist the last copy stays.
func (s *devSession) deliverStep(op string, inst *devInstance, folder *devFolder, st *devStep) error {
	prev := s.stepDirs[st.name]
	dir, _, err := s.deliverCopy(op, inst, folder, st.name, st.build, prev, "")
	if err != nil {
		return err
	}
	image := "file://" + filepath.Join(dir, st.build.entry)
	if prev != "" && prev != dir {
		s.oldSteps = append(s.oldSteps, oldStep{fn: st.name, dir: prev, image: image})
	}
	s.stepDirs[st.name] = dir
	st.workflow.Spec.Steps[st.index].Function.Image = image
	s.images.set(image, st.build)
	return nil
}

// deliverJobs delivers the build of each of folder's Jobs and returns those a reload leaves out, since they were added
// after boot. A Job whose build went, as while a build tool writes it again, fails the reload, so the last one keeps
// running: a Job on an Addon's runtime would else run its image.
func (s *devSession) deliverJobs(op string, inst *devInstance, folder *devFolder, logger *slog.Logger) (map[v1.ObjectName]bool, error) {
	skip, built := map[v1.ObjectName]bool{}, map[v1.ObjectName]bool{}
	for _, j := range folder.jobs {
		name := j.job.Name
		built[name] = true
		if !s.bootJobs[name] {
			logger.Warn("restart funcdctl dev to run a Job added after it started", "job", name)
			skip[name] = true
			continue
		}
		if err := s.deliverJob(op, inst, folder, j); err != nil {
			return nil, err
		}
	}
	for _, name := range folder.jobNames() {
		if s.jobDirs[v1.ObjectName(name)] != "" && !built[v1.ObjectName(name)] {
			return nil, fault.NotFoundf(op, "the build of Job %q is gone", name)
		}
	}
	return skip, nil
}

// deliverJob copies j's build as deliverStep copies a step's and points the Job at it, with the build's fingerprint as
// its imageDigest: a save stamps a new revision, and a run that pinned an earlier one keeps that one's copy (ADR-0347
// Decision 2), which for a python build that runs in place is links to its sources. The copies live apart from the
// steps', whose names a Job's may repeat.
func (s *devSession) deliverJob(op string, inst *devInstance, folder *devFolder, j *devJob) error {
	name := j.job.Name
	prev := s.jobDirs[name]
	dir, fp, err := s.deliverCopy(op, inst, folder, name, j.build, prev, jobCopies)
	if err != nil {
		return err
	}
	s.sweepJobs = s.sweepJobs || dir != prev
	s.jobDirs[name] = dir
	j.job.Spec.Image = "file://" + filepath.Join(dir, j.build.entry)
	j.job.Spec.ImageDigest = fp
	s.images.set(j.job.Spec.Image, j.build)
	return nil
}

// jobCopies is the directory of the Jobs' copies in the copies' root.
const jobCopies = "jobs"

// jobCopyFormat is copyName's form: under a --persist-to that holds the developer's own files, nothing else is dev's to
// remove.
var jobCopyFormat = regexp.MustCompile(`^[a-z0-9-]+-[0-9a-f]{16}$`)

// copyName is the name of the directory that holds the copy of name's build at fingerprint fp.
func copyName(name v1.ObjectName, fp string) string {
	return string(name) + "-" + strings.TrimPrefix(fp, "sha256:")[:16]
}

// deliverCopy copies b, name's build, to the directory of its fingerprint in sub of the copies' root, and returns that
// directory and the fingerprint. It copies nothing when prev, name's current copy, is that directory.
func (s *devSession) deliverCopy(op string, inst *devInstance, folder *devFolder, name v1.ObjectName, b devBuild, prev, sub string) (dir, fp string, err error) {
	if s.copyRoot == "" {
		root := s.plan.bundleDir
		if root == "" {
			tmp, terr := os.MkdirTemp("", "funcdctl-dev-copies-")
			if terr != nil {
				return "", "", fault.Wrapf(terr, fault.Internal, op, "create the dir of the builds' copies")
			}
			inst.cleanup = append(inst.cleanup, func() { _ = os.RemoveAll(tmp) })
			root = tmp
		}
		s.copyRoot = root
	}
	if fp, err = b.fingerprint(s.stateDirs); err != nil {
		return "", "", fault.Wrapf(err, fault.Internal, op, "fingerprint the build of %s", name)
	}
	dir = filepath.Join(s.copyRoot, sub, copyName(name, fp))
	if dir == prev {
		return dir, fp, nil
	}
	if merr := os.MkdirAll(dir, 0o700); merr != nil {
		return "", "", fault.Wrapf(merr, fault.Internal, op, "create %s", dir)
	}
	return dir, fp, deliverBuild(op, b, dir, folder.dir)
}

// collectOldSteps removes each old step copy whose step Function now serves its new image (Decision 7).
func (s *devSession) collectOldSteps(ctx context.Context, c *sdk.Client) {
	s.oldSteps = slices.DeleteFunc(s.oldSteps, func(o oldStep) bool {
		obj, err := c.Get(ctx, v1.KindFunction, devNamespace, o.fn)
		if err != nil {
			return false
		}
		fn, ok := obj.(*v1.Function)
		if !ok || fn.Spec.Image != o.image || fn.Status.Phase != v1.PhaseReady || fn.Status.ServingRevision != fn.Status.CurrentRevision {
			return false
		}
		_ = os.RemoveAll(o.dir)
		return true
	})
}

// collectOldJobs removes each copy of a Job's build, an earlier --persist session's included, that is not the Job's current
// one and that no stored Job or Revision names any more: the Job's reconciler keeps a Revision while it is the current one
// or a run that has not ended pins it (ADR-0347 Decision 2).
func (s *devSession) collectOldJobs(ctx context.Context, c *sdk.Client) {
	root := cmp.Or(s.copyRoot, s.plan.bundleDir)
	if !s.sweepJobs || root == "" {
		return
	}
	used := map[string]bool{} // by the copies' names, since a later session may reach root by another path
	for _, dir := range s.jobDirs {
		used[filepath.Base(dir)] = true
	}
	var old []string
	entries, _ := os.ReadDir(filepath.Join(root, jobCopies)) // no directory holds no copy
	for _, e := range entries {
		if !used[e.Name()] && jobCopyFormat.MatchString(e.Name()) {
			old = append(old, e.Name())
		}
	}
	if len(old) == 0 {
		s.sweepJobs = false
		return
	}
	for _, kind := range []v1.Kind{v1.KindJob, v1.KindRevision} {
		objs, err := c.List(ctx, kind, devNamespace)
		if err != nil {
			return
		}
		for _, obj := range objs {
			switch o := obj.(type) {
			case *v1.Job:
				used[filepath.Base(filepath.Dir(o.Spec.Image))] = true
			case *v1.Revision:
				used[filepath.Base(filepath.Dir(o.Spec.Image))] = true
			}
		}
	}
	for _, name := range old {
		if !used[name] {
			_ = os.RemoveAll(filepath.Join(root, jobCopies, name))
		}
	}
}

// deliverBuild puts b's entry and its ADR-0123 contract into bundleDir: links to every file of its directory for a
// python entry that runs in place (its sibling imports resolve), else a copy of the entry with a best-effort link to
// the folder's node_modules. An http Function delivers no contract, and a stale one is removed (ADR-0243 Decision 2).
func deliverBuild(op string, b devBuild, bundleDir, folderDir string) error {
	if b.inPlace {
		if err := linkSources(op, b.srcDir, bundleDir); err != nil {
			return err
		}
	} else {
		data, rerr := os.ReadFile(filepath.Join(b.srcDir, b.entry)) //nolint:gosec // the build of the folder the user runs
		if rerr != nil {
			return fault.Wrapf(rerr, fault.NotFound, op, "read build %q", b.entry)
		}
		dst := filepath.Join(bundleDir, b.entry)
		// A bundle kept across runs (--persist) may hold a link an earlier run made: replace it rather than write
		// through it into the source.
		if fi, lerr := os.Lstat(dst); lerr == nil && fi.Mode()&fs.ModeSymlink != 0 {
			if rerr := os.Remove(dst); rerr != nil {
				return fault.Wrapf(rerr, fault.Internal, op, "replace link %q", dst)
			}
		}
		if werr := os.WriteFile(dst, data, 0o600); werr != nil {
			return fault.Wrapf(werr, fault.Internal, op, "copy the build into its bundle")
		}
		// The link names the folder's node_modules by its absolute path: dev may hold the folder as ".", and a relative
		// link would name itself in the bundle; a kept bundle's earlier link is replaced (ADR-0125: deps come from the
		// author's local node_modules).
		if nm, aerr := filepath.Abs(filepath.Join(folderDir, "node_modules")); aerr == nil && dirExists(nm) {
			link := filepath.Join(bundleDir, "node_modules")
			if fi, lerr := os.Lstat(link); lerr == nil && fi.Mode()&fs.ModeSymlink != 0 {
				_ = os.Remove(link)
			}
			_ = os.Symlink(nm, link)
		}
	}
	contractPath := filepath.Join(bundleDir, devContractFile)
	blob, err := b.contractBlob()
	if err != nil {
		return fault.Wrapf(err, fault.KindOf(err), op, "build the contract of %s", b.name)
	}
	if blob == nil {
		if rerr := os.Remove(contractPath); rerr != nil && !errors.Is(rerr, fs.ErrNotExist) {
			return fault.Wrapf(rerr, fault.Internal, op, "remove contract %q", contractPath)
		}
		return nil
	}
	if werr := os.WriteFile(contractPath, blob, 0o600); werr != nil {
		return fault.Wrapf(werr, fault.Internal, op, "deliver contract to %q", contractPath)
	}
	return nil
}

const (
	// devNamespace is the namespace `funcd.InMemory()` authorizes by default (WithDevAuth(DevToken,
	// "default")), so every synthesized resource lands there.
	devNamespace = "default"
	// devResourceGroup is a fixed resource group for the synthesized dev resources.
	devResourceGroup = "dev"
	// devManagedTag marks an object funcdctl dev synthesized (its value is devManagedBy), so a --persist boot
	// deletes only its own objects that the manifests no longer name, never one the user applied.
	devManagedTag = "managed-by"
	devManagedBy  = "funcdctl-dev"
	// devContractFile is the ADR-0123 delivered-contract dotfile `funcdctl dev` writes into the bundle
	// dir (the working tree). The Function reconciler probes the bundle root for it, and the gateway checks
	// each call against it (ADR-0303), so the manifest's contract holds with no push.
	devContractFile = ".funcd-contract.json"
	// devS3Master is the FIXED dev S3 master secret the S3 frontend (ADR-0085) derives per-function
	// keypairs from in `funcdctl dev` (Decision 6). Like DevToken, it is a well-known, non-secret dev
	// constant — NEVER a production identity — so the printed dev creds are stable and reproducible
	// across restarts. The author uses the derived keypair to `aws s3 ls` the same substrate the
	// function writes through.
	devS3Master = "funcd-dev-s3-master-do-not-use-in-production" //nolint:gosec // a documented dev-only constant, not a credential
	// devS3Region is the region the S3 frontend serves under (ADR-0085 backend region); the aws CLI /
	// SDK needs AWS_REGION set for SigV4 even against a local endpoint.
	devS3Region = "us-east-1"
	// devPersistDir is the default `--persist-to` directory (gitignored). Per-service subdirs
	// (metastore, kv, blob, lake, sql, volumes, bundles: resolvePersistPlan) live under it (Decision 7).
	devPersistDir = ".funcd-dev"
	// devReloadPoll is how often `funcdctl dev` checks each handler source for an edit (hot-reload).
	devReloadPoll = 300 * time.Millisecond
)

// printBanner prints a formatted list of every service `funcdctl dev` exposes (Decision 6): the gateway (invoke
// functions), its URLs on a LAN address under --lan (ADR-0361), the S3 endpoint (inspect blob) + the dev keypair, the
// embedded lake engine when a lake is bound, and the loaded workflow — closing with the note of the other addresses
// and the LAN warning while the gateway listens off loopback, and the honest fidelity note that egress is NOT isolated
// in dev (scenario: dev-egress-not-isolated).
func (a *cli) printBanner(inst *devInstance) error {
	// The renderer is bound to a.out, so lipgloss auto-disables color when output is piped or captured
	// (a non-TTY writer → plain text) and colors it on a real terminal.
	r := lipgloss.NewRenderer(a.out)
	p := palette()
	accent, link, okc, dim, warn := p.accent, p.link, p.ok, p.dim, p.warn

	titleS := r.NewStyle().Bold(true).Foreground(accent)
	subS := r.NewStyle().Foreground(dim)
	headerS := r.NewStyle().Bold(true).Foreground(accent)
	nameS := r.NewStyle().Foreground(okc).Width(9)
	// The URL column fits the longest service URL, so an address --lan gives never wraps.
	gateway := inst.shownGatewayURL()
	urlWidth := 26
	for _, u := range []string{gateway, inst.controlURL, inst.s3Endpoint} {
		urlWidth = max(urlWidth, len(u)+1)
	}
	svcURLS := r.NewStyle().Foreground(link).Width(urlWidth)
	urlS := r.NewStyle().Foreground(link)
	descS := r.NewStyle().Foreground(dim)
	warnS := r.NewStyle().Foreground(warn).Bold(true)
	keyS := r.NewStyle().Foreground(dim)
	boxS := r.NewStyle().Border(lipgloss.RoundedBorder()).BorderForeground(accent).Padding(1, 3)

	svc := func(n, u, d string) string {
		return nameS.Render(n) + " " + svcURLS.Render(u) + " " + descS.Render(d)
	}

	serving := "serving on localhost"
	if inst.offLoopback {
		serving += " and " + inst.lanTitle()
	}
	lines := []string{
		titleS.Render("● funcd dev") + subS.Render("   "+serving+" · Ctrl-C to stop"),
		"",
		headerS.Render("SERVICES"),
		svc("gateway", gateway, "invoke functions"),
	}
	lines = append(lines,
		svc("control", inst.controlURL, "apply · workflow run — funcdctl --server <url> --token "+funcd.DevToken),
		svc("s3", inst.s3Endpoint, "inspect blob · aws s3 ls s3://<bucket>/"),
	)
	if len(inst.lakes) > 0 {
		lines = append(lines, svc("lake", "embedded duckdb+quack",
			"serves: "+strings.Join(inst.lakes, ", ")+" · DuckLake over blob"))
	}
	if inst.live != nil {
		lines = append(lines, nameS.Render("reload")+" "+urlS.Render(inst.live.url())+" "+descS.Render("Site pages reload on a Site change"))
	}

	if inst.app != nil {
		lines = append(lines, "", headerS.Render("APP")+subS.Render("   "+string(inst.app.Name)+" · "+inst.appRevision()))
		for _, e := range inst.appEndpoints() {
			lines = append(lines, nameS.Render(e[0])+" "+urlS.Render(e[1]))
		}
	} else if len(inst.functions) > 0 {
		lines = append(lines, "", headerS.Render("FUNCTIONS"))
		for _, fn := range inst.functions {
			lines = append(lines, descS.Render("POST")+"  "+urlS.Render(gateway+"/function/"+fn))
		}
	}

	if len(inst.jobs) > 0 {
		lines = append(lines, "", headerS.Render("JOBS"))
		for _, job := range inst.jobs {
			lines = append(lines, urlS.Render(job)+subS.Render("   funcdctl job run "+job+" starts a run"))
		}
	}

	if inst.commands != nil {
		lines = append(lines, "", headerS.Render("WATCH")+subS.Render("   each command's output goes to its log file"))
		for _, e := range inst.commands.entries {
			lines = append(lines, nameS.Render(e.Name)+" "+descS.Render(inst.commands.logs[e.Name]))
		}
	}

	if len(inst.workflows) > 0 {
		// A run is triggered by a WorkflowRun (the surface a Sensor or `funcdctl workflow run` uses); the image steps
		// run from their builds through the workflow materializer (ADR-0247 Decision 7).
		lines = append(lines, "", headerS.Render("WORKFLOWS"))
		for _, wf := range inst.workflows {
			lines = append(lines, urlS.Render(wf)+subS.Render("   apply a WorkflowRun to trigger"))
		}
	}

	// The S3 frontend (ADR-0080/0085): the same surface a function writes blob through, exposed so the
	// author inspects artifacts with prod tools. The creds are the dev function's derived keypair.
	lines = append(lines, "", headerS.Render("S3 CREDENTIALS")+subS.Render("   export to use aws / duckdb against the endpoint"))
	for _, kv := range [][2]string{
		{"AWS_ACCESS_KEY_ID", inst.s3AccessKey},
		{"AWS_SECRET_ACCESS_KEY", inst.s3SecretKey},
		{"AWS_REGION", inst.s3Region},
		{"AWS_ENDPOINT_URL_S3", inst.s3Endpoint},
	} {
		lines = append(lines, keyS.Render("export "+kv[0]+"=")+kv[1])
	}

	lines = append(lines, "")
	if note := inst.lanNote(); note != "" {
		lines = append(lines, descS.Render(note))
	}
	if inst.offLoopback {
		lines = append(lines, warnS.Render(devLANWarning))
	}
	lines = append(lines, warnS.Render("⚠ egress is NOT isolated in dev — this is not where you validate confidentiality"))

	content := lipgloss.JoinVertical(lipgloss.Left, lines...)
	return a.writef("\n%s\n\n", boxS.Render(content))
}

// devLogStyler renders a streamed function log line compactly and in color: a dim timestamp, the
// function name in yellow, the severity in a level color (INFO blue, WARN yellow, ERROR/FATAL red,
// DEBUG/TRACE dim), the body, then sorted structured attrs dim. Built ONCE per dev session (the
// renderer's terminal detection isn't repeated per line); lipgloss auto-plains a non-TTY writer. Styles
// are inline so a value wider than its column pads instead of wrapping: one record stays one line.
type devLogStyler struct {
	timeS, funcS, bodyS, attrS, defS lipgloss.Style
	sev                              map[string]lipgloss.Style
	// loc is the zone every line's time shows in: a structured record's time is UTC and a plain line's local (#1134).
	loc *time.Location
}

func newDevLogStyler(w io.Writer) *devLogStyler {
	r := lipgloss.NewRenderer(w)
	c := func(code string) lipgloss.Style { return r.NewStyle().Inline(true).Foreground(lipgloss.Color(code)) }
	return &devLogStyler{
		timeS: c("240"),          // dim gray
		funcS: c("11").Width(12), // yellow, padded to align bodies
		bodyS: r.NewStyle(),      // default fg
		attrS: c("240"),          // dim
		defS:  c("7").Width(5),   // unknown severity
		sev: map[string]lipgloss.Style{
			"TRACE": c("240").Width(5),
			"DEBUG": c("245").Width(5),
			"INFO":  c("12").Width(5), // blue
			"WARN":  c("11").Width(5), // yellow
			"ERROR": c("9").Width(5),  // red
			"FATAL": c("9").Bold(true).Width(5),
		},
		loc: time.Local,
	}
}

// format renders one log line (no trailing newline).
func (s *devLogStyler) format(l funcd.LogLine) string {
	sev := termSafe(l.Severity)
	if sev == "" {
		sev = "INFO"
	}
	sevS, ok := s.sev[sev]
	if !ok {
		sevS = s.defS
	}
	var attrs strings.Builder
	if len(l.Attrs) > 0 {
		keys := make([]string, 0, len(l.Attrs))
		for k := range l.Attrs {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		for _, k := range keys {
			fmt.Fprintf(&attrs, " %s=%s", termSafe(k), termSafe(l.Attrs[k]))
		}
	}
	return fmt.Sprintf("  %s  %s %s  %s%s",
		s.timeS.Render(l.Time.In(s.loc).Format("15:04:05")),
		s.funcS.Render(l.Function),
		sevS.Render(sev),
		s.bodyS.Render(termSafe(l.Body)),
		s.attrS.Render(attrs.String()),
	)
}

// devInstance is a running `funcdctl dev` platform + the seams a test (or the command) drives it by.
type devInstance struct {
	platform   *funcd.Platform
	client     *sdk.Client
	server     devFileServer // the edge sign-in's public scheme and port, for the banner's hosts
	gatewayURL string        // the data-plane base URL functions are invoked at (POST <url>/function/<name>)
	// networkURLs are the gateway's base URLs on the LAN addresses found at start, the default route's first: the
	// banner's lines name the first and its note the rest. offLoopback says the gateway listens off loopback, which the
	// banner's title and warning name (ADR-0361).
	networkURLs []string
	offLoopback bool
	controlURL  string   // the control-plane base URL (funcdctl --server: apply, workflow run)
	functions   []string // the Functions dev runs: each Function, then each Workflow image step's
	jobs        []string // the folder's Jobs
	workflows   []string // the folder's Workflows
	lakes       []string // the Lakes the embedded duckdb+quack engine serves; nil if none
	images      *devImages
	// artifactDir, when set, runs the parts from the OCI images dev pushed, pulled into it (App mode, ADR-0253).
	artifactDir string
	// app is the App dev deployed (App mode); the banner names it, its Routes and its Sites instead of the Functions.
	app *v1.App
	// s3Name is the name the S3 keypair is derived over; "" derives it over devS3Principal.
	s3Name string
	// S3 frontend (ADR-0080/0085, Decision 6): the endpoint + the dev function's derived keypair. The
	// author (or a test) points an S3 client at s3Endpoint with these creds to inspect blob artifacts.
	s3Endpoint  string
	s3AccessKey string
	s3SecretKey string
	s3Region    string
	// Durable drivers (ADR-0125 Decision 7): non-nil only under --persist / a file:// backend. Exposed
	// so a restart test can write + read state directly; the platform owns + Closes them on Shutdown.
	kv        kvstore.KV
	blob      blob.Bucket
	runErr    chan error
	watchDone chan struct{} // closed when the hot-reload watcher has returned
	// commands are the watch commands dev supervises and live serves Site live reload (ADR-0255), each nil when off;
	// the banner names them, and the cleanups stop them.
	commands *devCommands
	live     *devLiveReload
	logger   *slog.Logger // funcdctl dev's own warnings, in the daemon's text form over the cli's out (ADR-0197)
	cleanup  []func()
	// addons is the runtime the add-on engines run on (ADR-0334), which the cleanups stop.
	addons devAddonRuntime
}

// stop cancels nothing itself (the caller owns the ctx passed to startDev); it waits for the platform's
// Run to return and runs every registered cleanup (shim temp dir, the delivered contract dotfile).
func (d *devInstance) stop() error {
	var runErr error
	if d.runErr != nil {
		runErr = <-d.runErr
	}
	if d.watchDone != nil {
		<-d.watchDone
	}
	d.unwind(0)
	return runErr
}

// unwind runs the cleanups registered from index mark on, newest first, and drops them.
func (d *devInstance) unwind(mark int) {
	for i := len(d.cleanup) - 1; i >= mark; i-- {
		d.cleanup[i]()
	}
	d.cleanup = d.cleanup[:mark]
}

// devS3PortAttempts bounds how many S3 ports startPlatform picks before it gives up (#627).
const devS3PortAttempts = 3

// startPlatform builds and runs the embedded platform and waits until its S3 frontend serves; it returns the cancel of
// the platform's Run. The gateway binds its own listener only when the platform runs (versitygw cannot take an open
// one), so a port picked for it (--s3port 0) can be taken by another process in between: that attempt is stopped and
// unwound, and the platform starts again on a fresh port (#627). A fixed --s3port is never replaced.
func (a *cli) startPlatform(ctx context.Context, op string, folder *devFolder, plan persistPlan, cfg devConfig, inst *devInstance) (context.CancelFunc, error) {
	for attempt := 1; ; attempt++ {
		mark := len(inst.cleanup)
		opts, oerr := a.devPlatformOptions(ctx, op, folder, plan, cfg, inst)
		if oerr != nil {
			return nil, oerr
		}
		p, nerr := funcd.New(opts...)
		// New owns the durable drivers from here: a failed New has closed them, a platform closes them on Shutdown.
		if nerr != nil {
			return nil, nerr
		}
		inst.platform = p
		inst.setGatewayURLs(p.DataPlaneAddr(), cfg.findLAN)
		inst.controlURL = "http://" + p.Addr()

		runCtx, cancelRun := context.WithCancel(ctx)
		go func() { inst.runErr <- p.Run(runCtx) }()
		serr := p.WaitS3Gateway(runCtx)
		if serr == nil {
			return cancelRun, nil
		}
		cancelRun()
		<-inst.runErr
		if cfg.s3port != 0 || attempt == devS3PortAttempts || !errors.Is(serr, syscall.EADDRINUSE) {
			return nil, fault.Wrapf(serr, fault.KindOf(serr), op, "serve the S3 frontend on %s", inst.s3Endpoint)
		}
		inst.unwind(mark)
	}
}

// devPlatformOptions builds the embedded platform's options: the extracted shims, the lake dev engine, the
// function log stream, the fixed listen ports, the durable/ephemeral drivers and the S3 frontend. It registers
// each cleanup on inst and closes the durable drivers itself when it fails after opening them; funcd.New owns them
// once it is called.
func (a *cli) devPlatformOptions(ctx context.Context, op string, folder *devFolder, plan persistPlan, cfg devConfig, inst *devInstance) ([]funcd.Option, error) {
	var needPython, needNode bool
	for _, b := range folder.builds() {
		if strings.HasPrefix(string(b.contract.Runtime), "python") {
			needPython = true
		} else {
			needNode = true
		}
	}
	// Under --containers the workers of funcd's own runtimes run from funcdctl's images: dev looks up no interpreter
	// and extracts no shim (ADR-0359 Decision 2).
	var shimOpts []funcd.Option
	if !cfg.containers {
		so, shimCleanup, sherr := devShimOptions(ctx, op, needPython, needNode)
		if sherr != nil {
			return nil, sherr
		}
		shimOpts = so
		inst.cleanup = append(inst.cleanup, shimCleanup)
	}

	// The process driver and the lake engine save what they start in the state dir and reap what a crashed run
	// left there before anything starts (ADR-0167).
	stateDir, sderr := devStateDir(cfg, folder.dir)
	if sderr != nil {
		return nil, sderr
	}
	rt, rerr := process.Open(ctx, stateDir, 0, inst.logger)
	if rerr != nil {
		return nil, fault.Wrapf(rerr, fault.KindOf(rerr), op, "open the process runtime in %s", stateDir)
	}
	inst.cleanup = append(inst.cleanup, func() { _ = rt.Close() })
	addonOpts, images, aerr := devAddonOptions(ctx, stateDir, cfg, inst, a.writef)
	if aerr != nil {
		return nil, aerr
	}
	// A worker on an Addon's runtime runs on dev's container engine, every other on the process driver (ADR-0346
	// Decision 3).
	workers := fnruntime.Pair(rt, images)

	opts := []funcd.Option{
		funcd.InMemory(),
		funcd.WithRuntime(workers),
		funcd.WithMaterializer(devMaterializer{builds: function.NewFileMaterializer(),
			pulled: artifact.NewOrasMaterializer(devArtifacts(stateDir), v1.HostPlatform())}),
		// A step's file:// copy carries no OCI artifact for the production resolvers to inspect: its runtime and its
		// contract come from its build's contract file (ADR-0247 Decision 7), so the F65 gate checks the Workflow's edges
		// and when conditions as on a platform (ADR-0098).
		funcd.WithWorkflowContractResolver(inst.images),
		funcd.WithWorkflowRuntimeResolver(inst.images),
	}
	if inst.artifactDir != "" {
		// An App's parts are OCI images in dev's layout, pulled and resolved as a deploy pulls them (ADR-0253).
		opts = []funcd.Option{
			funcd.InMemory(),
			funcd.WithRuntime(workers),
			funcd.WithMaterializer(artifact.NewOrasMaterializer(inst.artifactDir, v1.HostPlatform())),
		}
	}
	// The admin token registers Addons (ADR-0334 Decision 5); the add-on engines run on the developer's container engine.
	opts = append(opts, funcd.WithDevAdminToken())
	opts = append(opts, addonOpts...)
	if cfg.addonImages != nil {
		opts = append(opts, funcd.WithAddonImages(cfg.addonImages))
	}
	// Dev's cadences in both modes (ADR-0254 Decision 4): a saved build, an upload and a log line show within about a
	// second.
	opts = append(opts,
		funcd.WithPacing(funcd.Pacing{HandOutSettle: cfg.pace.handOutSettle}),
		funcd.WithBlobPollInterval(cfg.pace.blobPollInterval),
		funcd.WithFunclog(cfg.pace.segmentMaxAge, 0),
	)
	// Behind a proxy that terminates TLS, the edge's sign-in uses the address browsers see (ADR-0254 Decision 4).
	inst.server = cfg.server
	opts = append(opts, funcd.WithEdgePublicScheme(cmp.Or(cfg.server.EdgePublicScheme, "http")), funcd.WithEdgePublicPort(cfg.server.EdgePublicPort))
	opts = append(opts, cfg.platform...)
	catOpts, caterr := devLakeOptions(plan, stateDir, folder, inst)
	if caterr != nil {
		return nil, caterr
	}
	opts = append(opts, catOpts...)
	sqlOpts, sqlerr := devSQLOptions(plan, stateDir, inst)
	if sqlerr != nil {
		return nil, sqlerr
	}
	opts = append(opts, sqlOpts...)
	volOpts, volerr := devVolumeOptions(plan, cfg.pace.volumeMeasure, inst)
	if volerr != nil {
		return nil, volerr
	}
	opts = append(opts, volOpts...)

	// Stream function logs to the terminal in real time (Decision 6, dev UX): tee every captured log
	// line to the printer. A mutex keeps concurrent functions' lines from interleaving.
	logStyler := newDevLogStyler(a.out)
	var logMu sync.Mutex
	opts = append(opts, funcd.WithLogObserver(func(l funcd.LogLine) {
		logMu.Lock()
		defer logMu.Unlock()
		_ = a.writef("%s\n", logStyler.format(l))
	}))

	// Fixed listen ports for reproducible URLs (--gport / --s3port / --cport); 0 keeps the ephemeral free
	// port. These override InMemory()'s 127.0.0.1:0 (control plane + data plane); the S3 port is applied in
	// devS3Options. --lan moves only the gateway off loopback (ADR-0361 Decision 2).
	if perr := checkFixedPorts(op, cfg); perr != nil {
		return nil, perr
	}
	if cfg.gport != 0 || cfg.lan != "" {
		opts = append(opts, funcd.WithDataPlaneAddr(gatewayListen(cfg.lan, cfg.gport)))
	}
	if cfg.cport != 0 {
		opts = append(opts, funcd.WithListenAddr(fmt.Sprintf("127.0.0.1:%d", cfg.cport)))
	}
	// Durable-local drivers (ADR-0125 Decision 7): under --persist the memory store/KV/blob are swapped for Badger +
	// fileblob under per-service subdirs. The platform takes ownership + Closes them on Shutdown; they are closed here
	// only if the options fail BEFORE funcd.New takes ownership.
	persistOpts, kv, bkt, closeDurable, derr := buildPersistDrivers(op, plan)
	if derr != nil {
		return nil, derr
	}
	opts = append(opts, persistOpts...)
	inst.kv, inst.blob = kv, bkt

	// S3 frontend (ADR-0080/0085, Decision 6): expose the blob substrate over the S3 protocol on a free
	// node-private port. The printed creds are the FIRST function's derived keypair (representative).
	s3Kind, s3Identity := v1.KindFunction, inst.s3Name
	if s3Identity == "" {
		s3Kind, s3Identity = devS3Principal(inst.functions, inst.jobs)
	}
	s3Cleanup, s3err := devS3Options(op, &opts, s3Kind, s3Identity, cfg, inst)
	if s3err != nil {
		if closeDurable != nil {
			closeDurable()
		}
		return nil, s3err
	}
	inst.cleanup = append(inst.cleanup, s3Cleanup)
	return append(opts, shimOpts...), nil
}

// devLakeOptions wires the lake dev engine (ADR-0125 Decision 5): the process-mode DuckDB+Quack engine driver
// (internal/lake/devengine) becomes the Lake add-on-provider runtime, running the go:embed'd engine as a host
// subprocess (no container, no cgo), whether or not the folder holds a Lake at start, so a Lake a reload adds is
// served too (#1409). A dev binary built WITHOUT the engine reports lake-unavailable at reconcile time, not here, so
// `funcdctl dev` still boots. It records the lakes served at start and registers each cleanup on inst.
func devLakeOptions(plan persistPlan, stateDir string, folder *devFolder, inst *devInstance) ([]funcd.Option, error) {
	inst.lakes = folder.lakeNames()
	// Under --persist, the DuckLake catalog lives in a durable per-provider dir (mirroring the
	// metastore) so a dev restart reopens it; ephemeral otherwise.
	catOpts := []devengine.Option{devengine.WithStateDir(stateDir)}
	if plan.lakeDir != "" {
		catOpts = append(catOpts, devengine.WithLakeDir(plan.lakeDir))
	}
	catEngine, err := devengine.New(inst.logger, catOpts...)
	if err != nil {
		return nil, fault.Wrapf(err, fault.KindOf(err), "funcdctl dev", "start the lake engine runtime in %s", stateDir)
	}
	opts := []funcd.Option{funcd.WithLakeProviderRuntime(catEngine)}
	inst.cleanup = append(inst.cleanup, catEngine.StopAll)

	// A lake CONSUMER handler runs its own duckdb (from the dev venv) and must LOAD the curated
	// quack/ducklake extensions — in prod those ride the bundle's duckdb-ext (ADR-0089), absent when
	// running from source. Extract the embedded engine's extensions once, when the folder holds a Lake or a Function or Job
	// binds one at start (ADR-0130 Decision 2), and point consumers at them via DUCKDB_EXTENSION_DIRECTORY (ADR-0125
	// dev-lake-query). A placeholder build (no engine) skips it — the same not-bundled path the provider engine reports
	// at reconcile time.
	if (len(inst.lakes) > 0 || folder.bindsLake()) && embedengine.Bundled() {
		if extRoot, xerr := os.MkdirTemp("", "funcd-dev-duckdb-ext-*"); xerr == nil {
			if paths, perr := embedengine.Extract(extRoot); perr == nil {
				opts = append(opts, funcd.WithLakeExtensionDir(paths.ExtensionDir))
				inst.cleanup = append(inst.cleanup, func() { _ = os.RemoveAll(extRoot) })
			} else {
				_ = os.RemoveAll(extRoot)
				inst.logger.Warn("could not extract lake extensions for consumers", "err", perr)
			}
		}
	}
	return opts, nil
}

// devSQLOptions runs the SQL databases on the dev engine (ADR-0237 Decision 2) when the build embeds one, so a database
// a reload adds is served too: the embedded rqlited as a host subprocess per database, its data under
// <persist-to>/sql with --persist, else in a temporary root, and its processes saved in the state dir for the reap
// after a crash. bootDev has already refused a binding this build cannot serve.
func devSQLOptions(plan persistPlan, stateDir string, inst *devInstance) ([]funcd.Option, error) {
	if !sqlembedengine.Bundled() {
		return nil, nil
	}
	eng, err := sqldevengine.New(inst.logger, sqldevengine.WithStateDir(stateDir), sqldevengine.WithDataDir(plan.sqlDir))
	if err != nil {
		return nil, fault.Wrapf(err, fault.KindOf(err), "funcdctl dev", "start the SQL engine runtime in %s", stateDir)
	}
	inst.cleanup = append(inst.cleanup, eng.StopAll)
	return []funcd.Option{funcd.WithSQLProviderRuntime(eng)}, nil
}

// devVolumeOptions turns the Functions' volumes on in dev (ADR-0262 Decision 10): each volume is a plain directory, under
// --persist's root or a temporary one removed on exit, measured every interval and warned about past its size, since
// dev runs as the developer and mounts nothing.
func devVolumeOptions(plan persistPlan, interval time.Duration, inst *devInstance) ([]funcd.Option, error) {
	root, ephemeral := plan.volumeDir, plan.volumeDir == ""
	if ephemeral {
		dir, err := os.MkdirTemp("", "funcd-dev-volumes-")
		if err != nil {
			return nil, fault.Wrapf(err, fault.Internal, "funcdctl dev", "create the temporary volume root")
		}
		inst.cleanup = append(inst.cleanup, func() { _ = os.RemoveAll(dir) })
		root = dir
	}
	return []funcd.Option{funcd.WithFunctionVolumes(volume.Options{Root: root, Limiter: volume.MeasureOnly(), MeasureInterval: interval}, ephemeral)}, nil
}

// checkFixedPorts refuses two equal fixed listen ports (--gport / --s3port / --cport; 0 is the ephemeral free
// port). The ports are checked in a fixed order so the error is stable.
func checkFixedPorts(op string, cfg devConfig) error {
	fixedPorts := []struct {
		name string
		port int
	}{{"--gport", cfg.gport}, {"--s3port", cfg.s3port}, {"--cport", cfg.cport}}
	seenPort := map[int]string{}
	for _, fp := range fixedPorts {
		if fp.port == 0 {
			continue
		}
		if other, dup := seenPort[fp.port]; dup {
			return fault.Invalidf(op, "%s and %s must be different ports (both %d)", other, fp.name, fp.port)
		}
		seenPort[fp.port] = fp.name
	}
	return nil
}

// pruneStale deletes each object an earlier --persist session applied that desired no longer holds, as a reload prunes
// them (ADR-0247 Decision 8: the folder is the session's desired state), and returns the ones that stay.
// Only an object carrying devManagedTag is the session's, so an object the user applied is never deleted. The
// kinds are listed in apply order, so a Workflow goes before its Functions, a Job before the Functions it links to and a
// Function before what it binds. The Addons and the objects of their kinds are listed and deleted with admin (ADR-0334 Decision 5).
func pruneStale(ctx context.Context, c, admin *sdk.Client, desired []v1.Object, logger *slog.Logger) ([]v1.Object, error) {
	addons, err := admin.List(ctx, v1.KindAddon, "")
	if err != nil {
		return nil, err
	}
	var addonKinds []v1.Kind
	for _, a := range addons {
		if ad, ok := a.(*v1.Addon); ok && ad.Spec.Kind() != "" {
			addonKinds = append(addonKinds, v1.Kind(ad.Spec.Kind()))
		}
	}
	prev := devManaged(addons)
	for _, kind := range slices.Concat([]v1.Kind{
		v1.KindKVStore, v1.KindBucket, v1.KindSQLDatabase, v1.KindSecret, v1.KindLake, v1.KindConfigMap,
	}, addonKinds, []v1.Kind{
		v1.KindRole, v1.KindRolesAssignment, v1.KindPolicy, v1.KindEgressPolicy, v1.KindFunction, v1.KindJob, v1.KindWorkflow,
		v1.KindRoute, v1.KindEventSource, v1.KindSensor, v1.KindSite, v1.KindJobRun,
	}) {
		lister := c
		if slices.Contains(addonKinds, kind) {
			lister = admin
		}
		objs, err := lister.List(ctx, kind, devNamespace)
		if err != nil {
			return nil, err
		}
		prev = append(prev, devManaged(objs)...)
	}
	kept := pruneRemoved(ctx, c, admin, prev, desired, true, logger)
	return kept[len(desired):], nil
}

// devManaged are the objects of objs that dev applied, the ones carrying devManagedTag.
func devManaged(objs []v1.Object) []v1.Object {
	var out []v1.Object
	for _, o := range objs {
		if o.GetObjectMeta().Tags[devManagedTag] == devManagedBy {
			out = append(out, o)
		}
	}
	return out
}

// devS3Options enables the ADR-0080/0085 S3 frontend (Decision 6): it reserves a free node-private port,
// writes the FIXED dev master secret to a temp file the gateway reads, appends WithS3Gateway to opts, and
// records the dev function's derived keypair on inst for the banner + tests. The temp master is removed by
// the returned cleanup (registered on stop). Enabled for every `funcdctl dev` run — a non-blob function
// simply gets no keypair injected, and the listener is harmless.
func devS3Options(op string, opts *[]funcd.Option, kind v1.Kind, name string, cfg devConfig, inst *devInstance) (cleanup func(), err error) {
	addr := fmt.Sprintf("127.0.0.1:%d", cfg.s3port)
	if cfg.s3port == 0 {
		pick := cfg.pickS3Addr
		if pick == nil {
			pick = freeLocalAddr
		}
		a, aerr := pick()
		if aerr != nil {
			return nil, fault.Wrapf(aerr, fault.Internal, op, "reserve S3 frontend port")
		}
		addr = a
	}
	f, cerr := os.CreateTemp("", "funcdctl-dev-s3-master-*")
	if cerr != nil {
		return nil, fault.Wrapf(cerr, fault.Internal, op, "create S3 master temp file")
	}
	masterPath := f.Name()
	cleanup = func() { _ = os.Remove(masterPath) }
	if _, werr := f.WriteString(devS3Master); werr != nil {
		_ = f.Close()
		cleanup()
		return nil, fault.Wrapf(werr, fault.Internal, op, "write S3 master secret")
	}
	if closeErr := f.Close(); closeErr != nil {
		cleanup()
		return nil, fault.Wrapf(closeErr, fault.Internal, op, "close S3 master file")
	}

	endpoint := "http://" + addr
	*opts = append(*opts, funcd.WithS3Gateway(addr, endpoint, 0, masterPath, ""))
	kp := s3gateway.DeriveKeypair([]byte(devS3Master), kind, devNamespace, name)
	inst.s3Endpoint = endpoint
	inst.s3AccessKey = kp.AccessKey
	inst.s3SecretKey = kp.SecretKey
	inst.s3Region = devS3Region
	return cleanup, nil
}

// freeLocalAddr reserves an ephemeral node-private TCP address by binding :0 and releasing it — the
// s3gateway binds its own listener at Run and only reports the configured address, so `funcdctl dev`
// picks a concrete free port up front. Another process can take it before the gateway binds it, and
// then startPlatform starts again on a fresh port (#627). Loopback only.
func freeLocalAddr() (string, error) {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return "", err
	}
	addr := l.Addr().String()
	return addr, l.Close()
}

// persistPlan is the resolved durable-driver layout (ADR-0125 Decision 7): an empty dir for a kind means
// "keep the ephemeral memory driver". Dirs are absolute, per-service subdirs of the persist root.
type persistPlan struct {
	storeDir  string // durable metastore (Badger); "" ⇒ memory
	kvDir     string // durable function KV (Badger); "" ⇒ memory
	blobDir   string // durable blob (fileblob); "" ⇒ mem://
	lakeDir   string // durable DuckLake catalog root (devengine); "" ⇒ ephemeral temp
	sqlDir    string // durable SQL engines' data root (ADR-0237); "" ⇒ ephemeral temp
	volumeDir string // durable Function volumes' root (ADR-0262); "" ⇒ ephemeral temp
	bundleDir string // isolated functions' bundles, the same path on every run (#1053); "" ⇒ a temp dir per run
	rootDir   string // the persist root itself, which holds devSecretsKeyFile
}

// watchSkips are the dirs the hot-reload watcher never walks, since the session writes them while it runs: the durable
// state, the isolated bundles, processDir and the artifacts dev pulls.
func (p persistPlan) watchSkips(processDir string) []string {
	return []string{p.storeDir, p.kvDir, p.blobDir, p.lakeDir, p.sqlDir, p.bundleDir, processDir, devArtifacts(processDir)}
}

// devStateDir is where `funcdctl dev` saves the workers and lake engines it starts (ADR-0167): <persist-to>/process
// under --persist; otherwise there is no data dir, so a per-project dir in the user cache dir, named by the first 16
// hex digits of the sha256 of the absolute project dir.
func devStateDir(cfg devConfig, projectDir string) (string, error) {
	const op = "funcdctl dev"
	if cfg.persist {
		root := cfg.persistTo
		if root == "" {
			root = devPersistDir
		}
		abs, err := filepath.Abs(root)
		if err != nil {
			return "", fault.Wrapf(err, fault.Internal, op, "resolve persist dir %q", root)
		}
		return filepath.Join(abs, "process"), nil
	}
	cache := cfg.cacheDir
	if cache == "" {
		var err error
		if cache, err = os.UserCacheDir(); err != nil {
			return "", fault.Wrapf(err, fault.Internal, op, "locate the user cache dir")
		}
	}
	abs, err := filepath.Abs(projectDir)
	if err != nil {
		return "", fault.Wrapf(err, fault.Internal, op, "resolve project dir %q", projectDir)
	}
	sum := sha256.Sum256([]byte(abs))
	return filepath.Join(cache, "funcd", "dev", hex.EncodeToString(sum[:])[:16], "process"), nil
}

// resolvePersistPlan computes the durable-driver layout from the flags (ADR-0125 Decision 7): under --persist every
// service gets a subdir of the persist root, else every one stays in memory. Pure + side-effect-free (no dirs
// created), so it is unit-testable.
func resolvePersistPlan(cfg devConfig) (persistPlan, error) {
	const op = "funcdctl dev"
	if !cfg.persist {
		return persistPlan{}, nil
	}
	root := cfg.persistTo
	if root == "" {
		root = devPersistDir
	}
	absRoot, err := filepath.Abs(root)
	if err != nil {
		return persistPlan{}, fault.Wrapf(err, fault.Internal, op, "resolve persist dir %q", root)
	}
	return persistPlan{
		storeDir:  filepath.Join(absRoot, "metastore"),
		kvDir:     filepath.Join(absRoot, "kv"),
		blobDir:   filepath.Join(absRoot, "blob"),
		lakeDir:   filepath.Join(absRoot, "lake"),
		sqlDir:    filepath.Join(absRoot, "sql"),
		volumeDir: filepath.Join(absRoot, "volumes"),
		bundleDir: filepath.Join(absRoot, "bundles"),
		rootDir:   absRoot,
	}, nil
}

// devSecretsKeyFile is the key that dev seals the values of Secrets of type Store with, in the persist root.
const devSecretsKeyFile = "secrets.key"

// devSecretsKey is the key of the persist root dir: 32 random bytes written there once, at mode 0600, so the values an
// earlier dev kept still open (ADR-0379 Decision 13).
func devSecretsKey(dir string) ([]byte, error) {
	const op = "funcdctl dev"
	path := filepath.Join(dir, devSecretsKeyFile)
	key, err := os.ReadFile(path) //nolint:gosec // dev's own state dir
	switch {
	case errors.Is(err, fs.ErrNotExist):
		key = make([]byte, 32)
		_, _ = rand.Read(key) // never fails: crypto/rand.Read always fills key
		if err := (durable.Disk{}).WriteFile(dir, devSecretsKeyFile, key, 0o600); err != nil {
			return nil, fault.Wrapf(err, fault.Internal, op, "write the key of the Stores' values at %q", path)
		}
	case err != nil:
		return nil, fault.Wrapf(err, fault.Internal, op, "read the key of the Stores' values at %q", path)
	case len(key) != 32:
		return nil, fault.Invalidf(op, "%q holds %d bytes, not a key of 32: restore it, or delete the persist directory to start over", path, len(key))
	}
	return key, nil
}

// buildPersistDrivers opens the durable drivers plan calls for and returns the funcd options that inject them,
// the KV + blob handles (for a restart test to drive directly), and a closer that releases every opened driver —
// invoked by the caller ONLY when the boot fails before funcd.New takes ownership (the platform Closes them on
// Shutdown otherwise). A plan with all-memory kinds is a no-op.
func buildPersistDrivers(op string, plan persistPlan) (opts []funcd.Option, kv kvstore.KV, bkt blob.Bucket, closeAll func(), err error) {
	var closers []func() error
	closeAll = func() {
		for i := len(closers) - 1; i >= 0; i-- {
			_ = closers[i]()
		}
	}
	fail := func(e error) (nilOpts []funcd.Option, nilKV kvstore.KV, nilB blob.Bucket, nilClose func(), retErr error) {
		closeAll()
		return nil, nil, nil, nil, e
	}

	if plan.storeDir != "" {
		if merr := os.MkdirAll(plan.storeDir, 0o700); merr != nil {
			return fail(fault.Wrapf(merr, fault.Internal, op, "create metastore dir %q", plan.storeDir))
		}
		eng, e := badgerstore.Open(plan.storeDir)
		if e != nil {
			return fail(fault.Wrapf(e, fault.KindOf(e), op, "open durable metastore at %q", plan.storeDir))
		}
		st := store.New(eng)
		closers = append(closers, st.Close)
		opts = append(opts, funcd.WithStore(st))
	}

	if plan.kvDir != "" {
		if merr := os.MkdirAll(plan.kvDir, 0o700); merr != nil {
			return fail(fault.Wrapf(merr, fault.Internal, op, "create kv dir %q", plan.kvDir))
		}
		k, e := kvbadger.Open(plan.kvDir)
		if e != nil {
			return fail(fault.Wrapf(e, fault.KindOf(e), op, "open durable KV at %q", plan.kvDir))
		}
		kv = k
		if c, ok := k.(io.Closer); ok {
			closers = append(closers, c.Close)
		}
		opts = append(opts, funcd.WithKVStore(k))
		key, e := devSecretsKey(plan.rootDir)
		if e != nil {
			return fail(e)
		}
		opts = append(opts, funcd.WithSecretStores(secretsvc.ModeSealed, aesgcm.Keys{Current: key}))
	}

	if plan.blobDir != "" {
		if merr := os.MkdirAll(plan.blobDir, 0o700); merr != nil {
			return fail(fault.Wrapf(merr, fault.Internal, op, "create blob dir %q", plan.blobDir))
		}
		b, e := gocloud.Open(context.Background(), gocloud.FileURL(plan.blobDir))
		if e != nil {
			return fail(fault.Wrapf(e, fault.KindOf(e), op, "open durable blob at %q", plan.blobDir))
		}
		bkt = b
		closers = append(closers, b.Close)
		opts = append(opts, funcd.WithBlob(b))
	}

	return opts, kv, bkt, closeAll, nil
}

// tagStem extracts the tag stem of a workflow step's `function.image` (ADR-0125 Decision 8, ADR-0247 Decision 5): the
// segment after the last ':' (oci-layout:///…/registry:ingest → ingest), which names the build dev runs. A
// digest-pinned or tag-less ref has no stem to resolve from.
func tagStem(op, image string) (string, error) {
	if strings.Contains(image, "@") {
		return "", fault.Invalidf(op, "image %q is digest-pinned and has no :tag naming a build", image)
	}
	idx := strings.LastIndex(image, ":")
	if idx < 0 || idx == len(image)-1 {
		return "", fault.Invalidf(op, "image %q has no :tag naming a build", image)
	}
	tag := image[idx+1:]
	if strings.ContainsAny(tag, "/@") {
		return "", fault.Invalidf(op, "image %q tag %q is not a resolvable stem", image, tag)
	}
	return tag, nil
}

// devBlobWriterRole is the name of the write-only Role `funcdctl dev` provisions to make each dev function
// a member of every prefix's `writers` set (ADR-0128 as amended → ADR-0136), without widening reads.
const devBlobWriterRole v1.ObjectName = "dev-blob-writer"

// privateBundleDir returns the dir of an isolated function's bundle: a new temp dir, or under --persist (bundleRoot
// set) bundleRoot/<name>-<first 8 hex digits of the sha256 of the absolute srcDir>, kept across runs as state, since
// a later run's serving Revision still names it (#1053). The digest keeps two projects that share a --persist-to
// apart, so a session that fails on the other's lock never rewrites its bundle.
func privateBundleDir(op, bundleRoot string, name v1.ObjectName, srcDir string) (dir string, kept bool, err error) {
	if bundleRoot == "" {
		if dir, err = os.MkdirTemp("", "funcdctl-dev-fn-"); err != nil {
			return "", false, fault.Wrapf(err, fault.Internal, op, "create bundle temp dir")
		}
		return dir, false, nil
	}
	abs, err := filepath.Abs(srcDir)
	if err != nil {
		return "", false, fault.Wrapf(err, fault.Internal, op, "resolve %s", srcDir)
	}
	sum := sha256.Sum256([]byte(abs))
	dir = filepath.Join(bundleRoot, string(name)+"-"+hex.EncodeToString(sum[:])[:8])
	if err = os.MkdirAll(dir, 0o700); err != nil {
		return "", false, fault.Wrapf(err, fault.Internal, op, "create bundle dir %q", dir)
	}
	return dir, true, nil
}

// linkSources links every file of srcDir but its contract dotfile into bundleDir, by absolute path, since srcDir is
// relative to the working directory when the project is named as `.`. A link a kept bundle (--persist) already holds
// stays; any other file at its name is replaced.
func linkSources(op, srcDir, bundleDir string) error {
	srcDir, err := filepath.Abs(srcDir)
	if err != nil {
		return fault.Wrapf(err, fault.Internal, op, "resolve %s", srcDir)
	}
	entries, err := os.ReadDir(srcDir)
	if err != nil {
		return fault.Wrapf(err, fault.Internal, op, "read %s", srcDir)
	}
	for _, e := range entries {
		if e.Name() == devContractFile {
			continue
		}
		target, link := filepath.Join(srcDir, e.Name()), filepath.Join(bundleDir, e.Name())
		if cur, rerr := os.Readlink(link); rerr == nil && cur == target {
			continue
		}
		_ = os.Remove(link)
		if lerr := os.Symlink(target, link); lerr != nil {
			return fault.Wrapf(lerr, fault.Internal, op, "link %s into the bundle", e.Name())
		}
	}
	return nil
}

// orderFunctionsByLinks returns the Functions ordered so a link's target precedes the caller that binds
// it — admission enforces link-target existence, so a caller applied before its target would be rejected.
// A DFS post-order over the in-set link graph; a link cycle (mutual links) is broken arbitrarily (the
// platform's strict existence gate can't admit a cycle anyway — not a shape dev creates).
func orderFunctionsByLinks(fns []v1.Object) []v1.Object {
	inSet := make(map[v1.ObjectName]*v1.Function, len(fns))
	for _, o := range fns {
		if fn, ok := o.(*v1.Function); ok {
			inSet[fn.Name] = fn
		}
	}
	ordered := make([]v1.Object, 0, len(fns))
	const (
		visiting = 1
		done     = 2
	)
	state := map[v1.ObjectName]int{}
	var dfs func(fn *v1.Function)
	dfs = func(fn *v1.Function) {
		if state[fn.Name] != 0 { // done or visiting (cycle) — don't recurse again
			return
		}
		state[fn.Name] = visiting
		for _, l := range fn.Spec.Bindings.Links {
			if dep, ok := inSet[l.Target]; ok {
				dfs(dep)
			}
		}
		state[fn.Name] = done
		ordered = append(ordered, fn)
	}
	for _, o := range fns {
		if fn, ok := o.(*v1.Function); ok {
			dfs(fn)
		}
	}
	return ordered
}

// dirExists reports whether path is an existing directory.
func dirExists(path string) bool {
	info, err := os.Stat(path)
	return err == nil && info.IsDir()
}

// setMeta stamps the shared namespace/resource-group and the dev ownership tag onto a synthesized resource.
func setMeta(meta *v1.ObjectMeta, name v1.ObjectName) {
	meta.Name = name
	meta.Namespace = devNamespace
	meta.ResourceGroup = devResourceGroup
	meta.Tags = v1.Tags{devManagedTag: devManagedBy}
}

// devInterpreter resolves a runtime interpreter (ADR-0247 Decision 9): the envKey override, else pathName on PATH (`uv
// run funcdctl dev .` puts the project's virtualenv first). "" ⇒ none found.
func devInterpreter(envKey, pathName string) string {
	if v := envOr(envKey, ""); v != "" {
		return v
	}
	if p, err := exec.LookPath(pathName); err == nil {
		return p
	}
	return ""
}

// devShimOptions extracts the embedded Node + Python runtime shims to a temp dir and returns the
// funcd options that launch them on the process runtime (mirroring cmd/funcd's process-mode wiring).
// A default shim (node when present, else python) is always registered so the reconciler's
// materializer gate is satisfied; at least one runtime must be on PATH (or FUNCD_NODE/FUNCD_PYTHON).
// A python that cannot import the shim is never registered, as in the daemon; when the run has a
// python handler (needPython), a missing python or one that cannot load the shim is a startup error;
// when it has a handler for the default (node) shim (needNode), a missing node is.
func devShimOptions(ctx context.Context, op string, needPython, needNode bool) (_ []funcd.Option, cleanup func(), err error) {
	dir, derr := os.MkdirTemp("", "funcdctl-dev-shim")
	if derr != nil {
		return nil, nil, fault.Wrapf(derr, fault.Internal, op, "create shim temp dir")
	}
	cleanup = func() { _ = os.RemoveAll(dir) }
	defer func() {
		if err != nil { // an error return has already set cleanup to nil
			_ = os.RemoveAll(dir)
		}
	}()

	var opts []funcd.Option
	haveDefault := false

	node := devInterpreter("FUNCD_NODE", "node")
	if node == "" && needNode {
		return nil, nil, fault.NotFoundf(op, "no node interpreter found for the node handler (need node on PATH; set FUNCD_NODE)")
	}
	if node != "" {
		shimPath := filepath.Join(dir, "shim.mjs")
		if werr := os.WriteFile(shimPath, shimnode.Shim, 0o600); werr != nil {
			return nil, nil, fault.Wrapf(werr, fault.Internal, op, "extract node shim")
		}
		opts = append(opts, funcd.WithRuntimeShim(node, shimPath))
		haveDefault = true
	}

	python := devInterpreter("FUNCD_PYTHON", "python3")
	if python == "" && needPython {
		return nil, nil, fault.NotFoundf(op, "no python interpreter found for the python handler (need python3 on PATH; set FUNCD_PYTHON)")
	}
	if python != "" {
		shimEntry, _, perr := shimpython.Extract(filepath.Join(dir, "shim-python"))
		if perr != nil {
			return nil, nil, fault.Wrapf(perr, fault.Internal, op, "extract python shim")
		}
		switch reason := process.PythonShimLoadError(ctx, python, filepath.Dir(shimEntry)); {
		case reason == "":
			opts = append(opts, funcd.WithRuntimeShimFor("python", python, shimEntry))
			if !haveDefault {
				opts = append(opts, funcd.WithRuntimeShim(python, shimEntry))
				haveDefault = true
			}
		case needPython:
			return nil, nil, fault.Invalidf(op, "python %s cannot load the runtime shim (needs Python ≥3.12; set FUNCD_PYTHON): %s", python, reason)
		}
	}

	if !haveDefault {
		return nil, nil, fault.NotFoundf(op, "no runtime found on PATH (need node or python3; set FUNCD_NODE / FUNCD_PYTHON) — funcdctl dev runs the handler from source")
	}
	return opts, cleanup, nil
}
