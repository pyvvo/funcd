package main

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"maps"
	"os"
	"slices"
	"strconv"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/spf13/cobra"
	"sigs.k8s.io/yaml"

	"github.com/pyvvo/funcd/api/fault"
	v1 "github.com/pyvvo/funcd/api/types/v1alpha1"
	appctl "github.com/pyvvo/funcd/internal/app"
	"github.com/pyvvo/funcd/internal/app/template"
	"github.com/pyvvo/funcd/internal/artifact"
	"github.com/pyvvo/funcd/internal/gc"
	"github.com/pyvvo/funcd/pkg/sdk"
)

// appCmd groups the App verbs of ADR-0200 Decision 9, ADR-0212 Decision 9, ADR-0214 Decision 7, ADR-0217 and ADR-0218:
// history reads an App's AppRevisions, rollback re-applies an earlier revision's spec, and pause and resume set
// spec.paused, each as an ordinary apply, so the App admission runs again with the caller's rights; retry calls a
// failed hook again; render, deploy and delete work from a template directory or a pushed template on the client, and
// lock pins a template's images.
func (a *cli) appCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "app",
		Short: "Manage Apps (render|deploy|delete|lock|history|rollback|pause|resume|retry)",
	}
	cmd.AddCommand(a.appRenderCmd(), a.appDeployCmd(), a.appDeleteCmd(), a.appLockCmd(), a.appHistoryCmd(),
		a.appRollbackCmd(), a.appPauseCmd("pause", true), a.appPauseCmd("resume", false), a.appRetryCmd())
	return cmd
}

// appRetryCmd starts again the failed hook of the App's latest revision (ADR-0214 Decision 7); it does not wait for
// the call, and the App's passes continue the rollout once it succeeds.
func (a *cli) appRetryCmd() *cobra.Command {
	var ns string
	cmd := &cobra.Command{
		Use:   "retry <app>",
		Short: "Call the App's failed hook again (the rollout continues once it succeeds)",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			c, err := a.sdkClient()
			if err != nil {
				return err
			}
			name := v1.ObjectName(args[0])
			if err := c.RetryApp(cmd.Context(), v1.NamespaceName(nsOrDefault(ns)), name); err != nil {
				return err
			}
			return a.writef("retrying the failed hook of %s\n", name)
		},
	}
	cmd.Flags().StringVarP(&ns, "namespace", "n", "", "namespace (default: default)")
	return cmd
}

func (a *cli) appHistoryCmd() *cobra.Command {
	var ns, output string
	cmd := &cobra.Command{
		Use:   "history <app>",
		Short: "List an App's revisions by number (REVISION, VERSION, PHASE, STAMPED)",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			if err := checkOutput("funcdctl app history", output, "json"); err != nil {
				return err
			}
			c, err := a.sdkClient()
			if err != nil {
				return err
			}
			revs, err := appHistory(cmd.Context(), c, v1.NamespaceName(nsOrDefault(ns)), v1.ObjectName(args[0]))
			if err != nil {
				return err
			}
			if output == "json" {
				objs := make([]v1.Object, len(revs))
				for i, r := range revs {
					objs[i] = r
				}
				return a.renderList(objs, true)
			}
			return a.renderAppHistory(revs)
		},
	}
	cmd.Flags().StringVarP(&ns, "namespace", "n", "", "namespace (default: default)")
	cmd.Flags().StringVarP(&output, "output", "o", "", "output format: json")
	return cmd
}

// appHistory returns app's AppRevisions by number: those whose spec.app.name is app and, while the App exists, whose
// controller is its UID, so the revisions of a deleted namesake that the GC has not collected yet are left out.
func appHistory(ctx context.Context, c *sdk.Client, ns v1.NamespaceName, app v1.ObjectName) ([]*v1.AppRevision, error) {
	var uid v1.UID
	switch obj, err := c.Get(ctx, v1.KindApp, ns, app); {
	case err == nil:
		uid = obj.GetObjectMeta().UID
	case fault.KindOf(err) != fault.NotFound:
		return nil, err
	}
	objs, err := c.List(ctx, v1.KindAppRevision, ns)
	if err != nil {
		return nil, err
	}
	revs := make([]*v1.AppRevision, 0, len(objs))
	for _, o := range objs {
		r := o.(*v1.AppRevision)
		if r.Spec.App.Name != app || (uid != "" && !v1.ControlledBy(r.OwnerReferences, v1.KindApp, uid)) {
			continue
		}
		revs = append(revs, r)
	}
	slices.SortFunc(revs, func(x, y *v1.AppRevision) int { return cmp.Compare(x.Spec.Number, y.Spec.Number) })
	return revs, nil
}

// renderAppHistory prints the history table. The version is the user's free label, so it passes through termSafe,
// which also escapes a tab that would shift the columns.
func (a *cli) renderAppHistory(revs []*v1.AppRevision) error {
	var rows strings.Builder
	rows.WriteString("REVISION\tVERSION\tPHASE\tSTAMPED\n")
	for _, r := range revs {
		rows.WriteString(strconv.FormatInt(r.Spec.Number, 10) + "\t" + orDash(termSafe(r.Spec.Spec.Version)) + "\t" +
			orDash(string(r.Status.Phase)) + "\t" + r.CreationTime.String() + "\n")
	}
	tw := tabwriter.NewWriter(a.out, 0, 0, 3, ' ', 0)
	if _, err := io.WriteString(tw, rows.String()); err != nil {
		return fault.Internalf("funcdctl app history", "write output: %v", err)
	}
	if err := tw.Flush(); err != nil {
		return fault.Internalf("funcdctl app history", "write output: %v", err)
	}
	return nil
}

func orDash(s string) string {
	if s == "" {
		return "-"
	}
	return s
}

func (a *cli) appRollbackCmd() *cobra.Command {
	var ns string
	var dryRun bool
	cmd := &cobra.Command{
		Use:   "rollback <app> <n>",
		Short: "Apply the spec of the App's revision n again (the App reconciler stamps it as a new revision)",
		Args:  cobra.ExactArgs(2),
		RunE: func(cmd *cobra.Command, args []string) error {
			const op = "funcdctl app rollback"
			n, err := strconv.ParseInt(args[1], 10, 64)
			if err != nil || n < 1 {
				return fault.Invalidf(op, "revision %q is not a positive integer", args[1])
			}
			c, err := a.sdkClient()
			if err != nil {
				return err
			}
			ctx, namespace, appName := cmd.Context(), v1.NamespaceName(nsOrDefault(ns)), v1.ObjectName(args[0])
			name := v1.AppRevisionName(appName, n)
			revObj, err := c.Get(ctx, v1.KindAppRevision, namespace, name)
			if fault.KindOf(err) == fault.NotFound {
				return fault.Wrapf(err, fault.NotFound, op,
					"AppRevision %s does not exist: it was never stamped, or app.revisionHistory pruned it", name)
			}
			if err != nil {
				return err
			}
			rev := revObj.(*v1.AppRevision)
			applied, err := applyRead(ctx, c, v1.KindApp, namespace, appName, func(obj v1.Object) (bool, error) {
				app := obj.(*v1.App)
				if !v1.ControlledBy(rev.OwnerReferences, v1.KindApp, app.UID) {
					return false, fault.Conflictf(op,
						"AppRevision %s is not a revision of App %s (uid %s): its controller is another App", name, appName, app.UID)
				}
				same, err := sameAppSpec(app.Spec, rev.Spec.Spec)
				if same || err != nil {
					return false, err
				}
				paused := app.Spec.Paused
				app.Spec = rev.Spec.Spec
				app.Spec.Paused = paused
				return true, nil
			}, applyOptions(dryRun)...)
			switch {
			case err != nil:
				return err
			case applied == nil:
				return a.writef("no change: App %s already has the spec of %s\n", appName, name)
			case dryRun:
				return a.printDryRun(applied)
			}
			return a.writef("applied App %s with the spec of %s\n", appName, name)
		},
	}
	cmd.Flags().StringVarP(&ns, "namespace", "n", "", "namespace (default: default)")
	cmd.Flags().BoolVar(&dryRun, "dry-run", false, "admit the rollback and store nothing; print what it would do")
	return cmd
}

// applyOptions are the Apply options of a command's --dry-run.
func applyOptions(dryRun bool) []sdk.ApplyOption {
	if dryRun {
		return []sdk.ApplyOption{sdk.DryRun()}
	}
	return nil
}

// printDryRun prints a dry-run answer: would apply <Kind>/<name>, then an App's plan lines (ADR-0220 Contracts).
func (a *cli) printDryRun(obj v1.Object) error {
	if err := a.writef("would apply %s/%s\n", obj.GroupVersionKind().Kind, obj.GetName()); err != nil {
		return err
	}
	app, ok := obj.(*v1.App)
	if !ok {
		return nil
	}
	for _, l := range planLines(app.Status.Plan) {
		if err := a.writef("  %s\n", l); err != nil {
			return err
		}
	}
	return nil
}

// planLines are a plan's lines: revision <name>, then <action> <Kind>/<name> per part (stop with no action, its reason
// in parentheses when set), then hook <name> per hook; no change when the plan names no revision and no part.
func planLines(p *v1.AppPlan) []string {
	if p == nil {
		return nil
	}
	if p.Revision == "" && len(p.Parts) == 0 {
		return []string{"no change"}
	}
	var out []string
	if p.Revision != "" {
		out = append(out, "revision "+string(p.Revision))
	}
	for _, part := range p.Parts {
		l := fmt.Sprintf("%s %s/%s", cmp.Or(string(part.Action), "stop"), part.Kind, part.Name)
		if part.Reason != "" {
			l += " (" + part.Reason + ")"
		}
		out = append(out, l)
	}
	for _, h := range p.Hooks {
		out = append(out, "hook "+h)
	}
	return out
}

// sameAppSpec compares the two specs as the App reconciler's stamp does (ADR-0200 Decision 3, ADR-0212 Decision 3):
// json.Marshal of the typed spec without its pause, byte for byte.
func sameAppSpec(x, y v1.AppSpec) (bool, error) {
	bx, err := json.Marshal(x.WithoutPause())
	if err != nil {
		return false, fault.Internalf("funcdctl app rollback", "marshal the App spec: %v", err)
	}
	by, err := json.Marshal(y.WithoutPause())
	if err != nil {
		return false, fault.Internalf("funcdctl app rollback", "marshal the revision spec: %v", err)
	}
	return bytes.Equal(bx, by), nil
}

// deployPoll paces the deploy and delete wait loops (ADR-0217 Decisions 8 and 9).
const deployPoll = time.Second

// templateFlags are the flags render and deploy share (ADR-0217 Decisions 7 and 8).
type templateFlags struct {
	name, namespace, group string
	values                 []string
}

func (f *templateFlags) bind(cmd *cobra.Command) {
	cmd.Flags().StringVar(&f.name, "name", "", "the App's name (default: app.yaml's name)")
	cmd.Flags().StringVarP(&f.namespace, "namespace", "n", "", "namespace (default: default)")
	cmd.Flags().StringVar(&f.group, "resource-group", "", "resource group (default: the App's name, or the stored App's group)")
	cmd.Flags().StringArrayVarP(&f.values, "values", "f", nil, "a values file; repeat it to merge files in order")
}

// load loads the template at src and the values files (ADR-0218 Decision 7): src is a directory when one exists at
// that path, otherwise a registry ref. A directory without app.lock gets a lock resolved now, and one with a lock is
// checked for moved tags; the notes and warnings go to errOut, never into the App.
func (f *templateFlags) load(ctx context.Context, a *cli, errOut io.Writer, src string) (*template.Template, template.RenderInput, error) {
	values, err := readValues(f.values)
	if err != nil {
		return nil, template.RenderInput{}, err
	}
	var t *template.Template
	if fi, serr := os.Stat(src); serr == nil && fi.IsDir() {
		if t, err = template.Load(src); err == nil {
			err = a.pinDir(ctx, errOut, src, t, values)
		}
	} else {
		t, err = pullTemplate(ctx, errOut, src)
	}
	if err != nil {
		return nil, template.RenderInput{}, err
	}
	return t, template.RenderInput{
		Name:          cmp.Or(v1.ObjectName(f.name), t.Name),
		Namespace:     v1.NamespaceName(nsOrDefault(f.namespace)),
		ResourceGroup: v1.ResourceGroupName(f.group),
		Values:        values,
	}, nil
}

func readValues(paths []string) ([]json.RawMessage, error) {
	values := make([]json.RawMessage, 0, len(paths))
	for _, path := range paths {
		raw, err := template.ReadValues(path)
		if err != nil {
			return nil, err
		}
		values = append(values, raw)
	}
	return values, nil
}

// pinDir readies the lock of a template directory (ADR-0218 Decisions 4 and 5): with app.lock, a stale lock is
// refused and each tag that now names another digest is reported; without one, a lock is resolved as funcdctl app
// lock does, used and reported, and nothing is written.
func (a *cli) pinDir(ctx context.Context, errOut io.Writer, dir string, t *template.Template, values []json.RawMessage) error {
	if t.Lock != nil {
		if err := template.CheckLock(t); err != nil {
			return err
		}
	}
	registry, err := template.EvalRegistry(t, values, false)
	if err != nil {
		return err
	}
	if t.Lock != nil {
		for _, w := range template.Moved(ctx, t, registry, a.images) {
			if err := fprintf(errOut, "%s\n", termSafe(w)); err != nil {
				return err
			}
		}
		return nil
	}
	if t.Lock, err = template.Lock(ctx, t, registry, a.images); err != nil {
		return err
	}
	if err := fprintf(errOut, "note: %s has no app.lock, so its images were resolved now: funcdctl app lock pins them\n", dir); err != nil {
		return err
	}
	return printLock(errOut, "resolved ", t.Lock)
}

// printLock prints one line per image of lock, in name order: the name, the version and the digest.
func printLock(w io.Writer, prefix string, lock map[string]template.LockedImage) error {
	for _, name := range slices.Sorted(maps.Keys(lock)) {
		if err := fprintf(w, "%s%s %s %s\n", prefix, name, lock[name].Version, lock[name].Digest); err != nil {
			return err
		}
	}
	return nil
}

// pullTemplate resolves a template ref, pulls the template by its digest into a temporary directory and loads it; a
// pushed template must hold app.lock. The directory is removed on return.
func pullTemplate(ctx context.Context, errOut io.Writer, ref string) (*template.Template, error) {
	const op = "funcdctl app"
	digest, err := artifact.ResolveTemplate(ctx, ref)
	if err != nil {
		return nil, err
	}
	pinned := ref
	if !strings.HasSuffix(ref, "@"+digest) {
		pinned += "@" + digest
	}
	if err := fprintf(errOut, "template %s\n", pinned); err != nil {
		return nil, err
	}
	dir, err := os.MkdirTemp("", "funcd-template")
	if err != nil {
		return nil, fault.Wrapf(err, fault.Internal, op, "create a directory for the template")
	}
	defer func() { _ = os.RemoveAll(dir) }()
	if err := artifact.PullTemplate(ctx, ref, digest, dir); err != nil {
		return nil, err
	}
	t, err := template.Load(dir)
	if err != nil {
		return nil, fault.Wrapf(err, fault.KindOf(err), op, "template %s", pinned)
	}
	if t.Lock == nil {
		return nil, fault.Invalidf(op, "template %s holds no app.lock: a pushed template is pinned", pinned)
	}
	return t, nil
}

// appLockCmd pins each image of a template directory to a version and a digest in its app.lock (ADR-0218 Decision 2).
func (a *cli) appLockCmd() *cobra.Command {
	var valueFiles []string
	cmd := &cobra.Command{
		Use:   "lock <dir>",
		Short: "Resolve each image of an App template to a version and a digest, and write them to its app.lock",
		Long: "Resolve each image of an App template to a version and a digest, and write them to its app.lock.\n\n" +
			"An exact entry resolves its tag; a range takes the highest version tag it accepts. The registry is the " +
			"template's registry value, from the -f files and the schema defaults. Any failure writes nothing.",
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			dir := args[0]
			t, err := template.Load(dir)
			if err != nil {
				return err
			}
			values, err := readValues(valueFiles)
			if err != nil {
				return err
			}
			registry, err := template.EvalRegistry(t, values, true)
			if err != nil {
				return err
			}
			lock, err := template.Lock(cmd.Context(), t, registry, a.images)
			if err != nil {
				return err
			}
			if err := template.WriteLock(dir, lock); err != nil {
				return err
			}
			return printLock(a.out, "", lock)
		},
	}
	cmd.Flags().StringArrayVarP(&valueFiles, "values", "f", nil, "a values file; repeat it to merge files in order")
	return cmd
}

func (a *cli) appRenderCmd() *cobra.Command {
	var f templateFlags
	var output string
	cmd := &cobra.Command{
		Use:   "render <dir|ref>",
		Short: "Render an App template into the App deploy would apply, and print it (YAML; -o json)",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			if err := checkOutput("funcdctl app render", output, "json"); err != nil {
				return err
			}
			t, in, err := f.load(cmd.Context(), a, cmd.ErrOrStderr(), args[0])
			if err != nil {
				return err
			}
			app, err := template.Render(t, in)
			if err != nil {
				return err
			}
			return a.printApp(app, output == "json")
		},
	}
	f.bind(cmd)
	cmd.Flags().StringVarP(&output, "output", "o", "", "output format: json")
	return cmd
}

// printApp prints a rendered App without its empty status, as YAML or JSON.
func (a *cli) printApp(app *v1.App, asJSON bool) error {
	const op = "funcdctl app render"
	b, err := json.Marshal(app)
	if err != nil {
		return fault.Internalf(op, "marshal the App: %v", err)
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(b, &fields); err != nil {
		return fault.Internalf(op, "re-read the App: %v", err)
	}
	delete(fields, "status")
	if asJSON {
		b, err = json.MarshalIndent(fields, "", "  ")
		b = append(b, '\n')
	} else {
		b, err = yaml.Marshal(fields)
	}
	if err != nil {
		return fault.Internalf(op, "marshal the App: %v", err)
	}
	return a.writef("%s", b)
}

func (a *cli) appDeployCmd() *cobra.Command {
	var f templateFlags
	var noWait, dryRun, waitLagging bool
	cmd := &cobra.Command{
		Use:   "deploy <dir|ref>",
		Short: "Render an App template, apply the App and wait until its new revision is current or failed",
		Long: "Render an App template, apply the App and wait until its new revision is current or failed.\n\n" +
			"One command deploys, upgrades and downgrades. On a terminal deploy draws a live view: a row per required App, " +
			"hook and part with its state, what it waits on and its time, and the revision's deadline. Elsewhere it prints " +
			"the revision it follows and each part whose state changes, a settled part's line ending with its time. It " +
			"exits 0 once the revision is current; 1 when it fails, when the App's spec changes " +
			"before it is stamped, or when the App is deleted. The server's app.upgradeTimeout bounds a rollout; an " +
			"interrupt stops the wait, not the rollout.\n\n" +
			"A Lagging part, such as a stack whose run waits for its approval, holds no rollout: deploy exits at the " +
			"switch and names each part that goes on, with the funcdctl get that shows it. With --wait-lagging it waits " +
			"past the switch until no part is Lagging or Pending.",
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			c, err := a.sdkClient()
			if err != nil {
				return err
			}
			t, in, err := f.load(cmd.Context(), a, cmd.ErrOrStderr(), args[0])
			if err != nil {
				return err
			}
			return a.deploy(cmd.Context(), c, t, in, deployWait{noWait: noWait, dryRun: dryRun, lagging: waitLagging})
		},
	}
	f.bind(cmd)
	cmd.Flags().BoolVar(&noWait, "no-wait", false, "return once the App is applied")
	cmd.Flags().BoolVar(&dryRun, "dry-run", false, "admit the App and store nothing; print what the deploy would do and wait for nothing")
	cmd.Flags().BoolVar(&waitLagging, "wait-lagging", false, "after the switch, wait until no part is Lagging or Pending, such as a stack whose run waits for its approval")
	cmd.MarkFlagsMutuallyExclusive("no-wait", "wait-lagging")
	cmd.MarkFlagsMutuallyExclusive("dry-run", "wait-lagging")
	return cmd
}

// deployWait is how far a deploy waits: not at all with noWait or dryRun, past the switch for its Lagging and Pending
// parts with lagging (ADR-0362 Decision 7, amended 2026-11-27).
type deployWait struct{ noWait, dryRun, lagging bool }

// deploy renders and applies the App unless the stored spec already equals it, retrying a conflict, then follows
// its revision (ADR-0217 Decision 8). A dry run applies it with sdk.DryRun even when the spec is equal, prints the
// answer and waits for nothing (ADR-0220 Decision 7).
func (a *cli) deploy(ctx context.Context, c *sdk.Client, t *template.Template, in template.RenderInput, wait deployWait) error {
	noWait, dryRun := wait.noWait, wait.dryRun
	if t.Addon != nil {
		if ok, err := a.deployAddon(ctx, c, t.Addon, in.Namespace, dryRun); err != nil || !ok {
			return err
		}
	}
	var (
		s      *deployStart
		answer v1.Object
		err    error
		v      *appView
	)
	if !dryRun && !noWait {
		v = newAppView(a.out, a.liveView(), time.Now)
		if v.live {
			// The plan line's dry run, before the apply: once the revision is stamped, a plan says nothing changes
			// (ADR-0362 Decision 2). A failed dry run draws no plan line.
			if _, planned, err := applyRendered(ctx, c, t, in, true); err == nil {
				if p, ok := planned.(*v1.App); ok {
					v.plan = p.Status.Plan
				}
			}
		}
	}
	for attempt := 1; ; attempt++ {
		s, answer, err = applyRendered(ctx, c, t, in, dryRun)
		if err == nil || fault.KindOf(err) != fault.Conflict || attempt == applyAttempts {
			break
		}
	}
	if err != nil {
		return err
	}
	if dryRun {
		return a.printDryRun(answer)
	}
	if s.same {
		held, err := revisionHolds(ctx, c, s.applied, s.n0)
		if err != nil {
			return err
		}
		if held {
			if err := a.writef("no change\n"); err != nil {
				return err
			}
		}
	}
	if noWait {
		return nil
	}
	return a.waitDeploy(ctx, c, s.applied, s.n0, s.ready, v, wait.lagging)
}

// liveView reports whether the App view draws live: on a terminal, or as a test sets it.
func (a *cli) liveView() bool {
	if a.live != nil {
		return a.live(a.out)
	}
	return liveTerminal(a.out)
}

// deployAddon readies the template's Addon before the App (ADR-0337 Decision 2) and reports whether the App goes on.
// An admin's deploy lists the Addons and takes the one of the template's kind, under any name: with none it creates
// the template's, with one whose spec differs it updates that one under its own name, and with one that agrees it
// writes nothing; a refused write applies no App. A developer, whom the list forbids, only checks that the kind is
// served in the namespace. A dry run sends the Addon's write with sdk.DryRun, and the App's dry run only when the kind
// is served.
func (a *cli) deployAddon(ctx context.Context, c *sdk.Client, want *v1.Addon, ns v1.NamespaceName, dryRun bool) (bool, error) {
	const op = "funcdctl app deploy"
	objs, err := c.List(ctx, v1.KindAddon, "")
	if fault.KindOf(err) == fault.Forbidden {
		_, err = c.List(ctx, v1.Kind(want.Spec.Kind()), ns)
		if fault.KindOf(err) == fault.NotFound {
			return false, fault.Invalidf(op, "Addon %s is not registered: an admin deploys this template first", want.Name)
		}
		return err == nil, err
	}
	if err != nil {
		return false, err
	}
	var cur *v1.Addon
	for _, o := range objs {
		if x, ok := o.(*v1.Addon); ok && v1.SameAddonKind(x.Spec.Kind(), want.Spec.Kind()) {
			cur = x
		}
	}
	w, verb := *want, "created"
	if cur != nil {
		same, err := sameAddonSpec(cur.Spec, want.Spec)
		if err != nil {
			return false, err
		}
		if same {
			return true, a.writef("unchanged Addon/%s\n", cur.Name)
		}
		w.Name, w.ResourceVersion, verb = cur.Name, cur.ResourceVersion, "updated"
	}
	answer, err := c.Apply(ctx, &w, applyOptions(dryRun)...)
	switch {
	case err != nil:
		return false, err
	case !dryRun:
		if err := a.writef("%s Addon/%s\n", verb, w.Name); err != nil {
			return false, err
		}
		return true, waitAddonRevision(ctx, c, answer)
	}
	if err := a.printDryRun(answer); err != nil {
		return false, err
	}
	if cur == nil {
		return false, a.writef("the App's dry run needs Addon/%s registered\n", w.Name)
	}
	return true, nil
}

// addonPoll paces the wait for an Addon's revision, which its reconciler stamps within one pass.
const addonPoll = 200 * time.Millisecond

// waitAddonRevision waits until the Addon a deploy wrote names the revision of its generation current, or that of a
// later write, so the App's new revision records it (ADR-0337 Decision 2, ADR-0339 Decision 3). An interrupt stops
// the wait, and the deploy applies no App.
func waitAddonRevision(ctx context.Context, c *sdk.Client, written v1.Object) error {
	a, ok := written.(*v1.Addon)
	if !ok {
		return fault.Internalf("funcdctl app deploy", "the Addon's answer is a %T", written)
	}
	for {
		obj, err := c.Get(ctx, v1.KindAddon, "", a.Name)
		if err != nil {
			return err
		}
		cur, ok := obj.(*v1.Addon)
		if ok && cur.Generation >= a.Generation && cur.Status.CurrentRevision == v1.AddonRevisionName(a.Name, cur.Generation) {
			return nil
		}
		if err := sleepCtx(ctx, addonPoll); err != nil {
			return err
		}
	}
}

// sameAddonSpec compares two Addon specs as sameAppSpec compares App specs: by the JSON of each typed spec.
func sameAddonSpec(x, y v1.AddonSpec) (bool, error) {
	bx, err := json.Marshal(x)
	if err != nil {
		return false, fault.Internalf("funcdctl app deploy", "marshal the stored Addon spec: %v", err)
	}
	by, err := json.Marshal(y)
	if err != nil {
		return false, fault.Internalf("funcdctl app deploy", "marshal the template's Addon spec: %v", err)
	}
	return bytes.Equal(bx, by), nil
}

// deployStart is what a deploy read and did before it waits: the App it rendered, the number n0 of the stored App's
// latestRevision, whether the stored spec already equaled the rendered one (so nothing was applied), and the stored
// App's Ready condition.
type deployStart struct {
	applied *v1.App
	n0      int64
	same    bool
	ready   string
}

// applyRendered reads the App, renders the template for it (the stored App's group unless --resource-group names
// another, which is refused) and applies the result on the read resourceVersion unless the stored spec equals it,
// and returns the apply's answer. The applied spec keeps the stored spec.paused, so a deploy never resumes an App
// (ADR-0212 Decision 9). A dry run applies even an equal spec, with sdk.DryRun.
func applyRendered(ctx context.Context, c *sdk.Client, t *template.Template, in template.RenderInput, dryRun bool) (*deployStart, v1.Object, error) {
	stored, err := storedApp(ctx, c, in.Namespace, in.Name)
	if err != nil {
		return nil, nil, err
	}
	s := &deployStart{}
	if stored != nil {
		if in.ResourceGroup != "" && in.ResourceGroup != stored.ResourceGroup {
			return nil, nil, fault.Invalidf("funcdctl app deploy", "--resource-group %s names another group than App %s's, %s",
				in.ResourceGroup, in.Name, stored.ResourceGroup)
		}
		in.ResourceGroup, s.ready = stored.ResourceGroup, readyLine(stored)
		if s.n0, err = revisionNumber(stored); err != nil {
			return nil, nil, err
		}
	}
	if s.applied, err = template.Render(t, in); err != nil {
		return nil, nil, err
	}
	if stored != nil {
		s.applied.Spec.Paused = stored.Spec.Paused
		if s.same, err = sameAppSpec(stored.Spec, s.applied.Spec); err != nil || (s.same && !dryRun) {
			return s, nil, err
		}
		s.applied.ResourceVersion = stored.ResourceVersion
	}
	answer, err := c.Apply(ctx, s.applied, applyOptions(dryRun)...)
	return s, answer, err
}

// storedApp gets the App, nil when it does not exist.
func storedApp(ctx context.Context, c *sdk.Client, ns v1.NamespaceName, name v1.ObjectName) (*v1.App, error) {
	obj, err := c.Get(ctx, v1.KindApp, ns, name)
	if fault.KindOf(err) == fault.NotFound {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return obj.(*v1.App), nil
}

// revisionNumber is the number of the App's status.latestRevision, 0 when it has none.
func revisionNumber(app *v1.App) (int64, error) {
	latest := app.Status.LatestRevision
	if latest == "" {
		return 0, nil
	}
	n, err := strconv.ParseInt(strings.TrimPrefix(string(latest), string(app.Name)+"-"), 10, 64)
	if err != nil {
		return 0, fault.Internalf("funcdctl app deploy", "App %s's latestRevision %q is not <app>-<number>", app.Name, latest)
	}
	return n, nil
}

// revisionHolds reports whether AppRevision <app>-<n> exists, is the App's, and holds the applied spec.
func revisionHolds(ctx context.Context, c *sdk.Client, applied *v1.App, n int64) (bool, error) {
	revs, err := appHistory(ctx, c, applied.Namespace, applied.Name)
	if err != nil {
		return false, err
	}
	rev, err := followed(revs, applied.Spec, n, n)
	return rev != nil, err
}

// followed is the highest revision numbered from n0 to latest that holds spec, or nil.
func followed(revs []*v1.AppRevision, spec v1.AppSpec, n0, latest int64) (*v1.AppRevision, error) {
	for i := len(revs) - 1; i >= 0; i-- {
		r := revs[i]
		if r.Spec.Number < n0 || r.Spec.Number > latest {
			continue
		}
		same, err := sameAppSpec(r.Spec.Spec, spec)
		if err != nil || same {
			return r, err
		}
	}
	return nil, nil
}

// waitDeploy follows the revision that holds the applied spec until it is current or failed. Once it follows one,
// it prints the revision's name and each child whose state or reason changed; it prints the App's Ready condition
// whenever it changes from ready, the one read before the apply, so a wait for a stamp (a hold, a paused App) is
// visible too. With lagging it goes on past the switch while a part is Lagging or Pending.
func (a *cli) waitDeploy(ctx context.Context, c *sdk.Client, applied *v1.App, n0 int64, ready string, v *appView, lagging bool) error {
	return a.waitDeployEvery(ctx, c, applied, n0, ready, deployPoll, v, lagging)
}

// waitDeployEvery is waitDeploy reading the App every poll; funcdctl dev follows a revision at a shorter pace and
// passes no view, so it prints the plain lines. A live view draws each poll; a view off a terminal times the lines.
func (a *cli) waitDeployEvery(ctx context.Context, c *sdk.Client, applied *v1.App, n0 int64, ready string, poll time.Duration, v *appView, lagging bool) error {
	const op = "funcdctl app deploy"
	w := &deployWatch{children: map[string]string{}, ready: ready, requires: map[v1.ObjectName]string{}}
	if v != nil {
		defer func() { _ = v.done() }()
		if !v.live {
			w.times = v.clock
		}
	}
	switched := false
	for first := true; ; first = false {
		if !first {
			if err := sleepCtx(ctx, poll); err != nil {
				return err
			}
		}
		app, err := storedApp(ctx, c, applied.Namespace, applied.Name)
		if err != nil {
			return err
		}
		if app == nil {
			return fault.NotFoundf(op, "App %s was deleted while deploy waited", applied.Name)
		}
		latest, err := revisionNumber(app)
		if err != nil {
			return err
		}
		revs, err := appHistory(ctx, c, app.Namespace, app.Name)
		if err != nil {
			return err
		}
		rev, err := followed(revs, applied.Spec, n0, latest)
		if err != nil {
			return err
		}
		if rev == nil {
			same, err := sameAppSpec(app.Spec, applied.Spec)
			if err != nil {
				return err
			}
			if !same {
				return fault.Conflictf(op, "App %s's spec changed before a revision of this deploy was stamped", app.Name)
			}
		}
		if err := a.show(ctx, c, w, v, app, rev); err != nil {
			return err
		}
		switch {
		case rev == nil:
		case app.Status.CurrentRevision == rev.Name:
			if !lagging || !slices.ContainsFunc(app.Status.Children, stillWaits) {
				return nil
			}
			switched = true
		case switched:
			return nil // a later revision replaced this one after its switch
		case rev.Status.Phase == v1.PhaseFailed:
			c := failedCondition(rev)
			return fault.Conflictf(op, "AppRevision %s failed: %s: %s", rev.Name, c.Reason, c.Message)
		}
	}
}

// deployWatch is what a deploy has printed: the revision it follows, each child's state, each requirement's state
// and the App's Ready. times, when set, times each child and ends a settled child's line with it (ADR-0362
// Decision 6); funcdctl dev sets none.
type deployWatch struct {
	following v1.ObjectName
	children  map[string]string
	requires  map[v1.ObjectName]string
	ready     string
	times     func(id string, done bool) string
	required  map[v1.ObjectName]*v1.App
}

// stillWaits is a part that --wait-lagging waits for past the switch: one that lags, or one Pending, as a part is once
// its wait ends and it is written (ADR-0362 Decision 7, amended 2026-11-27).
func stillWaits(c v1.AppChild) bool {
	return c.State == v1.AppChildLagging || c.State == v1.AppChildPending
}

// show shows one poll: the live view's draw, else the lines, which read the required Apps when they are timed.
func (a *cli) show(ctx context.Context, c *sdk.Client, w *deployWatch, v *appView, app *v1.App, rev *v1.AppRevision) error {
	if v != nil && v.live {
		return v.poll(ctx, c, app, rev)
	}
	if v != nil {
		v.app = app // done names the parts that lag at the exit (ADR-0362 Decision 6, amended 2026-11-27)
	}
	if w.times != nil && len(app.Spec.Requires) > 0 {
		var err error
		if w.required, err = requiredApps(ctx, c, app); err != nil {
			return err
		}
	}
	return a.report(w, app, rev)
}

// report prints what changed since the last poll: each requirement whose state changed, when the lines are timed,
// then the followed revision and its children, when rev is set, then the App's Ready condition.
func (a *cli) report(w *deployWatch, app *v1.App, rev *v1.AppRevision) error {
	if w.times != nil {
		for _, e := range app.Spec.Requires {
			state := cmp.Or(appctl.Unmet(e, w.required[e.App]), "met")
			if w.requires[e.App] == state {
				continue
			}
			w.requires[e.App] = state
			if err := a.writef("App/%s requires App/%s: %s\n", app.Name, e.App, termSafe(state)); err != nil {
				return err
			}
		}
	}
	if rev != nil {
		if rev.Name != w.following {
			w.following = rev.Name
			if err := a.writef("%s\n", rev.Name); err != nil {
				return err
			}
		}
		for _, ch := range app.Status.Children {
			id := string(ch.Kind) + "/" + string(ch.Name)
			state := strings.TrimSpace(string(ch.State) + " " + ch.Reason)
			var after string
			if w.times != nil {
				if done := ch.State == v1.AppChildReady || ch.State == v1.AppChildNotStarted; done {
					after = " after " + w.times(id, true)
				} else {
					w.times(id, false)
				}
			}
			if w.children[id] == state {
				continue
			}
			w.children[id] = state
			if err := a.writef("%s %s%s\n", id, termSafe(state), after); err != nil {
				return err
			}
		}
	}
	ready := readyLine(app)
	if ready == "" || ready == w.ready {
		return nil
	}
	w.ready = ready
	return a.writef("App/%s %s\n", app.Name, termSafe(ready))
}

// readyLine is the App's Ready condition as deploy prints it, "" when it has none.
func readyLine(app *v1.App) string {
	c, ok := app.Status.Conditions.Get("Ready")
	if !ok {
		return ""
	}
	return strings.TrimSpace("Ready=" + string(c.Status) + " " + c.Reason)
}

// failedCondition is why a revision failed: its Current condition when that carries a message (Superseded), else
// its ChildrenReady condition when False (the deadline's ChildNotReady naming the part), else Current.
func failedCondition(r *v1.AppRevision) v1.Condition {
	cur, _ := r.Status.Conditions.Get("Current")
	if c, ok := r.Status.Conditions.Get("ChildrenReady"); ok && c.Status == v1.ConditionFalse && cur.Message == "" {
		return c
	}
	return cur
}

func sleepCtx(ctx context.Context, d time.Duration) error {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}

func (a *cli) appDeleteCmd() *cobra.Command {
	var ns string
	var noWait bool
	cmd := &cobra.Command{
		Use:   "delete <app>",
		Short: "Delete an App, wait until the GC has removed its tree, and print what went and which stores stayed",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			c, err := a.sdkClient()
			if err != nil {
				return err
			}
			return a.deleteApp(cmd.Context(), c, v1.NamespaceName(nsOrDefault(ns)), v1.ObjectName(args[0]), noWait)
		},
	}
	cmd.Flags().StringVarP(&ns, "namespace", "n", "", "namespace (default: default)")
	cmd.Flags().BoolVar(&noWait, "no-wait", false, "return once the App is deleted")
	return cmd
}

// deleteApp notes the App's tree and its own stores, deletes the App, waits until the tree is gone and reports the
// stores left (ADR-0217 Decision 9).
func (a *cli) deleteApp(ctx context.Context, c *sdk.Client, ns v1.NamespaceName, name v1.ObjectName, noWait bool) error {
	app, err := storedApp(ctx, c, ns, name)
	if err != nil {
		return err
	}
	if app == nil {
		return fault.NotFoundf("funcdctl app delete", "App %s does not exist in namespace %s", name, ns)
	}
	stores := ownStores(app)
	tree := newAppTree(app)
	if _, err := tree.walk(ctx, c, ns); err != nil {
		return err
	}
	if err := c.Delete(ctx, v1.KindApp, ns, name); err != nil {
		return err
	}
	if noWait {
		return nil
	}
	v := newAppView(a.out, a.liveView(), time.Now)
	defer func() { _ = v.done() }()
	all, err := a.waitTreeGone(ctx, c, ns, name, tree, v)
	if err != nil {
		return err
	}
	var kept []v1.ObjectRef
	for _, s := range stores {
		_, err := c.Get(ctx, s.Kind, ns, s.Name)
		switch {
		case err == nil:
			kept = append(kept, s)
			if v.live {
				continue
			}
			if err := a.writef("kept %s/%s\n", s.Kind, s.Name); err != nil {
				return err
			}
		case fault.KindOf(err) != fault.NotFound:
			return err
		}
	}
	if v.live {
		return v.remove(name, all, nil, kept)
	}
	return nil
}

// ownStores are the stores the App defines by name in its kv, buckets, sql and secrets entries; a ref store is not the
// App's, nor is a Secret it only declares.
func ownStores(app *v1.App) []v1.ObjectRef {
	var stores []v1.ObjectRef
	for _, e := range app.Spec.KV {
		if e.Ref == "" {
			stores = append(stores, v1.ObjectRef{Kind: v1.KindKVStore, Namespace: app.Namespace, Name: e.Name})
		}
	}
	for _, e := range app.Spec.Buckets {
		if e.Ref == "" {
			stores = append(stores, v1.ObjectRef{Kind: v1.KindBucket, Namespace: app.Namespace, Name: e.Name})
		}
	}
	for _, e := range app.Spec.SQL {
		if e.Ref == "" {
			stores = append(stores, v1.ObjectRef{Kind: v1.KindSQLDatabase, Namespace: app.Namespace, Name: e.Name})
		}
	}
	for _, d := range app.Spec.Secrets {
		if d.Defines() {
			stores = append(stores, v1.ObjectRef{Kind: v1.KindSecret, Namespace: app.Namespace, Name: d.Name})
		}
	}
	return stores
}

// waitTreeGone walks the tree every deployPoll, noting new descendants, until none is left, and returns every object
// it noted. A live view draws each object deleted or waiting with its reason; off a terminal it prints each noted
// object as it goes, ending "after <d>", and, once each, what a poll that removed nothing still found (ADR-0362
// Decisions 3 and 6). Each object's time counts from the delete.
func (a *cli) waitTreeGone(ctx context.Context, c *sdk.Client, ns v1.NamespaceName, name v1.ObjectName, tree *appTree, v *appView) ([]v1.ObjectRef, error) {
	waiting := map[treeKey]bool{}
	var all []v1.ObjectRef
	for len(tree.noted) > 0 {
		if err := sleepCtx(ctx, deployPoll); err != nil {
			return nil, err
		}
		present, err := tree.walk(ctx, c, ns)
		if err != nil {
			return nil, err
		}
		var left []treeKey
		here := map[v1.ObjectRef]v1.Object{}
		for _, k := range tree.noted {
			id := string(k.kind) + "/" + string(k.name)
			if _, timed := v.since[id]; !timed {
				v.since[id] = v.start
			}
			if !slices.Contains(all, k.ref()) {
				all = append(all, k.ref())
			}
			if o, ok := present[k.ref()]; ok && o.GetObjectMeta().UID == k.uid {
				left = append(left, k)
				here[k.ref()] = o
			} else if !v.live {
				if err := a.writef("deleted %s after %s\n", id, v.clock(id, true)); err != nil {
					return nil, err
				}
			}
		}
		removed := len(left) < len(tree.noted)
		tree.noted = left
		if v.live {
			if err := v.remove(name, all, here, nil); err != nil {
				return nil, err
			}
			continue
		}
		for _, k := range left {
			if removed || waiting[k] {
				continue
			}
			waiting[k] = true
			if err := a.writef("waiting %s/%s\n", k.kind, k.name); err != nil {
				return nil, err
			}
		}
	}
	return all, nil
}

// treeKinds are the child kinds gc.Pairs reaches from App, Secret excluded (newAppTree), in the order the pairs list
// them. AddonObject is left out too: the SDK reaches an add-on object only at its kind's plural (addonKinds).
func treeKinds() []v1.Kind {
	var kinds []v1.Kind
	seen := map[v1.Kind]bool{v1.KindApp: true}
	for frontier := []v1.Kind{v1.KindApp}; len(frontier) > 0; frontier = frontier[1:] {
		for _, p := range gc.Pairs() {
			if p.Owner == frontier[0] && !seen[p.Child] && p.Child != v1.KindSecret && p.Child != v1.KindAddonObject {
				seen[p.Child] = true
				kinds = append(kinds, p.Child)
				frontier = append(frontier, p.Child)
			}
		}
	}
	return kinds
}

// treeKey is one object of an App's tree.
type treeKey struct {
	kind v1.Kind
	name v1.ObjectName
	uid  v1.UID
}

func (k treeKey) ref() v1.ObjectRef { return v1.ObjectRef{Kind: k.kind, Name: k.name} }

// appTree is an App's tree: every object controlled by the App or, transitively, by an object of the tree.
type appTree struct {
	kinds  []v1.Kind
	addons []v1.Kind
	owners map[v1.UID]v1.Kind
	noted  []treeKey
}

// newAppTree is app's tree before its first walk, which lists the Secrets only for an App with a Store among its parts
// (ADR-0379 Decision 8): deleting any other App takes no right on them.
func newAppTree(app *v1.App) *appTree {
	t := &appTree{kinds: treeKinds(), addons: addonKinds(app), owners: map[v1.UID]v1.Kind{app.UID: v1.KindApp}}
	if slices.ContainsFunc(app.Spec.Secrets, v1.SecretDeclaration.Defines) ||
		slices.ContainsFunc(app.Status.Children, func(c v1.AppChild) bool { return c.Kind == v1.KindSecret }) {
		t.kinds = append(t.kinds, v1.KindSecret)
	}
	return t
}

// addonKinds are the add-on kinds of an App's parts: those its addons entries name and those its status.children
// lines name, a kind that is not funcd's, so a dropped entry still pruning is waited for (ADR-0337 Decision 6).
func addonKinds(app *v1.App) []v1.Kind {
	var out []v1.Kind
	add := func(k string) {
		if k != "" && !slices.ContainsFunc(out, func(x v1.Kind) bool { return v1.SameAddonKind(string(x), k) }) {
			out = append(out, v1.Kind(k))
		}
	}
	for _, e := range app.Spec.Addons {
		add(e.Kind)
	}
	for _, c := range app.Status.Children {
		if c.Kind.Validate() != nil {
			add(string(c.Kind))
		}
	}
	return out
}

// walk lists each kind of the tree in the namespace, each add-on kind at its plural, notes every object a noted owner
// controls until no new owner appears, and returns each object present. An owner is known by the kind its children's
// references name.
func (t *appTree) walk(ctx context.Context, c *sdk.Client, ns v1.NamespaceName) (map[v1.ObjectRef]v1.Object, error) {
	var objs []v1.Object
	present := map[v1.ObjectRef]v1.Object{}
	for _, k := range slices.Concat(t.kinds, t.addons) {
		list, err := c.List(ctx, k, ns)
		if fault.KindOf(err) == fault.NotFound && slices.Contains(t.addons, k) {
			continue // no Addon registers the kind any longer, and no object of it is left
		}
		if err != nil {
			return nil, err
		}
		list = slices.DeleteFunc(list, func(o v1.Object) bool { s, ok := o.(*v1.Secret); return ok && !s.IsStore() })
		for _, o := range list {
			m := o.GetObjectMeta()
			present[v1.ObjectRef{Kind: k, Name: m.Name}] = o
		}
		objs = append(objs, list...)
	}
	for grew := true; grew; {
		grew = false
		for _, o := range objs {
			m := o.GetObjectMeta()
			if _, noted := t.owners[m.UID]; noted {
				continue
			}
			ref, ok := v1.ControllerOf(m.OwnerReferences)
			if kind, owned := t.owners[ref.UID]; !ok || !owned || kind != ref.Kind {
				continue
			}
			kind := o.GroupVersionKind().Kind
			owner := kind
			if slices.Contains(t.addons, kind) {
				owner = v1.KindAddonObject // a Function that the object controls names its stored kind (ADR-0358 Decision 2)
			}
			t.owners[m.UID] = owner
			t.noted = append(t.noted, treeKey{kind: kind, name: m.Name, uid: m.UID})
			grew = true
		}
	}
	return present, nil
}

// appPauseCmd builds the pause or resume verb (ADR-0212 Decision 9): it sets the App's spec.paused, as
// workflowPauseCmd sets a run's, through applyRead.
func (a *cli) appPauseCmd(verb string, paused bool) *cobra.Command {
	var ns string
	cmd := &cobra.Command{
		Use:   verb + " <app>",
		Short: strings.ToUpper(verb[:1]) + verb[1:] + " an App (sets spec.paused: a paused App writes no part)",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			c, err := a.sdkClient()
			if err != nil {
				return err
			}
			name := v1.ObjectName(args[0])
			_, err = applyRead(cmd.Context(), c, v1.KindApp, v1.NamespaceName(nsOrDefault(ns)), name,
				func(obj v1.Object) (bool, error) {
					obj.(*v1.App).Spec.Paused = paused
					return true, nil
				})
			if err != nil {
				return err
			}
			return a.writef("%sd %s\n", verb, name)
		},
	}
	cmd.Flags().StringVarP(&ns, "namespace", "n", "", "namespace (default: default)")
	return cmd
}
