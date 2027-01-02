//go:build dev

package main

import (
	"cmp"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"maps"
	neturl "net/url"
	"os"
	"path/filepath"
	goruntime "runtime"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/pyvvo/funcd/api/fault"
	v1 "github.com/pyvvo/funcd/api/types/v1alpha1"
	"github.com/pyvvo/funcd/internal/app/template"
	"github.com/pyvvo/funcd/internal/artifact"
	sqlembedengine "github.com/pyvvo/funcd/internal/sql/embedengine"
	"github.com/pyvvo/funcd/pkg/sdk"
)

const appRevisionTimeout = 2 * time.Second

// App mode (ADR-0253): `funcdctl dev <template dir>` deploys an App template on the embedded platform from local
// builds. Dev pushes each image's build to an OCI layout in its state dir, renders the template with that layout as its
// registry and a lock of those pushes, and applies the App as `app deploy` does. The App reconciler then writes the
// parts, stores, Routes and Sites, and stamps a revision per change.

// Part kinds an image serves. A Job part's build is found and pushed as a Function part's (ADR-0350 Decision 6).
const (
	partFunction = "function"
	partJob      = "job"
	partStep     = "step"
	partSite     = "site"
)

// devFollowPoll paces the follow of each new revision (ADR-0253 Decision 8).
const devFollowPoll = 100 * time.Millisecond

// devAppKeypairName is the name the S3 keypair is derived over for an App with no function part (Decision 11).
const devAppKeypairName = "dev"

// isAppTemplate reports whether dir is an App template directory (ADR-0217): an app.yaml beside resources/.
func isAppTemplate(dir string) bool {
	fi, err := os.Stat(filepath.Join(dir, "app.yaml"))
	if err != nil || !fi.Mode().IsRegular() {
		return false
	}
	ri, err := os.Stat(filepath.Join(dir, "resources"))
	return err == nil && ri.IsDir()
}

// devImage is one image of the template and what dev last pushed for it.
type devImage struct {
	part    string
	runtime v1.RuntimeName // a function part's runtime
	build   devBuild       // a function or step build
	site    string         // a Site's build folder
	index   string         // a Site's index file, which live reload tags (ADR-0255)
	print   string         // the fingerprint of the build last pushed
	digest  string         // the digest of that push
}

// devAppSession is the state the boot and each reload of an App share.
type devAppSession struct {
	dir     string // the template directory
	cfg     devConfig
	layout  string // the OCI layout each build is pushed to, one repository per image
	stage   string // where a build directory or the template is copied before it is read
	persist string // dev's state dir (the --persist-to dir under --persist), which dev skips inside the template directory
	images  map[string]*devImage
	stamp   string    // the stamp of every input at the last reload
	settle  devSettle // holds a reload until the inputs stop changing
	live    *devLiveReload
	applied []v1.Object // the --apply documents applied last
	admin   *sdk.Client // dev's admin client, which applies the Addons and deletes them and their objects (ADR-0334)
	out     io.Writer
	logger  *slog.Logger
	// cancelFollow stops the follow of the revision applied last; the boot sets it first, then only the watcher.
	cancelFollow context.CancelFunc
}

// startDevApp boots the embedded platform for the App template at dir and deploys it from local builds: the --apply
// documents first, then the Secrets the App declares, then the App. A refusal at start stops dev (Decision 8).
func (a *cli) startDevApp(ctx context.Context, dir string, cfg devConfig, logger *slog.Logger) (_ *devInstance, err error) {
	const op = "funcdctl dev"
	plan, err := resolvePersistPlan(cfg)
	if err != nil {
		return nil, err
	}
	processDir, err := devStateDir(cfg, dir)
	if err != nil {
		return nil, err
	}
	root := filepath.Dir(processDir)
	s := &devAppSession{dir: dir, cfg: cfg, layout: filepath.Join(root, "oci"), stage: filepath.Join(root, "stage"),
		images: map[string]*devImage{}, out: a.out, logger: logger, persist: stateRoot(processDir)}
	for _, d := range []string{s.layout, s.stage} {
		if merr := os.MkdirAll(d, 0o700); merr != nil {
			return nil, fault.Wrapf(merr, fault.Internal, op, "create %s", d)
		}
	}
	if s.stamp, err = s.inputsStamp(); err != nil {
		return nil, err
	}
	var cmds *devCommands
	if len(cfg.watch) > 0 {
		// ADR-0255 Decision 2: the checks that need no build, then the commands, then a wait on what they build.
		var used map[string]*devImage
		if used, err = s.earlyChecks(op); err != nil {
			return nil, err
		}
		if cmds, err = startDevCommands(ctx, op, processDir, cfg.watch, s.watchFiles(used), a.writef); err != nil {
			return nil, err
		}
		defer func() {
			if err != nil {
				err = errors.Join(err, cmds.stop())
			}
		}()
		if err = waitForBuilds(ctx, cmds, a.writef, func() (string, error) { return s.lookupBuilds(op) }); err != nil {
			return nil, err
		}
		if s.stamp, err = s.inputsStamp(); err != nil {
			return nil, err
		}
	}
	if cfg.liveReload {
		if s.live, err = startLiveReload(op, processDir); err != nil {
			return nil, err
		}
		defer func() {
			if err != nil {
				s.live.stop()
			}
		}()
	}
	d, err := s.prepare(ctx, op, false)
	for cmds != nil && errors.As(err, new(buildMiss)) {
		// A build the wait found went away before its push (#1171): wait for it again, as for a build not written yet.
		if err = waitForBuilds(ctx, cmds, a.writef, func() (string, error) { return s.lookupBuilds(op) }); err != nil {
			return nil, err
		}
		if s.stamp, err = s.inputsStamp(); err != nil {
			return nil, err
		}
		d, err = s.prepare(ctx, op, false)
	}
	if err != nil {
		return nil, err
	}
	folder := s.platformFolder(d.app, d.docs)
	if err = refuseSQLWithoutEngine(op, d.app, folder); err != nil {
		return nil, err
	}
	inst := &devInstance{runErr: make(chan error, 1), logger: logger, functions: folder.names(), workflows: folder.workflowNames(),
		images: &devImages{}, artifactDir: devArtifacts(processDir),
		s3Name: appKeypairName(d.app), app: d.app, commands: cmds, live: s.live}
	if cmds != nil {
		inst.cleanup = append(inst.cleanup, func() { _ = cmds.stop() })
	}
	if s.live != nil {
		inst.cleanup = append(inst.cleanup, s.live.stop)
	}
	defer func() {
		if err != nil {
			inst.unwind(0)
		}
	}()
	cancelRun, err := a.startPlatform(ctx, op, folder, plan, cfg, inst)
	if err != nil {
		return nil, err
	}
	defer func() {
		if err != nil {
			cancelRun()
			<-inst.runErr
		}
	}()
	client, admin, err := devClients(inst.controlURL)
	if err != nil {
		return nil, err
	}
	inst.client, s.admin = client, admin
	start := time.Now()
	r, err := s.apply(ctx, op, client, d)
	if err != nil {
		return nil, err
	}
	if plan.storeDir != "" {
		// a --persist restart deletes what an earlier session applied that the --apply files no longer hold (Decision 7)
		if _, err = pruneStale(ctx, client, admin, slices.Concat(d.docs, d.secrets), logger); err != nil {
			return nil, fault.Wrapf(err, fault.KindOf(err), op, "prune the documents an earlier session applied")
		}
	}
	if s.live != nil {
		s.live.started(d.app)
	}
	deployed := func() string {
		return fmt.Sprintf("App %s deployed in %s", d.app.Name, time.Since(start).Round(time.Millisecond))
	}
	if r.applied {
		s.follow(ctx, a, client, d.app, r, deployed)
	} else if err = a.writef("%s\n", deployed()); err != nil {
		return nil, err
	}
	inst.watchDone = make(chan struct{})
	go s.watch(ctx, op, a, client, inst.watchDone)
	return inst, nil
}

// devAppDesired is what one render asks dev to apply: the App, the --apply documents and the Secrets dev creates.
type devAppDesired struct {
	app     *v1.App
	docs    []v1.Object
	secrets []v1.Object
}

// prepare reads the --apply files, loads the template and the values, pushes each build that changed since its last
// push, and renders the App with dev's layout as its registry and a lock of those pushes. The App's hooks stay only
// under --hooks; an App that requires another is refused. It also returns the Secrets the App declares that no --apply
// document defines, from the environment. In a reload, a Site whose build cannot be pushed keeps the image dev last
// pushed for it (ADR-0257).
func (s *devAppSession) prepare(ctx context.Context, op string, reload bool) (devAppDesired, error) {
	docs, err := applyDocuments(op, s.cfg.apply)
	if err != nil {
		return devAppDesired{}, err
	}
	p, err := s.probe(op)
	if err != nil {
		return devAppDesired{}, err
	}
	if a := p.t.Addon; a != nil {
		// The template's Addon, applied before the App and again when addon.yaml changes, pruned once it goes (ADR-0337
		// Decision 2).
		if slices.ContainsFunc(docs, func(o v1.Object) bool { return o.GroupVersionKind().Kind == v1.KindAddon && o.GetName() == a.Name }) {
			return devAppDesired{}, fault.Invalidf(op, "Addon %q is both the template's %s and an --apply document", a.Name, template.AddonFile)
		}
		docs = append([]v1.Object{a}, docs...)
	}
	for _, key := range slices.Sorted(maps.Keys(p.used)) {
		img := p.used[key]
		l := p.lock[key]
		err := s.resolveImage(op, key, img)
		if err == nil && reload && img.part == partSite {
			err = siteHoldsIndex(op, key, img)
		}
		if err == nil {
			if img.part == partSite && s.cfg.beforeSitePush != nil {
				s.cfg.beforeSitePush(key)
			}
			err = s.push(ctx, op, key, p.t.Parsed[key].Repo, l.Version, img)
			if err != nil && img.part == partSite {
				// A watch build can empty the folder between the lookup and this push, as Vite does before it builds
				// (#1171): that is the lookup's miss, which a start waits on and a reload keeps its last build for.
				if miss := siteHoldsIndex(op, key, img); miss != nil {
					err = miss
				}
			}
		}
		if err != nil {
			last := s.images[key]
			if !reload || img.part != partSite || last == nil || last.digest == "" {
				return devAppDesired{}, err
			}
			if _, werr := fmt.Fprint(s.out, keepLine(key, err)); werr != nil {
				return devAppDesired{}, werr
			}
			img = last
		}
		l.Digest = img.digest
		p.lock[key] = l
		s.images[key] = img
	}
	p.t.Lock = p.lock
	app, err := template.Render(p.t, p.in)
	if err != nil {
		return devAppDesired{}, err
	}
	if err := refuseRequires(op, app); err != nil {
		return devAppDesired{}, err
	}
	if !s.cfg.hooks {
		app.Spec.Hooks = nil
	}
	secrets, err := devAppSecrets(op, withoutDefined(app, docs), s.cfg.secrets)
	if err != nil {
		return devAppDesired{}, err
	}
	return devAppDesired{app: app, docs: docs, secrets: secrets}, nil
}

// devProbe is one render of the template with probeImages' stand-in lock: the template, its render input, the images
// the App uses, that lock and the stand-in App.
type devProbe struct {
	t    *template.Template
	in   template.RenderInput
	used map[string]*devImage
	lock map[string]template.LockedImage
	app  *v1.App
}

// probe loads the template and the values and renders them with the stand-in lock.
func (s *devAppSession) probe(op string) (devProbe, error) {
	t, err := s.loadTemplate(op)
	if err != nil {
		return devProbe{}, err
	}
	values, err := readValues(s.cfg.values)
	if err != nil {
		return devProbe{}, err
	}
	in := template.RenderInput{Namespace: devNamespace, Values: values}
	t.Registry = "oci-layout://" + s.layout
	used, lock, app, err := probeImages(t, in)
	if err != nil {
		return devProbe{}, err
	}
	return devProbe{t: t, in: in, used: used, lock: lock, app: app}, nil
}

// refuseRequires refuses an App that requires another (ADR-0253 Decision 10).
func refuseRequires(op string, app *v1.App) error {
	if len(app.Spec.Requires) == 0 {
		return nil
	}
	r := app.Spec.Requires[0]
	return fault.Invalidf(op, "App %s requires App %s %s: funcdctl dev does not run an App that requires another yet",
		app.Name, r.App, r.Version)
}

// refuseSQLWithoutEngine refuses an App that declares or binds a SQL database on a build without the SQL engine
// (ADR-0253 Decision 10).
func refuseSQLWithoutEngine(op string, app *v1.App, folder *devFolder) error {
	if (len(app.Spec.SQL) > 0 || folder.bindsSQL()) && !sqlembedengine.Bundled() {
		return fault.Unavailablef(op, "App %s declares a SQL database, but this funcdctl has no SQL engine: build it with "+
			"just build-sql-engine %s %s, then go build -tags dev ./cmd/funcdctl", app.Name, goruntime.GOOS, goruntime.GOARCH)
	}
	return nil
}

// earlyChecks runs, before the watch commands start, the checks that need no build (ADR-0255 Decision 2): the --apply
// files, the template and the values, then on the stand-in App its requires, the SQL engine and its declared Secrets.
// It returns the images the render uses.
func (s *devAppSession) earlyChecks(op string) (map[string]*devImage, error) {
	docs, err := applyDocuments(op, s.cfg.apply)
	if err != nil {
		return nil, err
	}
	p, err := s.probe(op)
	if err != nil {
		return nil, err
	}
	if err := refuseRequires(op, p.app); err != nil {
		return nil, err
	}
	if err := refuseSQLWithoutEngine(op, p.app, s.platformFolder(p.app, docs)); err != nil {
		return nil, err
	}
	if _, err := devAppSecrets(op, withoutDefined(p.app, docs), s.cfg.secrets); err != nil {
		return nil, err
	}
	return p.used, nil
}

// watchFiles reads, for each watch command that owns a build, the files of the builds it owns (ADR-0256 Decision 2):
// the build paths of the images used, taken at start, that lie inside its dir.
func (s *devAppSession) watchFiles(used map[string]*devImage) map[string]ownedFiles {
	dirs, paths := s.buildFlags()
	builds := watchBuilds(dirs, paths, used)
	files := map[string]ownedFiles{}
	for _, e := range s.cfg.watch {
		owned := ownedPaths(e.Dir, builds)
		if len(owned) == 0 {
			continue
		}
		files[e.Name] = func() map[string]string {
			stamps := map[string]string{}
			for _, p := range owned {
				_ = s.walkBuild(p, func(f string, fi fs.FileInfo) { stamps[f] = infoStamp(fi) })
			}
			return stamps
		}
	}
	return files
}

// watchBuilds is every path the used images' builds are read at: the path each --build key=path names and, for an
// image no key=path names, the two where a --build folder holds a JavaScript build (ADR-0247 Decision 6). A Site is
// named by key=path only, and a Python build runs from its sources, so neither has a folder path.
func watchBuilds(dirs []string, paths map[string]string, used map[string]*devImage) []string {
	builds := slices.Collect(maps.Values(paths))
	for key, img := range used {
		if _, named := paths[key]; named || img.part == partSite || strings.HasPrefix(string(img.runtime), "python") {
			continue
		}
		for _, d := range dirs {
			builds = append(builds, filepath.Join(d, key+".mjs"), filepath.Join(d, "dist", key+".mjs"))
		}
	}
	slices.Sort(builds)
	return slices.Compact(builds)
}

// ownedPaths is the builds that lie inside dir, or are dir, compared as absolute, cleaned paths.
func ownedPaths(dir string, builds []string) []string {
	dir, err := filepath.Abs(dir)
	if err != nil {
		return nil
	}
	var owned []string
	for _, b := range builds {
		p, err := filepath.Abs(b)
		if err != nil {
			continue
		}
		if rel, err := filepath.Rel(dir, p); err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
			owned = append(owned, p)
		}
	}
	return owned
}

// lookupBuilds finds the build of every image the render uses, as prepare does but without pushing, and, under watch,
// whether each Site folder holds its index (ADR-0255 Decision 2). It returns the inputs' stamp with the first miss or
// refusal, so the wait judges a refusal only on a settled poll.
func (s *devAppSession) lookupBuilds(op string) (string, error) {
	stamp, err := s.inputsStamp()
	if err != nil {
		return "", err
	}
	p, err := s.probe(op)
	if err != nil {
		return stamp, err
	}
	for _, key := range slices.Sorted(maps.Keys(p.used)) {
		img := p.used[key]
		if err := s.resolveImage(op, key, img); err != nil {
			return stamp, err
		}
		if img.part == partSite {
			if err := siteHoldsIndex(op, key, img); err != nil {
				return stamp, err
			}
		}
	}
	return stamp, nil
}

// keepLine is the line of a Site that keeps its last build (ADR-0257): the miss as the start's waiting line words it,
// else the refusal's innermost message.
func keepLine(key string, err error) string {
	var miss buildMiss
	if errors.As(err, &miss) {
		return miss.waiting() + "; keeping its last build\n"
	}
	for next := errors.Unwrap(err); next != nil; next = errors.Unwrap(err) {
		err = next
	}
	msg := err.Error()
	var fe *fault.Error
	if errors.As(err, &fe) {
		msg = fe.Msg
	}
	return fmt.Sprintf("images.%s: %s; keeping its last build\n", key, msg)
}

// siteHoldsIndex is a miss while img's Site folder is empty or holds no index file yet; dev checks it at start under
// watch and in each reload.
func siteHoldsIndex(op, key string, img *devImage) error {
	entries, err := os.ReadDir(img.site)
	switch {
	case err != nil:
		return buildMiss{error: fault.Invalidf(op, "images.%s: %v", key, err)}
	case len(entries) == 0:
		return buildMiss{error: fault.Invalidf(op, "images.%s: %s is empty", key, img.site)}
	}
	if _, err := os.Stat(filepath.Join(img.site, filepath.FromSlash(img.index))); err != nil {
		return buildMiss{error: fault.Invalidf(op, "images.%s: %s holds no %s", key, img.site, img.index)}
	}
	return nil
}

// applyDocuments reads each --apply file's resource documents as folder mode reads a resource file (devDocuments):
// tagged as dev's, in the dev namespace, and refusing an App or another namespace (Decision 7). Two documents of one
// kind and name stop it.
func applyDocuments(op string, files []string) ([]v1.Object, error) {
	var out []v1.Object
	seen := map[string]string{}
	for _, file := range files {
		docs, err := devDocuments(op, file)
		if err != nil {
			return nil, err
		}
		for _, obj := range docs {
			key := string(obj.GroupVersionKind().Kind) + "/" + string(obj.GetName())
			if prev, dup := seen[key]; dup {
				return nil, fault.Invalidf(op, "two %s documents named %q: %s and %s", obj.GroupVersionKind().Kind, obj.GetName(), prev, file)
			}
			seen[key] = file
			out = append(out, obj)
		}
	}
	return out, nil
}

// loadTemplate reads the template directory as template.Load does, skipping only dot-entries (in resources/ too) and
// dev's persist dir (Decision 3): it copies app.yaml, addon.yaml and resources/ into a snapshot under the stage dir and
// loads that,
// so any other entry stops it with Load's refusal. app.lock is neither read nor written.
func (s *devAppSession) loadTemplate(op string) (*template.Template, error) {
	entries, err := os.ReadDir(s.dir)
	if err != nil {
		return nil, fault.Invalidf(op, "read %s: %v", s.dir, err)
	}
	snap, err := os.MkdirTemp(s.stage, "template-")
	if err != nil {
		return nil, fault.Wrapf(err, fault.Internal, op, "create a template snapshot")
	}
	defer func() { _ = os.RemoveAll(snap) }()
	for _, e := range entries {
		src := filepath.Join(s.dir, e.Name())
		switch {
		case strings.HasPrefix(e.Name(), ".") || s.skipped(src) || e.Name() == "app.lock":
		case (e.Name() == "app.yaml" || e.Name() == template.AddonFile) && !e.IsDir():
			if err := copyFile(src, filepath.Join(snap, e.Name())); err != nil {
				return nil, fault.Invalidf(op, "copy %s: %v", src, err)
			}
		case e.Name() == "resources" && e.IsDir():
			if err := copyResources(src, filepath.Join(snap, e.Name())); err != nil {
				return nil, fault.Invalidf(op, "copy %s: %v", src, err)
			}
		default:
			return nil, fault.Invalidf(op, "%s: a template holds only app.yaml, app.lock, addon.yaml and resources/*.yaml", e.Name())
		}
	}
	return template.Load(snap)
}

// copyResources copies each entry of resources/ but its dot-entries (an editor's swap file, a .DS_Store): a file as is,
// a directory as an empty one, which template.Load then refuses.
func copyResources(src, dst string) error {
	entries, err := os.ReadDir(src)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(dst, 0o700); err != nil {
		return err
	}
	for _, e := range entries {
		switch {
		case strings.HasPrefix(e.Name(), "."):
		case e.IsDir():
			if err := os.MkdirAll(filepath.Join(dst, e.Name()), 0o700); err != nil {
				return err
			}
		default:
			if err := copyFile(filepath.Join(src, e.Name()), filepath.Join(dst, e.Name())); err != nil {
				return err
			}
		}
	}
	return nil
}

// copyFile copies the file at src to dst, a symlink as a symlink, so template.Load sees what the template holds.
func copyFile(src, dst string) error {
	if fi, err := os.Lstat(src); err == nil && fi.Mode()&fs.ModeSymlink != 0 {
		target, err := os.Readlink(src)
		if err != nil {
			return err
		}
		return os.Symlink(target, dst)
	}
	data, err := os.ReadFile(src) //nolint:gosec // a file of the template directory the caller names
	if err != nil {
		return err
	}
	return os.WriteFile(dst, data, 0o600)
}

// stateRoot is the absolute dir that holds dev's process dir: the --persist-to dir under --persist.
func stateRoot(processDir string) string {
	abs, err := filepath.Abs(filepath.Dir(processDir))
	if err != nil {
		return filepath.Dir(processDir)
	}
	return abs
}

// skipped reports whether path is dev's persist dir, which dev skips inside the template directory.
func (s *devAppSession) skipped(path string) bool {
	if s.persist == "" {
		return false
	}
	abs, err := filepath.Abs(path)
	return err == nil && abs == s.persist
}

// probeImages renders t once with a stand-in lock whose digest names each image, and returns the images the App's
// parts use, each with its part's kind, that lock (the tag each image is pushed under, and a digest to replace) and the
// stand-in App.
func probeImages(t *template.Template, in template.RenderInput) (map[string]*devImage, map[string]template.LockedImage, *v1.App, error) {
	lock := make(map[string]template.LockedImage, len(t.Images))
	byDigest := make(map[string]string, len(t.Images))
	for key, entry := range t.Images {
		sum := sha256.Sum256([]byte("funcdctl-dev:" + key))
		digest := fmt.Sprintf("sha256:%x", sum)
		tag := t.Parsed[key].Exact
		if tag == "" {
			tag = "0.0.0-dev"
		}
		lock[key] = template.LockedImage{Requested: entry, Version: tag, Digest: digest}
		byDigest[digest] = key
	}
	t.Lock = lock
	app, err := template.Render(t, in)
	if err != nil {
		return nil, nil, nil, err
	}
	used := map[string]*devImage{}
	note := func(image, part string, rt v1.RuntimeName) *devImage {
		_, digest, ok := strings.Cut(image, "@")
		key, found := byDigest[digest]
		if !ok || !found {
			return nil
		}
		if used[key] == nil {
			used[key] = &devImage{part: part, runtime: rt}
		}
		return used[key]
	}
	for _, f := range app.Spec.Functions {
		note(f.Image, partFunction, f.Runtime)
	}
	for _, j := range app.Spec.Jobs {
		note(j.Image, partJob, j.Runtime)
	}
	for _, w := range app.Spec.Workflows {
		for _, st := range w.Steps {
			if st.Function != nil {
				note(st.Function.Image, partStep, "")
			}
		}
	}
	for _, si := range app.Spec.Sites {
		if img := note(si.Image, partSite, ""); img != nil {
			img.index = cmp.Or(si.Index, "index.html") // the Site reconciler's default index
		}
	}
	return used, lock, app, nil
}

// buildFlags splits --build into the folders each image key is looked up in and the key=path entries.
func (s *devAppSession) buildFlags() (dirs []string, paths map[string]string) {
	paths = map[string]string{}
	for _, b := range s.cfg.builds {
		if key, path, ok := strings.Cut(b, "="); ok {
			paths[key] = path
			continue
		}
		dirs = append(dirs, b)
	}
	return dirs, paths
}

// resolveImage finds the build of image key: the path a --build key=path names, else the first --build folder that
// holds it by standalone dev's rules (ADR-0247 Decision 6: a <key>.mjs, a dist/<key>.mjs or a python entry). A Site's
// folder is named by key=path only, since a folder named after it usually holds the frontend's sources.
func (s *devAppSession) resolveImage(op, key string, img *devImage) error {
	dirs, paths := s.buildFlags()
	if p, ok := paths[key]; ok {
		if img.part == partSite {
			if fi, err := os.Stat(p); err != nil || !fi.IsDir() {
				refusal := fault.Invalidf(op, "--build %s=%s: a Site's build is a folder", key, p)
				if errors.Is(err, fs.ErrNotExist) {
					return buildMiss{error: refusal, wait: fmt.Sprintf("images.%s: %s is absent", key, p)}
				}
				return refusal
			}
			img.site = p
			return nil
		}
		b, err := buildAt(op, key, p)
		if err != nil {
			return err
		}
		img.build = b
		return nil
	}
	if img.part == partSite {
		return fault.Invalidf(op, "images.%s is a Site's image: name its build folder with --build %s=<dir>", key, key)
	}
	for _, d := range dirs {
		f := &devFolder{dir: d, stamps: map[string]string{}}
		py, err := f.pyprojectEntries(op)
		if err != nil {
			return err
		}
		python := strings.HasPrefix(string(img.runtime), "python")
		if img.part == partStep {
			python = f.isPythonStep(key, py)
		}
		if !f.holdsBuild(key, python, py) {
			continue
		}
		b, err := f.resolveBuild(op, key, python, py)
		if err != nil {
			return err
		}
		img.build = b
		return nil
	}
	folders := strings.Join(dirs, ", ")
	return buildMiss{
		error: fault.Invalidf(op, "no build of images.%s in the --build folders %s; name it with --build %s=<path>", key, folders, key),
		wait:  fmt.Sprintf("images.%s in the --build folders %s (or name it with --build %s=<path>)", key, folders, key),
	}
}

// holdsBuild reports whether the folder holds name's build by resolveBuild's rules.
func (f *devFolder) holdsBuild(name string, python bool, pyEntries map[string]string) bool {
	exists := func(p string) bool { _, err := os.Stat(p); return err == nil }
	if !python {
		return exists(filepath.Join(f.dir, name+".mjs")) || exists(filepath.Join(f.dir, "dist", name+".mjs"))
	}
	return pyEntries[name] != "" || exists(filepath.Join(f.dir, name+".py")) || f.isSrcMain(name, pyEntries)
}

// buildAt is the build a --build key=path names: a file with its contract file beside it, or a bundle directory with
// its contract file at its root, as funcdctl push reads them (ADR-0247 Decision 2).
func buildAt(op, key, path string) (devBuild, error) {
	fi, err := os.Stat(path)
	if err != nil {
		refusal := fault.Invalidf(op, "--build %s=%s: %v", key, path, err)
		if errors.Is(err, fs.ErrNotExist) {
			return devBuild{}, buildMiss{error: refusal, wait: fmt.Sprintf("images.%s: %s is absent", key, path)}
		}
		return devBuild{}, refusal
	}
	dir := path
	if !fi.IsDir() {
		dir = filepath.Dir(path)
	}
	name := sdk.ContractName(path, fi.IsDir())
	c, contractPath, err := sdk.LoadContract(dir, name)
	if err != nil {
		return devBuild{}, contractMiss(dir, name, err)
	}
	if fi.IsDir() {
		return devBuild{name: key, contract: c, contractPath: contractPath, srcDir: path, entry: pushEntryFor("", c.Runtime), inPlace: true}, nil
	}
	return devBuild{name: key, contract: c, contractPath: contractPath, srcDir: dir, entry: filepath.Base(path)}, nil
}

// push pushes img's build to dev's layout as <repo>:<tag> unless its fingerprint is the one last pushed.
func (s *devAppSession) push(ctx context.Context, op, key, repo, tag string, img *devImage) error {
	var fp string
	var err error
	if img.part == partSite {
		fp, err = treeStamp(img.site)
	} else {
		fp, err = img.build.fingerprint(nil)
	}
	if err != nil {
		return fault.Wrapf(err, fault.Internal, op, "fingerprint the build of images.%s", key)
	}
	if prev := s.images[key]; prev != nil && prev.print == fp && prev.digest != "" {
		img.print, img.digest = prev.print, prev.digest
		return nil
	}
	ref := "oci-layout://" + filepath.Join(s.layout, repo) + ":" + tag
	start := time.Now()
	var digest string
	switch {
	case img.part == partSite && s.live != nil:
		var copied string
		if copied, err = s.live.siteCopy(op, s.stage, key, img.site, img.index); err == nil {
			digest, err = artifact.PushSite(ctx, ref, copied)
			err = errors.Join(err, os.RemoveAll(copied))
		}
	case img.part == partSite:
		digest, err = artifact.PushSite(ctx, ref, img.site)
	case img.build.inPlace:
		digest, err = s.pushStaged(ctx, op, ref, img.build)
	default:
		digest, err = pushFile(ctx, op, ref, img.build)
	}
	if err != nil {
		return fault.Wrapf(err, fault.KindOf(err), op, "push images.%s", key)
	}
	img.print, img.digest = fp, digest
	_, werr := fmt.Fprintf(s.out, "pushed images.%s as %s:%s@%s in %s\n", key, repo, tag, shortDigest(digest),
		time.Since(start).Round(time.Millisecond))
	return werr
}

// pushFile pushes a single-file build with its gated contract (as funcdctl push does).
func pushFile(ctx context.Context, op, ref string, b devBuild) (string, error) {
	input, output, err := gateContract(op, b.contract)
	if err != nil {
		return "", err
	}
	var blob []byte
	if input != nil {
		if blob, err = artifact.ContractBlob(input, output); err != nil {
			return "", err
		}
	}
	return artifact.Push(ctx, ref, filepath.Join(b.srcDir, b.entry), blob, string(b.contract.Runtime), "")
}

// pushStaged pushes a directory build as a bundle from a copy, so its compiled contract never lands in the sources.
func (s *devAppSession) pushStaged(ctx context.Context, op, ref string, b devBuild) (string, error) {
	input, output, err := gateContract(op, b.contract)
	if err != nil {
		return "", err
	}
	stage, err := os.MkdirTemp(s.stage, b.name+"-")
	if err != nil {
		return "", fault.Wrapf(err, fault.Internal, op, "create a stage for %s", b.name)
	}
	defer func() { _ = os.RemoveAll(stage) }()
	if err := copyBuildTree(b.srcDir, stage); err != nil {
		return "", fault.Wrapf(err, fault.Internal, op, "copy the build of %s", b.name)
	}
	if input == nil {
		return artifact.PushBundleNoContract(ctx, ref, stage, b.entry, string(b.contract.Runtime), "")
	}
	if err := writeBundleContract(op, stage, input, output); err != nil {
		return "", err
	}
	return artifact.PushBundle(ctx, ref, stage, b.entry, string(b.contract.Runtime), "")
}

// skipBuildEntry reports whether a build walk leaves name out: dot-entries, __pycache__, node_modules and the
// compiled contract a push writes.
func skipBuildEntry(name string) bool {
	return strings.HasPrefix(name, ".") || name == "__pycache__" || name == "node_modules" || name == bundleContractName
}

// copyBuildTree copies every regular file of src that a build walk keeps into dst.
func copyBuildTree(src, dst string) error {
	return filepath.WalkDir(src, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if p != src && skipBuildEntry(d.Name()) {
			if d.IsDir() {
				return filepath.SkipDir
			}
			return nil
		}
		rel, err := filepath.Rel(src, p)
		if err != nil {
			return err
		}
		target := filepath.Join(dst, rel)
		if d.IsDir() {
			return os.MkdirAll(target, 0o700)
		}
		if !d.Type().IsRegular() {
			return nil
		}
		data, err := os.ReadFile(p) //nolint:gosec // the build the user points dev at
		if err != nil {
			return err
		}
		return os.WriteFile(target, data, 0o600)
	})
}

// treeStamp digests the relative path, size and mtime of every file a build walk keeps under dir.
func treeStamp(dir string) (string, error) {
	return (&devAppSession{}).treeStamp(dir)
}

// treeStamp is the package treeStamp that also leaves out dev's persist dir.
func (s *devAppSession) treeStamp(dir string) (string, error) {
	sum := sha256.New()
	err := s.walkBuild(dir, func(p string, fi fs.FileInfo) {
		rel, _ := filepath.Rel(dir, p)
		_, _ = fmt.Fprintf(sum, "%s\x00%s\n", rel, infoStamp(fi))
	})
	return fmt.Sprintf("%x", sum.Sum(nil)), err
}

// walkBuild calls fn with each regular file a build walk keeps under dir, which leaves out dot-entries, __pycache__,
// node_modules, a bundle's contract file and dev's persist dir.
func (s *devAppSession) walkBuild(dir string, fn func(p string, fi fs.FileInfo)) error {
	return filepath.WalkDir(dir, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return nil //nolint:nilerr // an entry removed mid-walk changes the stamp on the next poll
		}
		if p != dir && (skipBuildEntry(d.Name()) || d.IsDir() && s.skipped(p)) {
			if d.IsDir() {
				return filepath.SkipDir
			}
			return nil
		}
		if fi, ierr := d.Info(); ierr == nil && fi.Mode().IsRegular() {
			fn(p, fi)
		}
		return nil
	})
}

// inputsStamp digests every input a reload reads: the template directory, the values and --apply files, and the
// --build folders and paths. Dev's persist dir is left out, as dev writes it.
func (s *devAppSession) inputsStamp() (string, error) {
	sum := sha256.New()
	roots := slices.Concat([]string{s.dir}, s.cfg.values, s.cfg.apply)
	dirs, paths := s.buildFlags()
	roots = append(roots, dirs...)
	keys := make([]string, 0, len(paths))
	for key := range paths {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	for _, key := range keys {
		roots = append(roots, paths[key])
	}
	for _, r := range roots {
		fi, err := os.Stat(r)
		switch {
		case err != nil:
			_, _ = fmt.Fprintf(sum, "%s\x00missing\n", r)
		case fi.IsDir():
			st, terr := s.treeStamp(r)
			if terr != nil {
				return "", terr
			}
			_, _ = fmt.Fprintf(sum, "%s\x00%s\n", r, st)
		default:
			_, _ = fmt.Fprintf(sum, "%s\x00%s\n", r, infoStamp(fi))
		}
	}
	return fmt.Sprintf("%x", sum.Sum(nil)), nil
}

// platformFolder is the devFolder devPlatformOptions reads for app: the template directory, the --apply documents and
// a Lake per lakes entry (which wire the SQL engine and name the lakes served at start, as in folder mode, Decision 5),
// a Function per function part and per step that dev built, and a Job per Job part (whose builds pick the shims).
func (s *devAppSession) platformFolder(app *v1.App, docs []v1.Object) *devFolder {
	byDigest := map[string]*devImage{}
	for _, img := range s.images {
		byDigest[img.digest] = img
	}
	imageOf := func(image string) *devImage {
		_, digest, _ := strings.Cut(image, "@")
		return byDigest[digest]
	}
	f := &devFolder{dir: s.dir}
	for _, obj := range docs {
		f.resources = append(f.resources, devDoc{obj: obj})
	}
	for _, e := range app.Spec.Lakes {
		if e.Name != "" {
			cs := &v1.Lake{Spec: e.LakeSpec}
			cs.Name = e.Name
			f.resources = append(f.resources, devDoc{obj: cs})
		}
	}
	for _, part := range app.Spec.Functions {
		if img := imageOf(part.Image); img != nil && part.Ref == "" {
			fn := &v1.Function{Spec: part.FunctionSpec}
			fn.Name = part.Name
			f.functions = append(f.functions, &devFunction{fn: fn, build: img.build})
		}
	}
	for _, part := range app.Spec.Jobs {
		if img := imageOf(part.Image); img != nil && part.Ref == "" {
			job := &v1.Job{Spec: part.JobSpec}
			job.Name = part.Name
			f.jobs = append(f.jobs, &devJob{job: job, build: img.build})
		}
	}
	for _, w := range app.Spec.Workflows {
		for i, st := range w.Steps {
			if st.Function == nil {
				continue
			}
			if img := imageOf(st.Function.Image); img != nil {
				f.steps = append(f.steps, &devStep{index: i, name: v1.ObjectName(string(w.Name) + "-" + string(st.Name)), build: img.build})
			}
		}
	}
	return f
}

// devAppSecrets is each Secret app declares, each key from the shell, else the envFile, else dev.env, as standalone dev
// creates a Function's (ADR-0254 Decision 5), tagged as dev's. A key none holds stops dev, naming the three places.
func devAppSecrets(op string, app *v1.App, src devSecretSources) ([]v1.Object, error) {
	var out []v1.Object
	for _, decl := range app.Spec.Secrets {
		if decl.Defines() {
			continue // the App writes its own Store, which starts empty (ADR-0379 Decision 13)
		}
		data := make(map[string][]byte, len(decl.Keys))
		for _, k := range decl.Keys {
			v, ok := src.lookup(k)
			if !ok {
				return nil, src.missing(op, "App "+string(app.Name), string(decl.Name), k)
			}
			data[k] = []byte(v)
		}
		obj, _ := v1.NewObject(v1.KindSecret)
		sec := obj.(*v1.Secret)
		sec.Name, sec.Namespace, sec.ResourceGroup = decl.Name, app.Namespace, app.ResourceGroup
		sec.Tags = v1.Tags{devManagedTag: devManagedBy}
		sec.Spec.Data = data
		out = append(out, sec)
	}
	return out, nil
}

// withoutDefined is app with only the Secret declarations no --apply document defines: dev leaves those to the
// document (Decision 6).
func withoutDefined(app *v1.App, docs []v1.Object) *v1.App {
	out := *app
	out.Spec.Secrets = slices.DeleteFunc(slices.Clone(app.Spec.Secrets), func(decl v1.SecretDeclaration) bool {
		return slices.ContainsFunc(docs, func(o v1.Object) bool {
			return o.GroupVersionKind().Kind == v1.KindSecret && o.GetName() == decl.Name
		})
	})
	return &out
}

// appKeypairName is the name dev derives the S3 keypair over for app (Decision 11): its first function part, else
// devAppKeypairName.
func appKeypairName(app *v1.App) string {
	for _, part := range app.Spec.Functions {
		if part.Name != "" {
			return string(part.Name)
		}
	}
	return devAppKeypairName
}

// appDevEnvName is the keypair name of the App template at dir (Decision 11), from the stand-in render with cfg's
// values files: no build is read and no platform starts.
func appDevEnvName(op, dir string, cfg devConfig) (string, error) {
	stage, err := os.MkdirTemp("", "funcdctl-dev-")
	if err != nil {
		return "", fault.Wrapf(err, fault.Internal, op, "create a template snapshot")
	}
	defer func() { _ = os.RemoveAll(stage) }()
	processDir, err := devStateDir(cfg, dir)
	if err != nil {
		return "", err
	}
	s := &devAppSession{dir: dir, cfg: cfg, stage: stage, persist: stateRoot(processDir)}
	t, err := s.loadTemplate(op)
	if err != nil {
		return "", err
	}
	values, err := readValues(cfg.values)
	if err != nil {
		return "", err
	}
	t.Registry = "oci-layout://" + filepath.Join(stage, "oci")
	_, _, app, err := probeImages(t, template.RenderInput{Namespace: devNamespace, Values: values})
	if err != nil {
		return "", err
	}
	return appKeypairName(app), nil
}

// apply applies d in order: the --apply documents as folder mode applies a folder, then the Secrets and the App. Once
// it all applied, it deletes what the last apply held that d no longer does (Decision 7).
func (s *devAppSession) apply(ctx context.Context, op string, c *sdk.Client, d devAppDesired) (devApply, error) {
	if len(d.docs) > 0 {
		if err := applyOrdered(ctx, op, c, s.admin, d.docs); err != nil {
			return devApply{}, err
		}
	}
	r, err := applyDevApp(ctx, c, d.app, d.secrets)
	if err != nil {
		return devApply{}, err
	}
	s.applied = pruneRemoved(ctx, c, s.admin, s.applied, slices.Concat(d.docs, d.secrets), true, s.logger)
	return r, nil
}

// devApply is what applyDevApp did: whether it applied the App, and the revision number and Ready line a follow of
// its new revision starts from.
type devApply struct {
	applied bool
	n0      int64
	ready   string
}

// applyDevApp applies the Secrets, then the App unless the stored App already holds its spec.
func applyDevApp(ctx context.Context, c *sdk.Client, app *v1.App, secrets []v1.Object) (devApply, error) {
	for _, sec := range secrets {
		if err := applyDesired(ctx, c, sec); err != nil {
			return devApply{}, err
		}
	}
	for attempt := 1; ; attempt++ {
		stored, err := storedApp(ctx, c, app.Namespace, app.Name)
		if err != nil {
			return devApply{}, err
		}
		var r devApply
		if stored != nil {
			app.ResourceGroup, r.ready = stored.ResourceGroup, readyLine(stored)
			if r.n0, err = revisionNumber(stored); err != nil {
				return devApply{}, err
			}
			app.Spec.Paused = stored.Spec.Paused
			same, serr := sameAppSpec(stored.Spec, app.Spec)
			if serr != nil || same {
				return devApply{}, serr
			}
			app.ResourceVersion = stored.ResourceVersion
		}
		_, err = c.Apply(ctx, app)
		if fault.KindOf(err) == fault.Conflict && attempt < applyAttempts {
			continue
		}
		r.applied = err == nil
		return r, err
	}
}

// follow follows app's new revision in the background and cancels the follow of the one before: the App reconciler
// switches only its latest revision. A revision that fails is reported and dev keeps running, so its author can save a
// fix or run funcdctl app retry.
func (s *devAppSession) follow(ctx context.Context, a *cli, c *sdk.Client, app *v1.App, r devApply, done func() string) {
	if s.cancelFollow != nil {
		s.cancelFollow()
	}
	fctx, cancel := context.WithCancel(ctx)
	s.cancelFollow = cancel
	go func() {
		if err := a.waitDeployEvery(fctx, c, app, r.n0, r.ready, devFollowPoll, nil, false); err != nil {
			if fctx.Err() == nil {
				s.logger.Warn("the new revision did not become current; save a fix, or run funcdctl app retry", "error", err)
			}
			return
		}
		if s.live != nil {
			s.live.current(app)
		}
		_ = a.writef("%s\n", done())
	}()
}

// watch polls every input at devReloadPoll (ADR-0247 Decision 8's polling) and redeploys the App once one changed and
// the inputs read the same on two polls in a row (devSettle); a failed reload is reported and the last App keeps
// running. Each new revision is followed in the background, and a newer one cancels that follow: the App reconciler
// switches only its latest revision, so a fix saved while a broken revision waits rolls at once.
func (s *devAppSession) watch(ctx context.Context, op string, a *cli, c *sdk.Client, done chan<- struct{}) {
	defer close(done)
	t := time.NewTicker(devReloadPoll)
	defer t.Stop()
	defer func() {
		if s.cancelFollow != nil {
			s.cancelFollow()
		}
	}()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
		// The config file is an input too (ADR-0254 Decision 6): its build, values, apply or env, or its envFile's
		// contents, redeploy; another key asks for a restart.
		forced := s.cfg.file.reloadFile(op, &s.cfg.secrets, s.logger.Warn)
		if forced {
			s.cfg.file.mergeAppKeys(&s.cfg)
		}
		stamp, err := s.inputsStamp()
		if err != nil || !s.settle.ready(stamp, stamp != s.stamp || forced) {
			continue
		}
		s.stamp = stamp
		start := time.Now()
		var r devApply
		d, err := s.prepare(ctx, op, true)
		if err == nil {
			r, err = s.apply(ctx, op, c, d)
		}
		if err != nil {
			if ctx.Err() == nil {
				s.logger.Warn("reload failed; the last App keeps running", "error", err)
			}
			continue
		}
		if !r.applied {
			continue
		}
		s.follow(ctx, a, c, d.app, r, func() string { return fmt.Sprintf("reloaded in %s", time.Since(start).Round(time.Millisecond)) })
	}
}

// appRevision is the App's latest revision as the control plane stores it, for the banner (Decision 11).
func (d *devInstance) appRevision() string {
	ctx, cancel := context.WithTimeout(context.Background(), appRevisionTimeout)
	defer cancel()
	stored, err := storedApp(ctx, d.client, d.app.Namespace, d.app.Name)
	switch {
	case err != nil || stored == nil:
		return "no revision yet"
	case stored.Status.CurrentRevision != "":
		return "revision " + string(stored.Status.CurrentRevision)
	case stored.Status.LatestRevision != "":
		return "revision " + string(stored.Status.LatestRevision) + " (rolling out)"
	}
	return "no revision yet"
}

// appEndpoints are the banner's lines for the App: each Route's paths and each Site's URL on the gateway, a line that
// names no host on the shown gateway URL, a LAN address's under --lan (ADR-0361 Decision 3, amended 2026-11-27). A line
// with a host names the address browsers reach that host at: its rule answers only there.
func (d *devInstance) appEndpoints() [][2]string {
	var out [][2]string
	add := func(name, host, path string) {
		if host == "" {
			out = append(out, [2]string{name, d.shownGatewayURL() + path})
			return
		}
		port := 0
		if u, err := neturl.Parse(d.gatewayURL); err == nil {
			port, _ = strconv.Atoi(u.Port())
		}
		out = append(out, [2]string{name, d.server.callbacks(port).Origin(host) + path})
	}
	for _, r := range d.app.Spec.Routes {
		for _, rule := range r.Rules {
			add("route", r.Host, rule.Path)
		}
	}
	for _, si := range d.app.Spec.Sites {
		if si.Name == "" {
			continue
		}
		add("site", si.Ingress.Host, v1.IngressPath(&si.Ingress.Ingress, v1.KindSite, si.Name))
	}
	return out
}

// shortDigest is a digest cut to its algorithm and first 12 hex digits, for a log line.
func shortDigest(d string) string {
	if len(d) > len("sha256:")+12 {
		return d[:len("sha256:")+12]
	}
	return d
}
