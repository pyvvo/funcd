// Command funcd is the thin shell over the pkg/funcd platform library: it selects
// drivers and runs the platform until a signal arrives (ADR-0014). It holds no
// business logic — all of that lives in pkg/funcd and the internal packages. It wires
// function execution (ADR-0036) so the standalone binary actually runs functions:
// process mode (default; the embedded Node shim) or containerd mode (FUNCD_RUNTIME).
package main

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"math"
	"net"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"slices"
	"strconv"
	"sync/atomic"
	"time"
	_ "time/tzdata" // ADR-0211: cron time zones resolve on a host without zoneinfo

	"github.com/spf13/cobra"
	"go.opentelemetry.io/otel/metric"
	metricnoop "go.opentelemetry.io/otel/metric/noop"

	"net/netip"

	shimpython "github.com/pyvvo/funcd-python/shim"
	shimnode "github.com/pyvvo/funcd-typescript/shim"
	"github.com/pyvvo/funcd/api/fault"
	v1 "github.com/pyvvo/funcd/api/types/v1alpha1"
	"github.com/pyvvo/funcd/internal/backup"
	"github.com/pyvvo/funcd/internal/backup/blobmirror"
	"github.com/pyvvo/funcd/internal/backup/envelope"
	"github.com/pyvvo/funcd/internal/backup/runner"
	"github.com/pyvvo/funcd/internal/backup/workload"
	"github.com/pyvvo/funcd/internal/blob"
	"github.com/pyvvo/funcd/internal/blob/gocloud"
	"github.com/pyvvo/funcd/internal/bus"
	"github.com/pyvvo/funcd/internal/bus/nats"
	"github.com/pyvvo/funcd/internal/controlplane"
	"github.com/pyvvo/funcd/internal/edge"
	"github.com/pyvvo/funcd/internal/edge/limit"
	"github.com/pyvvo/funcd/internal/edge/observ"
	"github.com/pyvvo/funcd/internal/edge/shape"
	edgetls "github.com/pyvvo/funcd/internal/edge/tls"
	"github.com/pyvvo/funcd/internal/kvstore"
	kvbadger "github.com/pyvvo/funcd/internal/kvstore/badger"
	kvmemory "github.com/pyvvo/funcd/internal/kvstore/memory"
	"github.com/pyvvo/funcd/internal/network"
	"github.com/pyvvo/funcd/internal/platform/config"
	"github.com/pyvvo/funcd/internal/platform/hold"
	"github.com/pyvvo/funcd/internal/platform/observability"
	"github.com/pyvvo/funcd/internal/platform/stopsignal"
	"github.com/pyvvo/funcd/internal/platform/version"
	"github.com/pyvvo/funcd/internal/quota"
	"github.com/pyvvo/funcd/internal/restore"
	fnruntime "github.com/pyvvo/funcd/internal/runtime"
	"github.com/pyvvo/funcd/internal/runtime/containerd"
	"github.com/pyvvo/funcd/internal/runtime/ctrmanager"
	"github.com/pyvvo/funcd/internal/runtime/process"
	"github.com/pyvvo/funcd/internal/safemode"
	"github.com/pyvvo/funcd/internal/secrets/aesgcm"
	secretsvc "github.com/pyvvo/funcd/internal/services/secret"
	"github.com/pyvvo/funcd/internal/store"
	badgerstore "github.com/pyvvo/funcd/internal/store/badger"
	"github.com/pyvvo/funcd/internal/store/memory"
	"github.com/pyvvo/funcd/internal/volume"
	"github.com/pyvvo/funcd/internal/volume/quotafs"
	"github.com/pyvvo/funcd/pkg/funcd"
)

const (
	minDeliveryBackoffMax = 10 * time.Second
	minAppUpgradeTimeout  = 5 * time.Minute
)

func main() {
	if err := newRootCmd(os.Stdout).Execute(); err != nil {
		if !errors.As(err, new(loggedError)) {
			slog.Error("funcd", "error", err) // failed before the configured logger existed
		}
		os.Exit(exitCode(err))
	}
}

// exitCode is safe mode's status for a stopped start (ADR-0207 Decision 4), which the units do not restart, else 1.
func exitCode(err error) int {
	if errors.As(err, new(*safemode.StoppedError)) {
		return safemode.ExitStopped
	}
	return 1
}

// loggedError is a serve failure the configured logger already wrote, so main does not log it again.
type loggedError struct{ error }

func (e loggedError) Unwrap() error { return e.error }

// newRootCmd builds the funcd daemon command tree (ADR-0042): the root runs the platform; the
// `version` subcommand prints the stamped build identity (ADR-0026) to out (the test seam), and the
// daemon logs go to out too.
func newRootCmd(out io.Writer) *cobra.Command {
	var memoryOnly bool
	var configPath string
	root := &cobra.Command{
		Use:           "funcd",
		Short:         "funcd — the single-binary serverless platform daemon",
		SilenceUsage:  true,
		SilenceErrors: true,
		RunE: func(cmd *cobra.Command, _ []string) error {
			var memoryFlag *bool // nil ⇒ --memory not set (config/default decides the substrate)
			if cmd.Flags().Changed("memory") {
				memoryFlag = &memoryOnly
			}
			return serve(cmd.Context(), configPath, memoryFlag, out)
		},
	}
	root.Flags().BoolVar(&memoryOnly, "memory", false,
		"keep the platform's data in memory, lost when funcd stops (storage.mode memory); working files such as sockets still go under storage.dataDir; default is file-backed/durable")
	root.Flags().StringVar(&configPath, "config", "",
		"path to funcdconfig.yaml (else $FUNCD_CONFIG, ./funcdconfig.yaml, /etc/funcd/funcdconfig.yaml)")
	root.AddCommand(&cobra.Command{
		Use:   "version",
		Short: "Print the build identity and exit",
		Args:  cobra.NoArgs,
		RunE: func(_ *cobra.Command, _ []string) error {
			_, err := fmt.Fprintln(out, version.Get().String())
			return err
		},
	})
	root.AddCommand(newRestoreCmd(out))
	root.AddCommand(newBenchCmd(out))
	root.AddCommand(newInstallCmd(out))
	root.AddCommand(newUninstallCmd(out))
	root.AddCommand(newUpgradeCmd(out))
	root.AddCommand(newSafeModeCmd(out))
	return root
}

// serve resolves the operator config (funcdconfig.yaml, ADR-0061; precedence flag > env > file >
// default), assembles the platform from it, and runs until a signal arrives. memoryFlag is the
// --memory flag value (nil ⇒ the flag was not set; the config/default decides the substrate). The
// logger writes to out; once it exists, serve logs its own failure and returns it as a loggedError.
func serve(parent context.Context, configPath string, memoryFlag *bool, out io.Writer) (err error) {
	// Locate + load funcdconfig.yaml into the effective config (file + env + default, validated; ADR-0062).
	path, err := config.Locate(configPath)
	if err != nil {
		return err
	}
	cfg, err := config.Load(path, config.Flags{MemoryOnly: memoryFlag})
	if err != nil {
		return err
	}
	// ADR-0314 Decision 3: a config mistake, refused before the data directory, so it never counts as a start (ADR-0207).
	if err := checkBuiltInTokenBind(cfg); err != nil {
		return err
	}

	if err := os.MkdirAll(cfg.Storage.DataDir, 0o700); err != nil {
		return fmt.Errorf("create data dir %s: %w", cfg.Storage.DataDir, err)
	}
	// ADR-0206 Decision 6: the hold travels with the data; an interrupted restore refuses the start.
	held, err := hold.Open(cfg.Storage.DataDir)
	if err != nil {
		return err
	}

	// Logger from log.format/level (overrides the preset's logger, ADR-0061 §6).
	logger, err := buildLogger(cfg, out)
	if err != nil {
		return fmt.Errorf("build logger: %w", err)
	}
	root := logger.Root()
	defer func() {
		if err != nil {
			root.ErrorContext(parent, "funcd", "error", err)
			err = loggedError{err}
		}
	}()
	// ADR-0326 Decision 3: a secret file other users can open is named once, before any store opens; the start goes on.
	warnExposedSecretFiles(cfg, os.Geteuid(), root)

	// ADR-0297 Decision 2: before this start counts, the Lake scratch an earlier run left goes, and each step below waits
	// while the stores' newest files would not fit or it fails with ENOSPC; a stop during a wait records no failed start.
	space := startSpace(parent, cfg, root)

	// ADR-0207 Decisions 3 and 4: this start counts before any store opens; a crash loop starts held, then stops.
	var start *safemode.Start
	var stableAfter time.Duration
	err = space.run(parent, func() error {
		var serr error
		start, held, stableAfter, serr = safeModeStart(parent, cfg, held, root)
		return serr
	})
	if stoppedWaiting(parent, err) {
		return nil
	}
	defer func() {
		if err != nil {
			if ferr := start.Failed(err); ferr != nil {
				root.Warn("funcd: safe mode: record the failed start", "error", ferr)
			}
		}
	}()
	if err != nil {
		return err
	}

	// The steps that open the stores are one step, which closes what it opened when it fails, so a retry finds no
	// store locked (ADR-0297 Decision 2).
	closeExec, startLoops, substrate, platform := noopClose, func(context.Context) {}, "", (*funcd.Platform)(nil)
	err = space.run(parent, func() error {
		opts, ce, sl, sub, berr := buildOptions(parent, cfg, root, held)
		if berr != nil {
			return berr
		}
		p, nerr := funcd.New(opts...)
		if nerr != nil {
			return errors.Join(fmt.Errorf("assemble platform: %w", nerr), ce())
		}
		closeExec, startLoops, substrate, platform = ce, sl, sub, p
		return nil
	})
	if stoppedWaiting(parent, err) {
		return start.Clean()
	}
	if err != nil {
		return err
	}
	defer func() {
		if cerr := closeExec(); cerr != nil {
			root.Warn("funcd: closing execution runtime", "error", cerr)
		}
	}()

	ctx, stop := signal.NotifyContext(parent, stopsignal.Signals()...)
	defer stop()

	root.InfoContext(ctx, "funcd starting",
		"version", version.Get().Version, "commit", version.Get().Commit, "substrate", substrate, "config", configSource(path))

	startLoops(ctx) // launch the opt-in KV DR export (ADR-0067) and the blob mirror (ADR-0208) loops — they stop with ctx

	// A start is clean once it runs stableAfter, or when Run returns nil after a stop signal (ADR-0207 Decision 3).
	stable := time.AfterFunc(stableAfter, func() {
		if cerr := start.Clean(); cerr != nil {
			root.Warn("funcd: safe mode: record the stable start", "error", cerr)
		}
	})
	runErr := platform.Run(ctx)
	stable.Stop()
	if runErr != nil {
		return fmt.Errorf("run: %w", runErr)
	}
	return start.Clean()
}

// safeModeStart counts this start in <storage.dataDir>/safemode.json (ADR-0207 Decisions 3, 4): a newer version that
// funcd upgrade did not install warns; held writes the safe-mode marker when none exists and opens the hold again;
// stopped writes it too and returns the *safemode.StoppedError. storage.mode memory skips it all.
func safeModeStart(ctx context.Context, cfg config.Config, held *hold.Hold, log *slog.Logger) (*safemode.Start, *hold.Hold, time.Duration, error) {
	if cfg.Storage.Mode == "memory" {
		return nil, held, 0, nil
	}
	sc, err := safeModeConfig(cfg)
	if err != nil {
		return nil, held, 0, err
	}
	dataDir := cfg.Storage.DataDir
	start, state, mode, err := safemode.Begin(dataDir, version.Version, sc)
	if mode == safemode.Stopped {
		if !held.Held() {
			err = errors.Join(err, hold.Write(dataDir, hold.Marker{Reason: safemode.MarkerReason, Since: v1.NewTimestamp(time.Now())}))
		}
		return nil, held, 0, err
	}
	if err != nil {
		return nil, held, 0, err
	}
	if c, ok := version.Compare(state.Version, version.Version); ok && c < 0 && (state.Upgrade == nil || state.Upgrade.To != version.Version) {
		log.WarnContext(ctx, "funcd: this version replaced the last one without `funcd upgrade`: no pre-upgrade generation "+
			"of the previous version exists, so there is no way back to it", "previous", state.Version, "version", version.Version)
	}
	if mode == safemode.Held {
		if !held.Held() {
			if err := hold.Write(dataDir, hold.Marker{Reason: safemode.MarkerReason, Since: v1.NewTimestamp(time.Now())}); err != nil {
				return start, held, 0, err
			}
			if held, err = hold.Open(dataDir); err != nil {
				return start, held, 0, err
			}
		}
		log.ErrorContext(ctx, "funcd: safe mode: unclean starts in a row, so the platform starts held; read `funcdctl hold "+
			"status`, fix the cause, then `funcdctl hold release`", "unclean", state.Unclean, "lastError", state.LastError,
			"afterCrashes", sc.AfterCrashes)
	}
	return start, held, sc.StableAfter, nil
}

// safeModeConfig parses recovery.safeMode (ADR-0207): afterCrashes at least 1, stableAfter 1ms to the maximum.
func safeModeConfig(cfg config.Config) (safemode.Config, error) {
	n := cfg.Recovery.SafeMode.AfterCrashes
	if n < 1 {
		return safemode.Config{}, fault.Invalidf("buildOptions", "config key %q has value %d (want at least 1)", "recovery.safeMode.afterCrashes", n)
	}
	d, err := parseDuration("recovery.safeMode.stableAfter", cfg.Recovery.SafeMode.StableAfter, 10*time.Minute, minPositive, v1.MaxDuration)
	return safemode.Config{AfterCrashes: n, StableAfter: d}, err
}

// buildOptions assembles the daemon's []funcd.Option from the resolved config (ADR-0061): the
// production drivers, the substrate, the store (+ optional at-rest encryptor), the credential, the
// bind addresses, the logger, telemetry, and the execution wiring. held is the hold serve opened (ADR-0206; nil ⇒
// never held), which the platform, the backup runner and the blob mirror ask. It returns the options, the
// execution closer the caller must defer, the start of the KV export and blob mirror loops, and the substrate label.
// The platform owns the drivers; a failed call closes the ones it already opened (issue #437).
func buildOptions(ctx context.Context, cfg config.Config, root *slog.Logger, held *hold.Hold) (_ []funcd.Option, _ func() error, _ func(context.Context), _ string, err error) {
	// Credentials first: a bad token file or entry refuses startup before anything opens (ADR-0171 Decision 3).
	credOpt, err := credentialOption(cfg, root)
	if err != nil {
		return nil, noopClose, nil, "", err
	}

	// The node master secret, loaded once for the platform and the backup envelope (ADR-0204 Decisions 2, 7).
	master, err := envelope.LoadMaster(cfg, root)
	if err != nil {
		return nil, noopClose, nil, "", err
	}
	logBackupFindings(cfg, root)
	keys, err := envelope.ReadSecretsKeys(cfg)
	if err != nil {
		return nil, noopClose, nil, "", err
	}
	// The change of the Secrets key, if any: the platform makes it, and both backups ask whether it goes on (ADR-0380).
	change := secretsvc.NewReplacement(keys)
	sealer, err := envelope.FromConfig(cfg, master, change.Pending, root)
	if err != nil {
		return nil, noopClose, nil, "", err
	}

	var opened []io.Closer
	defer func() {
		if err != nil {
			for i := len(opened) - 1; i >= 0; i-- {
				_ = opened[i].Close()
			}
		}
	}()

	st, err := buildStore(cfg, root)
	if err != nil {
		return nil, noopClose, nil, "", err
	}
	opened = append(opened, st)

	// Telemetry: override the preset's no-op pipeline only when an OTLP endpoint is configured. Built before the
	// backup runner, whose funcd.backup meter it provides (ADR-0205).
	var tel *observability.Telemetry
	if cfg.Telemetry.Endpoint != "" {
		tel, err = observability.NewTelemetry(ctx,
			observability.TelemetryConfig{Endpoint: cfg.Telemetry.Endpoint, Insecure: cfg.Telemetry.Insecure})
		if err != nil {
			return nil, noopClose, nil, "", fmt.Errorf("build telemetry: %w", err)
		}
		opened = append(opened, telemetryCloser{tel})
	}
	// The backup runner, before the blob and KV wiring that take its Recorder (ADR-0205 Decision 2).
	backups, target, err := backupRunner(ctx, cfg, sealer, backupMeter(tel), root, held)
	if err != nil {
		return nil, noopClose, nil, "", err
	}
	var parent *backup.GenRef
	if target != nil {
		opened = append(opened, target)
		if parent, err = backupParent(ctx, cfg, st); err != nil {
			return nil, noopClose, nil, "", err
		}
	}

	// Substrate: file-backed (durable) by default, in-memory (ephemeral) with storage.mode: memory (ADR-0043), or a
	// versioned S3-compatible store with blob.target (ADR-0208). Built before the KV driver so the opt-in KV CDC
	// (ADR-0068) can publish to the same bus.
	substrateOpts, substrate, bucket, theBus, err := substrateOptions(ctx, cfg, root)
	if err != nil {
		return nil, noopClose, nil, "", err
	}
	opened = append(opened, bucket, theBus)
	startMirror, closeMirror, err := mirrorFor(ctx, cfg, backups, target, sealer, held, root)
	if err != nil {
		return nil, noopClose, nil, "", err
	}
	opened = append(opened, closerFunc(closeMirror))
	kvDeps := kvBackupDeps{target: target, held: held, keys: keys, pending: change.Pending}
	if backups != nil {
		kvDeps.record = backups.Recorder("kv")
	}
	kvDriver, startKV, closeKV, err := buildKVStore(ctx, cfg, theBus, root, kvDeps)
	if err != nil {
		return nil, noopClose, nil, "", err
	}
	opened = append(opened, closerFunc(closeKV))
	if c, ok := kvDriver.(io.Closer); ok {
		opened = append(opened, c)
	}
	start := func(runCtx context.Context) {
		startKV(runCtx)
		startMirror(runCtx)
	}

	// Production() wires the fixed production drivers + the data-plane listener (ADR-0028/0033); the
	// store, substrate, addresses, logger, and execution wiring are resolved from the config.
	opts := []funcd.Option{funcd.Production()}
	opts = append(opts, substrateOpts...)
	opts = append(opts,
		funcd.WithStore(st),
		funcd.WithKVStore(kvDriver),
		funcd.WithKVStoreQuota(cfg.Kvstore.MaxStoresPerNamespace),
		funcd.WithSecretStores(secretStoreMode(cfg, keys.Current != nil, root), keys),
		funcd.WithSecretsReplacement(change),
		funcd.WithSQLDatabaseQuota(cfg.SQL.MaxDatabasesPerNamespace),
		funcd.WithAddonRegistries(cfg.Addons.Registries...),
		funcd.WithImageOverrides(slices.Sorted(maps.Keys(cfg.Runtime.Containerd.ImageOverride))...),
		funcd.WithAddonObjectQuota(cfg.Addons.MaxObjectsPerNamespace),
		funcd.WithAddonSettingsQuota(cfg.Addons.MaxSettingsPerNamespace),
		funcd.WithNestedInFlightCap(cfg.Invoke.MaxNestedInFlight),
		credOpt,
		funcd.WithArtifactStore(filepath.Join(cfg.Storage.DataDir, "artifacts")),
		funcd.WithInvokeSocketDir(filepath.Join(cfg.Storage.DataDir, "invoke")),
		funcd.WithListenAddr(cfg.Server.ListenAddr),
		funcd.WithDataPlaneAddr(cfg.Server.DataPlaneAddr),
		funcd.WithBaseDomain(cfg.Server.BaseDomain),
		funcd.WithEdgePublicScheme(cfg.Server.EdgePublicScheme),
		funcd.WithEdgePublicPort(cfg.Server.EdgePublicPort),
		funcd.WithTrustedProxies(trustedProxies(cfg)),
		funcd.WithLogger(root),
		funcd.WithBlobStoreURL(blobStoreURL(cfg)), // ADR-0222: a BackupSchedule's target is compared with it
	)
	if tel != nil {
		opts = append(opts, funcd.WithTelemetry(tel))
	}
	if backups != nil {
		opts = append(opts, funcd.WithPlatformBackup(backups), funcd.WithBackupParent(parent))
	}
	if held != nil {
		opts = append(opts, funcd.WithHold(held))
	}

	// TLS termination (ADR-0111, F74): opt-in HTTPS on both listeners. The daemon keeps TLS state in
	// <storage.dataDir>/tls.
	if cfg.Server.TLS.Enabled {
		opts = append(opts, funcd.WithTLS(edgetls.Spec{
			Mode:       edgetls.Mode(cfg.Server.TLS.Mode),
			Hosts:      cfg.Server.TLS.Hosts,
			CertFile:   cfg.Server.TLS.CertFile,
			KeyFile:    cfg.Server.TLS.KeyFile,
			Email:      cfg.Server.TLS.Email,
			CADir:      cfg.Server.TLS.CADir,
			StorageDir: filepath.Join(cfg.Storage.DataDir, "tls"),
		}))
	}

	// Ingress protection (ADR-0112, F75): opt-in rate/size/concurrency limits on the data-plane chain.
	if l := cfg.Server.Limits; l.RatePerMin > 0 || l.MaxBodyBytes > 0 || l.MaxInFlight > 0 {
		opts = append(opts, funcd.WithLimits(limitsConfig(cfg)))
	}

	// Edge authn PEP (ADR-0113, F77): opt-in per-target auth-stance enforcement on the data plane.
	if cfg.Server.Auth.Edge {
		opts = append(opts, funcd.WithEdgeAuth())
	}

	// Egress network isolation (ADR-0115, FEAT-0007/F80): opt-in worker-egress default-deny + redirect to
	// the egress gateway (F81). Linux/containerd only (network.New is a no-op elsewhere). The subnet comes
	// from the containerd runtime; the gateway port / resolver / internal allowlist from config.
	if n := cfg.Server.Network; n.Egress {
		subnet, err := netip.ParsePrefix(cfg.Runtime.Containerd.SubnetCIDR)
		if err != nil {
			return nil, noopClose, nil, "", fmt.Errorf("egress isolation: parse worker subnet %q: %w", cfg.Runtime.Containerd.SubnetCIDR, err)
		}
		pol := network.Policy{WorkerSubnet: subnet, GatewayPort: uint16(n.EgressGatewayPort), DNSForwarderPort: uint16(n.DNSForwarderPort)}
		// dnsResolver is read only with a forwarder, its upstream (ADR-0315).
		if n.DNSResolver != "" && n.DNSForwarderPort != 0 {
			if pol.DNSResolver, err = netip.ParseAddrPort(n.DNSResolver); err != nil {
				return nil, noopClose, nil, "", fmt.Errorf("egress isolation: parse dnsResolver %q: %w", n.DNSResolver, err)
			}
		}
		for _, s := range internalAllow(cfg) {
			ap, err := netip.ParseAddrPort(s)
			if err != nil {
				return nil, noopClose, nil, "", fmt.Errorf("egress isolation: parse internalAllow %q: %w", s, err)
			}
			pol.InternalAllow = append(pol.InternalAllow, ap)
		}
		opts = append(opts, funcd.WithEgressIsolation(network.New(true, root), pol))
		// Egress gateway + DNS forwarder (ADR-0117, F81): the enforcement point F80 redirects into. Only
		// wired when a forwarder port is configured (the forwarder is mandatory for domain policy): with none,
		// nothing goes out, DNS included (ADR-0315).
		if n.DNSForwarderPort != 0 {
			opts = append(opts, funcd.WithEgressGateway(uint16(n.EgressGatewayPort), uint16(n.DNSForwarderPort), pol.DNSResolver))
		}
	}

	// Edge observability (ADR-0114, F76): opt-in RED metrics + edge trace span + access log.
	if o := cfg.Server.Observability; o.Metrics || o.AccessLog || o.Trace {
		opts = append(opts, funcd.WithEdgeObservability(observ.Config{Metrics: o.Metrics, AccessLog: o.AccessLog, Trace: o.Trace}))
	}
	// Edge shaping (ADR-0114, F78): opt-in CORS / response headers / gzip compression.
	if sh := cfg.Server.Shaping; len(sh.CORS.AllowOrigins) > 0 || len(sh.Headers.Set) > 0 || len(sh.Headers.Remove) > 0 || sh.Compression {
		shCfg := shape.Config{Compression: sh.Compression}
		if len(sh.CORS.AllowOrigins) > 0 {
			shCfg.CORS = &shape.CORS{AllowOrigins: sh.CORS.AllowOrigins, AllowMethods: sh.CORS.AllowMethods, AllowHeaders: sh.CORS.AllowHeaders, MaxAgeSeconds: sh.CORS.MaxAgeSeconds}
		}
		if len(sh.Headers.Set) > 0 || len(sh.Headers.Remove) > 0 {
			shCfg.Headers = &shape.Headers{Set: sh.Headers.Set, Remove: sh.Headers.Remove}
		}
		opts = append(opts, funcd.WithEdgeShaping(shCfg))
	}

	opts = append(opts, funcd.WithMasterSecret(master))
	// S3 gateway (ADR-0080/0085): opt-in S3-protocol frontend over the blob substrate.
	// s3gateway.keyRotationPeriod is checked gateway on or off, so a bad value never waits for the gateway (ADR-0270).
	period, perr := s3KeyRotationPeriod(cfg)
	if perr != nil {
		return nil, noopClose, nil, "", perr
	}
	if cfg.S3Gateway.Enabled {
		opts = append(opts, funcd.WithS3Gateway(
			cfg.S3Gateway.ListenAddr, s3Endpoint(cfg), cfg.S3Gateway.MaxUploadBytes,
			cfg.S3Gateway.MasterSecretFile, cfg.Storage.DataDir), funcd.WithS3KeyRotation(period))
	}

	// The lake proxies and the SQL change feed bind and publish the bridge address, where a worker or an engine in
	// its own netns reaches them (ADR-0238); without one (the process runtime) they keep the shared loopback.
	if bridge, ok := bridgeAddress(cfg); ok {
		opts = append(opts, funcd.WithBridgeAddress(bridge))
	}

	// Workflow engine (ADR-0094): durable run state in its own Badger instance at Workflow.DataDir
	// (default <dataDir>/workflow; in-memory when the substrate is memory), plus the workflow.* tunables.
	stepTimeout, err := parseDuration("workflow.defaultStepTimeout", cfg.Workflow.DefaultStepTimeout, 0, 0, v1.MaxDuration)
	if err != nil {
		return nil, noopClose, nil, "", err
	}
	retention, err := parseDuration("workflow.retention", cfg.Workflow.Retention, 0, 0, v1.MaxDuration)
	if err != nil {
		return nil, noopClose, nil, "", err
	}
	workflowDir := ""
	if cfg.Storage.Mode != "memory" {
		workflowDir = cfg.Workflow.DataDir
	}
	opts = append(opts, funcd.WithWorkflow(workflowDir, stepTimeout, retention, cfg.Workflow.DefaultRetry, cfg.Workflow.PayloadLimit),
		funcd.WithWorkflowMaxStepsInFlight(cfg.Workflow.MaxStepsInFlight))
	// Jobs (ADR-0347): config.Validate already held job.* to their bounds.
	jobRetention, err := cfg.JobRetention()
	if err != nil {
		return nil, noopClose, nil, "", err
	}
	opts = append(opts, funcd.WithJobs(cfg.Job.MaxRunning, cfg.Job.PayloadLimit, jobRetention))
	// ADR-0151: the response deadline of an external invoke whose Function sets no spec.timeout.
	invokeTimeout, err := parseDuration("invoke.defaultTimeout", cfg.Invoke.DefaultTimeout, 0, 0, v1.Duration(v1.MaxInvokeTimeout))
	if err != nil {
		return nil, noopClose, nil, "", err
	}
	opts = append(opts, funcd.WithDefaultInvokeTimeout(invokeTimeout))
	bootInitial, bootMax, err := bootBackoff(cfg)
	if err != nil {
		return nil, noopClose, nil, "", err
	}
	opts = append(opts, funcd.WithBootBackoff(bootInitial, bootMax))
	pace, err := pacing(cfg)
	if err != nil {
		return nil, noopClose, nil, "", err
	}
	if cfg.S3Gateway.Enabled {
		if err := renewalFits(period, pace); err != nil {
			return nil, noopClose, nil, "", err
		}
	}
	opts = append(opts, funcd.WithPacing(pace), funcd.WithAppRevisionHistory(cfg.App.RevisionHistory))
	sqlCallTimeout, err := parseDuration("sql.callTimeout", cfg.SQL.CallTimeout, 30*time.Second, minPositive, v1.MaxDuration)
	if err != nil {
		return nil, noopClose, nil, "", err
	}
	opts = append(opts, funcd.WithSQLCallTimeout(sqlCallTimeout), funcd.WithSQLChangeFeedPort(cfg.SQL.ChangeFeedPort))
	addonCallTimeout, err := parseDuration("addons.callTimeout", cfg.Addons.CallTimeout, 10*time.Second, minPositive, v1.MaxDuration)
	if err != nil {
		return nil, noopClose, nil, "", err
	}
	addonSettingsTimeout, err := parseDuration("addons.settingsTimeout", cfg.Addons.SettingsTimeout, 30*time.Second, minPositive, v1.MaxDuration)
	if err != nil {
		return nil, noopClose, nil, "", err
	}
	opts = append(opts, funcd.WithAddonCallLimits(addonCallTimeout, cfg.Addons.CallPayloadLimit),
		funcd.WithAddonSettingsTimeout(addonSettingsTimeout))

	// Eventing DLQ + bounded action-delivery retry (ADR-0118, F85): its own dedicated Badger store at
	// Eventing.EventStore.DataDir (default <dataDir>/eventstore; in-memory when the substrate is memory).
	dlRetention, err := parseDuration("eventing.deadletter.retention", cfg.Eventing.Deadletter.Retention, 0, 0, v1.MaxDuration)
	if err != nil {
		return nil, noopClose, nil, "", err
	}
	deadletterDir := ""
	if cfg.Storage.Mode != "memory" {
		deadletterDir = cfg.Eventing.EventStore.DataDir
	}
	opts = append(opts, funcd.WithDeadLetterQueue(deadletterDir, cfg.Eventing.DeliveryAttempts, dlRetention, cfg.Eventing.Deadletter.MaxEntries),
		funcd.WithSensorDelivery(cfg.Eventing.MaxDeliveriesInFlight, cfg.Eventing.MaxInFlightPerTarget, cfg.Eventing.MaxQueuedPerSensor))

	gcSweep, err := parseDuration("controller.gcSweepInterval", cfg.Controller.GCSweepInterval, 0, minPositive, v1.MaxDuration)
	if err != nil {
		return nil, noopClose, nil, "", err
	}
	opts = append(opts, funcd.WithGCSweepInterval(gcSweep))

	// Blob EventSource poll cadence (ADR-0119, F83): the List-poll interval for `blob:` sources.
	blobPoll, err := parseDuration("eventing.blobPollInterval", cfg.Eventing.BlobPollInterval, 0, 0, v1.MaxDuration)
	if err != nil {
		return nil, noopClose, nil, "", err
	}
	opts = append(opts, funcd.WithBlobPollInterval(blobPoll))
	// The Lake engines' catalog save interval (ADR-0274), checked by the config loader.
	saveInterval, err := cfg.LakeSaveInterval()
	if err != nil {
		return nil, noopClose, nil, "", err
	}
	opts = append(opts, funcd.WithLakeSaveInterval(saveInterval))
	// One Lake catalog's cap in the catalog store (ADR-0293), checked by the config loader.
	catalogMax, err := cfg.LakeCatalogMaxBytes()
	if err != nil {
		return nil, noopClose, nil, "", err
	}
	opts = append(opts, funcd.WithLakeCatalogMaxBytes(catalogMax))
	limits, err := workloadBackupLimits(cfg)
	if err != nil {
		return nil, noopClose, nil, "", err
	}
	opts = append(opts, funcd.WithWorkloadBackupLimits(limits))
	// The free space kept on the data filesystem for funcd's own stores (ADR-0296); memory mode has no data filesystem.
	minFree, err := cfg.StorageMinFreeBytes()
	if err != nil {
		return nil, noopClose, nil, "", err
	}
	if cfg.Storage.Mode != "memory" {
		opts = append(opts, funcd.WithFreeSpaceFloor(quota.DiskFree(cfg.Storage.DataDir), minFree))
	}
	// How long the start-up reclaims keep the data no object names (ADR-0288), checked by the config loader.
	quarantinePeriod, err := cfg.QuarantineRetention()
	if err != nil {
		return nil, noopClose, nil, "", err
	}
	opts = append(opts, funcd.WithQuarantinePeriod(quarantinePeriod))
	// How often the KV service deletes the keys that expired (ADR-0320), checked by the config loader.
	sweepInterval, err := cfg.KVSweepInterval()
	if err != nil {
		return nil, noopClose, nil, "", err
	}
	opts = append(opts, funcd.WithKVSweepInterval(sweepInterval))
	// What a solo Function's spec.resources leaves empty (ADR-0291), checked by the config loader.
	fnResources, err := cfg.FunctionDefaultResources()
	if err != nil {
		return nil, noopClose, nil, "", err
	}
	opts = append(opts, funcd.WithFunctionDefaultResources(fnResources))
	// Site default index document (ADR-0139, F103).
	opts = append(opts, funcd.WithSiteDefaultIndex(cfg.Site.DefaultIndex))

	// Function-log capture (ADR-0081) and its traces signal (ADR-0101); a zero segment size/age keeps the sink default.
	segmentMaxAge, err := parseDuration("funclog.segmentMaxAge", cfg.Funclog.SegmentMaxAge, 0, 0, v1.MaxDuration)
	if err != nil {
		return nil, noopClose, nil, "", err
	}
	opts = append(opts, funcd.WithFunclog(segmentMaxAge, cfg.Funclog.SegmentMaxBytes),
		funcd.WithFunclogMaxRecordBytes(cfg.Funclog.MaxRecordBytes))
	if !cfg.Funclog.Enabled {
		opts = append(opts, funcd.WithoutFunclog())
	}
	if !cfg.Funclog.Traces {
		opts = append(opts, funcd.WithoutFunclogTraces())
	}

	execOpts, closeExec, err := executionOptions(ctx, cfg, root)
	if err != nil {
		return nil, noopClose, nil, "", fmt.Errorf("wire execution: %w", err)
	}
	opts = append(opts, execOpts...)
	closeRuntime := closeExec
	closeExec = func() error {
		errs := []error{closeRuntime(), closeMirror(), closeKV()}
		if target != nil {
			errs = append(errs, target.Close())
		}
		return errors.Join(errs...)
	}
	return opts, closeExec, start, substrate, nil
}

// closerFunc adapts a close function to io.Closer.
type closerFunc func() error

func (f closerFunc) Close() error { return f() }

// buildLogger builds the root logger from the resolved log.format/level (ADR-0061 §6).
func buildLogger(cfg config.Config, w io.Writer) (*observability.Logger, error) {
	format := observability.FormatJSON
	if cfg.Log.Format == "text" {
		format = observability.FormatText
	}
	return observability.NewLogger(observability.Config{Format: format, Level: parseLevel(cfg.Log.Level)}, w)
}

// parseLevel maps a validated level string to a slog.Level (config already rejected bad values).
func parseLevel(level string) slog.Level {
	switch level {
	case "debug":
		return slog.LevelDebug
	case "warn":
		return slog.LevelWarn
	case "error":
		return slog.LevelError
	default:
		return slog.LevelInfo
	}
}

// kvBackupDeps are what the KV export takes from the platform backup: the platform Target an inherited target
// shares (ADR-0209 Decision 1; nil without backup.target), the hold (ADR-0206; nil ⇒ never held) and the runner's
// Recorder("kv") (ADR-0205; nil ⇒ log only).
type kvBackupDeps struct {
	target  backup.Target
	held    *hold.Hold
	record  func(start time.Time, err error)
	keys    aesgcm.Keys // the server's Secrets keys, which the values of Secrets of type Store need
	pending func() bool // whether one of those values may still need the previous key (ADR-0380 Decision 6)
}

// secretStoreMode is how the server keeps the values of Secrets of type Store (ADR-0379 Decision 5), keyed when it has a
// Secrets key; it warns when they stay in plaintext on disk.
func secretStoreMode(cfg config.Config, keyed bool, log *slog.Logger) secretsvc.Mode {
	switch {
	case cfg.Storage.Mode == "memory":
		return secretsvc.ModeMemory
	case cfg.Kvstore.Engine != "badger":
		return secretsvc.ModeKVInMemory
	case keyed:
		return secretsvc.ModeSealed
	case cfg.Secrets.AllowUnencryptedStores:
		log.Warn("funcd: secrets.allowUnencryptedStores with no secrets.encryptionKeyFile — the values of Secrets of type Store are NOT encrypted")
		return secretsvc.ModePlain
	}
	return secretsvc.ModeNoKey
}

// refusePlainStores refuses an unsealed KV backup on a server with no Secrets key while the KV data holds the values of
// Secrets of type Store: they are in plaintext, as an earlier secrets.allowUnencryptedStores left them, and the backup
// would carry them so (ADR-0379 Decision 5). A server that allows them now is refused by its configuration alone.
func refusePlainStores(ctx context.Context, cfg config.Config, kv kvstore.KV) error {
	const op = "buildKVStore"
	if !cfg.Kvstore.Backup.Enabled || cfg.Secrets.EncryptionKeyFile != "" {
		return nil
	}
	if kb, err := cfg.ResolveKVBackup(); err != nil || !kb.None {
		return err
	}
	for _, root := range []string{secretsvc.Stores.Root, secretsvc.Stores.Quarantine} {
		keys, err := kv.List(ctx, root)
		if err != nil {
			return fault.Wrapf(err, fault.KindOf(err), op, "look for the values of Secrets of type Store")
		}
		if len(keys) > 0 {
			return fault.Invalidf(op, "%sencryption.none is true, secrets.encryptionKeyFile is not set and the KV data holds the values of "+
				"Secrets of type Store in plaintext, which a KV backup would carry; set secrets.encryptionKeyFile or %sencryption.recipients",
				cfg.KVEncryptionKeyPrefix(), cfg.KVEncryptionKeyPrefix())
		}
	}
	return nil
}

// checkStores refuses the start, and closes kv, when the values of Secrets of type Store that it holds need a key that
// the configuration does not name, or would leave in plaintext in its backup.
func checkStores(ctx context.Context, cfg config.Config, kv kvstore.KV, keys aesgcm.Keys) error {
	err := secretsvc.CheckKeys(ctx, kv, keys)
	if err == nil {
		err = refusePlainStores(ctx, cfg, kv)
	}
	if err == nil {
		return nil
	}
	if c, ok := kv.(io.Closer); ok {
		err = errors.Join(err, c.Close())
	}
	return err
}

// buildKVStore selects the function-facing KV driver (ADR-0066/0069): in-memory by default (ephemeral),
// or durable pure-Go Badger at <kvstore.dataDir|<storage.dataDir>/kv> when kvstore.engine: badger and
// storage.mode is file (storage.mode: memory keeps the KV in memory, ADR-0043). When
// kvstore.backup (ADR-0067, ADR-0209) and/or kvstore.cdc (ADR-0068) are enabled it wires those opt-in seams behind
// the driver — the DR export under kv/ on the resolved target, and a transactional-outbox change-feed to the bus.
// The returned start func launches their loops (a no-op otherwise); closer waits for the export's loop and closes
// what kvBackup opened. Enable-without-target / enable-without-sink, or either enabled on the memory engine ⇒
// fault.Invalid at startup; storage.mode memory ignores them with a warning.
func buildKVStore(ctx context.Context, cfg config.Config, theBus bus.Bus, logger *slog.Logger, deps kvBackupDeps) (
	_ kvstore.KV, start func(context.Context), closer func() error, err error) {
	noop := func(context.Context) {}
	memory, err := checkKVStoreConfig(cfg, logger)
	if err != nil {
		return nil, noop, noopClose, err
	}
	if memory {
		return kvmemory.New(), noop, noopClose, nil
	}
	dir := cfg.Kvstore.DataDir // its own dedicated instance; default <dataDir>/kv derived in config.Load
	if !cfg.Kvstore.Backup.Enabled && !cfg.Kvstore.Cdc.Enabled {
		kv, err := kvbadger.Open(dir)
		if err != nil {
			return nil, noop, noopClose, err
		}
		if err := checkStores(ctx, cfg, kv, deps.keys); err != nil {
			return nil, noop, noopClose, err
		}
		return kv, noop, noopClose, nil
	}
	bucket, bcfg, closeBackup, err := kvBackup(ctx, cfg, logger, deps)
	if err != nil {
		return nil, noop, noopClose, err
	}
	sink, ccfg, err := kvCDC(cfg, theBus)
	if err != nil {
		return nil, noop, noopClose, errors.Join(err, closeBackup())
	}

	kv, seams, err := kvbadger.OpenWithSeamsFor(dir, bucket, bcfg, sink, ccfg)
	if err != nil {
		return nil, noop, noopClose, errors.Join(err, closeBackup())
	}
	if err := checkStores(ctx, cfg, kv, deps.keys); err != nil {
		return nil, noop, noopClose, errors.Join(err, closeBackup())
	}
	var started atomic.Bool
	done := make(chan struct{})
	start = func(runCtx context.Context) {
		if seams.Backup != nil {
			started.Store(true)
			go func() {
				defer close(done)
				kvbadger.RunBackup(runCtx, seams.Backup, logger)
			}()
		}
		if seams.CDC != nil {
			go kvbadger.RunCDC(runCtx, seams.CDC, logger)
		}
	}
	closer = func() error {
		if started.Load() {
			<-done
		}
		return closeBackup()
	}
	return kv, start, closer, nil
}

// checkKVStoreConfig rejects a kvstore config buildKVStore cannot honor and reports whether the KV runs in
// memory: storage.mode memory (which warns about what it overrides) or an engine other than badger. The export's
// target may come from backup.target (ADR-0209 Decision 1); config.CheckBackup checks the rest of kvstore.backup.
func checkKVStoreConfig(cfg config.Config, logger *slog.Logger) (memory bool, err error) {
	if cfg.Kvstore.Backup.Enabled && cfg.Kvstore.Backup.Target == "" && cfg.Backup.Target == "" {
		return false, fault.Invalidf("buildKVStore", "kvstore.backup.enabled but kvstore.backup.target and backup.target are empty")
	}
	if cfg.Kvstore.Cdc.Enabled && cfg.Kvstore.Cdc.Sink == "" {
		return false, fault.Invalidf("buildKVStore", "kvstore.cdc.enabled but kvstore.cdc.sink is empty")
	}
	if cfg.Storage.Mode == "memory" {
		if cfg.Kvstore.Engine == "badger" {
			logger.Warn("funcd: storage.mode memory overrides kvstore.engine badger — KV data is in memory and lost on restart")
		}
		if cfg.Kvstore.Backup.Enabled || cfg.Kvstore.Cdc.Enabled {
			logger.Warn("funcd: storage.mode memory ignores kvstore.backup and kvstore.cdc — no KV backup or change feed runs")
		}
		return true, nil
	}
	if cfg.Kvstore.Engine != "badger" {
		if cfg.Kvstore.Backup.Enabled {
			return false, fault.Invalidf("buildKVStore", "kvstore.backup.enabled requires kvstore.engine: badger")
		}
		if cfg.Kvstore.Cdc.Enabled {
			return false, fault.Invalidf("buildKVStore", "kvstore.cdc.enabled requires kvstore.engine: badger")
		}
		return true, nil
	}
	return false, nil
}

// kvBackup wires the KV export (ADR-0209 Decision 1): config.ResolveKVBackup's groups, its own bucket on the
// resolved target, fenced by the platform Target when inherited and by its own backup.Open (KeyPrefix
// kvstore.backup.) otherwise, the sealer of its encryption group, the hold, Recorder("kv"), the
// intervals (ADR-0067, ADR-0195), and the kv/ lifecycle rules in the log. Disabled ⇒ no bucket. closer closes the
// bucket and an own fence.
func kvBackup(ctx context.Context, cfg config.Config, logger *slog.Logger, deps kvBackupDeps) (
	_ blob.Bucket, _ kvbadger.BackupConfig, closer func() error, err error) {
	const op = "buildKVStore"
	kb := cfg.Kvstore.Backup
	if !kb.Enabled {
		return nil, kvbadger.BackupConfig{}, noopClose, nil
	}
	interval, err := parseDuration("kvstore.backup.interval", kb.Interval, 30*time.Second, minPositive, v1.MaxDuration)
	if err != nil {
		return nil, kvbadger.BackupConfig{}, noopClose, err
	}
	rebaseline, err := parseDuration("kvstore.backup.rebaseline", kb.Rebaseline, 24*time.Hour, minPositive, v1.MaxDuration)
	if err != nil {
		return nil, kvbadger.BackupConfig{}, noopClose, err
	}
	retry, err := parseDuration("kvstore.backup.rebaselineRetry", kb.RebaselineRetry, time.Hour, minPositive, v1.MaxDuration)
	if err != nil {
		return nil, kvbadger.BackupConfig{}, noopClose, err
	}
	resolved, err := cfg.ResolveKVBackup()
	if err != nil {
		return nil, kvbadger.BackupConfig{}, noopClose, err
	}
	retention := backup.Retention{Hourly: kb.Retention.Hourly, Daily: kb.Retention.Daily, Weekly: kb.Retention.Weekly}
	tcfg, key := backup.Config{Target: resolved.Target, CredentialsFile: resolved.CredentialsFile, DataDir: cfg.Storage.DataDir,
		SingleWriter: resolved.SingleWriter, Retention: retention, KeyPrefix: "kvstore.backup.", Logger: logger}, "kvstore.backup.target"
	if resolved.Shared {
		tcfg, key = platformBackupConfig(cfg, logger), "backup.target"
	}
	var closers []io.Closer
	closer = func() error {
		var errs []error
		for _, c := range slices.Backward(closers) {
			errs = append(errs, c.Close())
		}
		return errors.Join(errs...)
	}
	defer func() {
		if err != nil {
			_ = closer()
			closer = noopClose
		}
	}()
	fence := deps.target
	if !resolved.Shared || fence == nil {
		if fence, err = backup.Open(ctx, tcfg); err != nil {
			return nil, kvbadger.BackupConfig{}, noopClose, err
		}
		closers = append(closers, fence)
	}
	url, err := backup.TargetURL(tcfg)
	if err != nil {
		return nil, kvbadger.BackupConfig{}, noopClose, err
	}
	b, err := gocloud.OpenWith(ctx, url, gocloud.OpenOptions{CredentialsFile: tcfg.CredentialsFile})
	if err != nil {
		return nil, kvbadger.BackupConfig{}, noopClose, fault.Wrapf(err, fault.Invalid, op, "%s: open it for the KV backup", key)
	}
	closers = append(closers, b)
	// the KV data holds Secret values once a Store may take them (ADR-0379 Decision 5)
	noSecrets := deps.keys.Current == nil && !cfg.Secrets.AllowUnencryptedStores
	sealer, err := envelope.New(envelope.Config{Recipients: resolved.Recipients, None: resolved.None, NoSecrets: noSecrets,
		SecretsKeys: deps.keys, Pending: deps.pending, KeyPrefix: cfg.KVEncryptionKeyPrefix(), Logger: logger})
	if err != nil {
		return nil, kvbadger.BackupConfig{}, noopClose, err
	}
	logger.Info("kv backup: set one lifecycle expiry per prefix (days)", "key", key,
		"rules", kvbadger.LifecycleRules(retention))
	bcfg := kvbadger.BackupConfig{
		Interval:        interval,
		Rebaseline:      rebaseline,
		RebaselineRetry: retry,
		ChunkBytes:      kb.ChunkBytes,
		Logger:          logger,
		Ready:           targetReady(fence),
		Seal:            sealer.Seal(),
		Recipients:      sealer.Keys().Recipients,
		SecretsKeys:     sealer.Keys,
		Record:          deps.record,
		Retention:       retention,
	}
	if deps.held != nil {
		bcfg.Hold = deps.held
	}
	return b, bcfg, closer, nil
}

// targetReady adapts a Target to the Ready a sibling backup takes (ADR-0203 Decision 4): Ready, then Conditional.
func targetReady(t backup.Target) func(context.Context) (bool, error) {
	return func(ctx context.Context) (bool, error) {
		if err := t.Ready(ctx); err != nil {
			return false, err
		}
		return t.Conditional(), nil
	}
}

// kvCDC resolves the kvstore.cdc change feed onto the bus (ADR-0068); disabled ⇒ no sink.
func kvCDC(cfg config.Config, theBus bus.Bus) (bus.Bus, kvbadger.CDCConfig, error) {
	if !cfg.Kvstore.Cdc.Enabled {
		return nil, kvbadger.CDCConfig{}, nil
	}
	if theBus == nil {
		return nil, kvbadger.CDCConfig{}, fault.Invalidf("buildKVStore", "kvstore.cdc.enabled but no bus is configured")
	}
	retention, err := parseDuration("kvstore.cdc.retention", cfg.Kvstore.Cdc.Retention, 24*time.Hour, minPositive, v1.MaxDuration)
	if err != nil {
		return nil, kvbadger.CDCConfig{}, err
	}
	return theBus, kvbadger.CDCConfig{
		Subject:   bus.Subject(cfg.Kvstore.Cdc.Sink),
		Retention: retention,
	}, nil
}

// bootBackoff parses runtime.bootBackoffInitial and runtime.bootBackoffMax (ADR-0160): positive durations, the max
// defaulting to max(5m, initial) and, when set, at least the initial wait.
func bootBackoff(cfg config.Config) (initial, limit time.Duration, err error) {
	initial, err = parseDuration("runtime.bootBackoffInitial", cfg.Runtime.BootBackoffInitial, 10*time.Second, minPositive, v1.MaxDuration)
	if err != nil {
		return 0, 0, err
	}
	limit, err = parseDuration("runtime.bootBackoffMax", cfg.Runtime.BootBackoffMax, max(5*time.Minute, initial), minPositive, v1.MaxDuration)
	if err != nil {
		return 0, 0, err
	}
	if limit < initial {
		return 0, 0, fault.Invalidf("buildOptions", "config key %q has value %s, below runtime.bootBackoffInitial %s", "runtime.bootBackoffMax", limit, initial)
	}
	return initial, limit, nil
}

// pacingKey is one ADR-0163 key: its name, raw value, default, where its parsed value goes and its bounds.
type pacingKey struct {
	key, value string
	def        time.Duration
	dst        *time.Duration
	lo, hi     v1.Duration
}

// pacing parses the ADR-0163 keys, app.upgradeTimeout (ADR-0200), runtime.livenessTimeout and the health keys
// (ADR-0215) and runtime.readinessTimeout (ADR-0259) with parseDuration and their bounds (ADR-0194), then checks ADR-0163 Decision 5's orderings, that a set
// app.upgradeTimeout is more than runtime.bootTimeout, that a set runtime.livenessTimeout is at least twice
// runtime.supervisionPeriod and that health.storageProbeTimeout is less than health.storageProbeInterval, each failure a
// fault.Invalid naming the first key with the other bound. An unset app.upgradeTimeout is max(5m, twice
// runtime.bootTimeout), so one boot retry fits; an unset runtime.livenessTimeout is max(30s, three
// runtime.supervisionPeriod).
func pacing(cfg config.Config) (funcd.Pacing, error) {
	var p funcd.Pacing
	keys := []pacingKey{
		{"controller.retryBackoffMax", cfg.Controller.RetryBackoffMax, time.Second, &p.RetryBackoffMax, minRetryBackoffMax, v1.MaxDuration},
		{"controller.referentPollInterval", cfg.Controller.ReferentPollInterval, 2 * time.Second, &p.ReferentPollInterval, minPositive, v1.MaxDuration},
		{"controller.routeResyncInterval", cfg.Controller.RouteResyncInterval, 10 * time.Second, &p.RouteResyncInterval, minPositive, v1.MaxDuration},
		{"runtime.supervisionPeriod", cfg.Runtime.SupervisionPeriod, 10 * time.Second, &p.SupervisionPeriod, minPositive, v1.MaxDuration},
		{"runtime.bootTimeout", cfg.Runtime.BootTimeout, time.Minute, &p.BootTimeout, minPositive, v1.MaxDuration},
		{"runtime.drainGrace", cfg.Runtime.DrainGrace, 30 * time.Second, &p.DrainGrace, minPositive, v1.MaxDuration},
		{"runtime.handOutSettle", cfg.Runtime.HandOutSettle, 2 * time.Second, &p.HandOutSettle, minPositive, v1.MaxDuration},
		{"runtime.drainPollInterval", cfg.Runtime.DrainPollInterval, time.Second, &p.DrainPollInterval, minPositive, v1.MaxDuration},
		{"lake.enginePollInterval", cfg.Lake.EnginePollInterval, 2 * time.Second, &p.EnginePollInterval, minPositive, v1.MaxDuration},
		{"lake.engineProbeTimeout", cfg.Lake.EngineProbeTimeout, 2 * time.Second, &p.EngineProbeTimeout, minPositive, v1.MaxDuration},
		{"workflow.artifactPollInterval", cfg.Workflow.ArtifactPollInterval, 5 * time.Second, &p.ArtifactPollInterval, minPositive, v1.MaxDuration},
		{"workflow.defaultRetryBackoff", cfg.Workflow.DefaultRetryBackoff, 0, &p.DefaultRetryBackoff, 0, v1.MaxRetryBackoff},
		{"eventing.bucketRecheckInterval", cfg.Eventing.BucketRecheckInterval, 15 * time.Second, &p.BucketRecheckInterval, minPositive, v1.MaxDuration},
		{"eventing.deliveryBackoffInitial", cfg.Eventing.DeliveryBackoffInitial, 100 * time.Millisecond, &p.DeliveryBackoffInitial, minPositive, v1.MaxDuration},
		{"eventing.deliveryBackoffMax", cfg.Eventing.DeliveryBackoffMax, 0, &p.DeliveryBackoffMax, minPositive, v1.MaxDuration},
		{"invoke.activationTimeout", cfg.Invoke.ActivationTimeout, 30 * time.Second, &p.ActivationTimeout, minPositive, v1.MaxDuration},
		{"invoke.reclaimInterval", cfg.Invoke.ReclaimInterval, 30 * time.Second, &p.ReclaimInterval, minPositive, v1.MaxDuration},
		{"server.shutdownTimeout", cfg.Server.ShutdownTimeout, 15 * time.Second, &p.ShutdownTimeout, minPositive, v1.MaxDuration},
		{"server.network.workerSyncInterval", cfg.Server.Network.WorkerSyncInterval, 2 * time.Second, &p.WorkerSyncInterval, minPositive, v1.MaxDuration},
		{"app.upgradeTimeout", cfg.App.UpgradeTimeout, 0, &p.AppUpgradeTimeout, minPositive, v1.MaxDuration},
		{"runtime.livenessTimeout", cfg.Runtime.LivenessTimeout, 0, &p.LivenessTimeout, minPositive, v1.MaxDuration},
		{"runtime.readinessTimeout", cfg.Runtime.ReadinessTimeout, 5 * time.Second, &p.ReadinessTimeout, minPositive, v1.MaxDuration},
		{"health.storageProbeInterval", cfg.Health.StorageProbeInterval, 10 * time.Second, &p.StorageProbeInterval, minPositive, v1.MaxDuration},
		{"health.storageProbeTimeout", cfg.Health.StorageProbeTimeout, 2 * time.Second, &p.StorageProbeTimeout, minPositive, v1.MaxDuration},
	}
	for _, k := range keys {
		d, err := parseDuration(k.key, k.value, k.def, k.lo, k.hi)
		if err != nil {
			return funcd.Pacing{}, err
		}
		*k.dst = d
	}
	maxSet := p.DeliveryBackoffMax > 0
	if !maxSet {
		p.DeliveryBackoffMax = max(minDeliveryBackoffMax, p.DeliveryBackoffInitial)
	}
	upgradeSet := p.AppUpgradeTimeout > 0
	if !upgradeSet {
		p.AppUpgradeTimeout = math.MaxInt64 // twice a bootTimeout above half the range saturates
		if p.BootTimeout <= math.MaxInt64/2 {
			p.AppUpgradeTimeout = max(minAppUpgradeTimeout, 2*p.BootTimeout)
		}
	}
	livenessSet := p.LivenessTimeout > 0
	if !livenessSet {
		p.LivenessTimeout = funcd.DefaultLivenessTimeout(p.SupervisionPeriod)
	}
	refuse := func(key string, d time.Duration, want string) error {
		return fault.Invalidf("buildOptions", "config key %q has invalid value %q (want %s)", key, d.String(), want)
	}
	switch {
	case p.BootTimeout <= p.ActivationTimeout:
		return funcd.Pacing{}, refuse("runtime.bootTimeout", p.BootTimeout, "more than invoke.activationTimeout, "+p.ActivationTimeout.String())
	case p.HandOutSettle > p.DrainGrace:
		return funcd.Pacing{}, refuse("runtime.handOutSettle", p.HandOutSettle, "at most runtime.drainGrace, "+p.DrainGrace.String())
	case maxSet && p.DeliveryBackoffMax < p.DeliveryBackoffInitial:
		return funcd.Pacing{}, refuse("eventing.deliveryBackoffMax", p.DeliveryBackoffMax, "at least eventing.deliveryBackoffInitial, "+p.DeliveryBackoffInitial.String())
	case upgradeSet && p.AppUpgradeTimeout <= p.BootTimeout:
		return funcd.Pacing{}, refuse("app.upgradeTimeout", p.AppUpgradeTimeout, "more than runtime.bootTimeout, "+p.BootTimeout.String())
	case livenessSet && p.LivenessTimeout/2 < p.SupervisionPeriod:
		return funcd.Pacing{}, refuse("runtime.livenessTimeout", p.LivenessTimeout, "at least twice runtime.supervisionPeriod, "+p.SupervisionPeriod.String())
	case p.StorageProbeTimeout >= p.StorageProbeInterval:
		return funcd.Pacing{}, refuse("health.storageProbeTimeout", p.StorageProbeTimeout, "less than health.storageProbeInterval, "+p.StorageProbeInterval.String())
	}
	return p, nil
}

// workloadBackupLimits is what a BackupSchedule's target may hold: the workloadBackup keys, checked by the config loader.
func workloadBackupLimits(cfg config.Config) (workload.Limits, error) {
	keyBytes, err := cfg.WorkloadBackupMaxListedKeyBytes()
	if err != nil {
		return workload.Limits{}, err
	}
	return workload.Limits{CopyMembers: cfg.WorkloadBackup.MaxCopyMembers, ListedKeys: cfg.WorkloadBackup.MaxListedKeys, ListedKeyBytes: keyBytes}, nil
}

// The config duration bounds (ADR-0194): minPositive for a key that must be positive, maxStopGrace for
// runtime.process.stopGrace and runtime.containerd.stopGrace (ADR-0167, ADR-0277) and minRetryBackoffMax for
// controller.retryBackoffMax (ADR-0163, as funcd.WithPacing checks it).
const (
	minPositive        = v1.Duration(time.Millisecond)
	maxStopGrace       = v1.Duration(10 * time.Second)
	minRetryBackoffMax = v1.Duration(5 * time.Millisecond)
	// minKeyRotationPeriod keeps a tenth of the period, the renewal margin, at 6 minutes or more (ADR-0270).
	minKeyRotationPeriod = v1.Duration(time.Hour)
)

// s3KeyRotationPeriod parses s3gateway.keyRotationPeriod (ADR-0270): at least 1h, default 24h.
func s3KeyRotationPeriod(cfg config.Config) (time.Duration, error) {
	return parseDuration("s3gateway.keyRotationPeriod", cfg.S3Gateway.KeyRotationPeriod, 24*time.Hour, minKeyRotationPeriod, v1.MaxDuration)
}

// renewalFits checks that a key renewal lands inside its pair's validity (ADR-0270): a renewal may start as late as a
// twentieth of s3gateway.keyRotationPeriod before the pair's shortest end, after a supervision period to be seen, and
// then takes runtime.drainGrace and two drain polls to drain and the longest stop to end.
func renewalFits(period time.Duration, p funcd.Pacing) error {
	need := p.SupervisionPeriod + p.DrainGrace + 2*p.DrainPollInterval + time.Duration(maxStopGrace)
	if 20*need < period {
		return nil
	}
	return fault.Invalidf("buildOptions", "config key %q has invalid value %q (want more than 20 × (runtime.supervisionPeriod + "+
		"runtime.drainGrace + 2 × runtime.drainPollInterval + %s), %s)", "s3gateway.keyRotationPeriod", period.String(),
		time.Duration(maxStopGrace).String(), (20 * need).String())
}

// processStopGrace parses runtime.process.stopGrace (ADR-0167): 1ms to 10s, default 3s.
func processStopGrace(cfg config.Config) (time.Duration, error) {
	return parseDuration("runtime.process.stopGrace", cfg.Runtime.Process.StopGrace, 3*time.Second, minPositive, maxStopGrace)
}

// containerdStopGrace parses runtime.containerd.stopGrace (ADR-0277): 1ms to 10s, default 10s.
func containerdStopGrace(cfg config.Config) (time.Duration, error) {
	return parseDuration("runtime.containerd.stopGrace", cfg.Runtime.Containerd.StopGrace, containerd.DefaultStopGrace, minPositive, maxStopGrace)
}

// parseDuration parses the optional duration at config key with the API grammar and bounds it to [lo, hi]
// (ADR-0194): empty ⇒ def; a malformed or out-of-bounds value ⇒ fault.Invalid naming the key (ADR-0061), never a
// silent fall back to def.
func parseDuration(key, s string, def time.Duration, lo, hi v1.Duration) (time.Duration, error) {
	const op = "buildOptions"
	if s == "" {
		return def, nil
	}
	d, err := v1.ParseDuration(s)
	if err != nil {
		return 0, fault.Wrapf(err, fault.Invalid, op, "config key %q", key)
	}
	if err := v1.CheckDuration(op, fmt.Sprintf("config key %q", key), d, lo, hi); err != nil {
		return 0, err
	}
	return time.Duration(d), nil
}

// trustedProxies is server.trustedProxies, which config.Validate checked, over the worker subnet that a cidrs entry never
// trusts: runtime.containerd.subnetCIDR under containerd, none on the process runtime (ADR-0354 Decision 3).
func trustedProxies(cfg config.Config) edge.Proxies {
	var p edge.Proxies
	if cfg.Runtime.Mode == "containerd" {
		p.Workers, _ = netip.ParsePrefix(cfg.Runtime.Containerd.SubnetCIDR)
	}
	for _, e := range cfg.Server.TrustedProxies {
		entry := edge.TrustedProxy{AddonKinds: e.AddonKinds, Header: e.Header}
		for _, r := range e.CIDRs {
			if pfx, err := netip.ParsePrefix(r); err == nil {
				entry.CIDRs = append(entry.CIDRs, pfx.Masked())
			}
		}
		p.Entries = append(p.Entries, entry)
	}
	return p
}

// limitsConfig maps server.limits to the data-plane limiter's Config (ADR-0112, ADR-0164).
func limitsConfig(cfg config.Config) limit.Config {
	l := cfg.Server.Limits
	return limit.Config{
		RatePerMin:   l.RatePerMin,
		Burst:        l.Burst,
		Key:          limit.Key(l.Key),
		MaxBodyBytes: l.MaxBodyBytes,
		MaxInFlight:  l.MaxInFlight,
		MaxKeys:      l.MaxKeys,
	}
}

// buildStore constructs the metastore, activating ADR-0022's at-rest encryptor for Secret values
// when secrets.encryptionKeyFile is set. Absent ⇒ no encryptor + a warning that Secret values are
// unencrypted in the durable-store lane (the default in-memory store is ephemeral, ADR-0061 §5).
func buildStore(cfg config.Config, log *slog.Logger) (store.Store, error) {
	enc, err := secretEncryptor(cfg)
	if err != nil {
		return nil, err
	}
	var opts []store.Option
	if enc != nil {
		opts = append(opts, store.WithEncryptor([]v1.Kind{v1.KindSecret}, enc))
	} else if cfg.Storage.Mode != "memory" {
		log.Warn("funcd: no secrets.encryptionKeyFile — Secret values are NOT encrypted in the durable-store lane (set a 32-byte key file)")
	}
	// memory = ephemeral (ADR-0043); file = durable pure-Go Badger metastore at Storage.MetastoreDir
	// (default <dataDir>/store, ADR-0065) — its own dedicated instance.
	if cfg.Storage.Mode == "memory" {
		return store.New(memory.New(), opts...), nil
	}
	eng, err := badgerstore.Open(cfg.Storage.MetastoreDir)
	if err != nil {
		return nil, err
	}
	st := store.New(eng, opts...)
	if err := checkSecretsDecode(st, enc != nil); err != nil {
		_ = st.Close()
		return nil, err
	}
	return st, nil
}

// checkSecretsDecode reads every stored Secret once at startup, so a secrets.encryptionKeyFile that
// does not match how the durable store's Secrets were written (issue #93) stops funcd with a clear
// error instead of failing every Secret read, write and delete later.
func checkSecretsDecode(st store.Store, keyed bool) error {
	_, err := st.List(context.Background(), v1.KindSecret.GVK(), store.ListOptions{})
	switch {
	case err == nil:
		return nil
	case keyed:
		return fmt.Errorf("a stored Secret opens with neither secrets.encryptionKeyFile nor secrets.previous: it was written with another key, or with none — set secrets.previous.encryptionKeyFile to that key, or secrets.previous.none: %w", err)
	default:
		return fmt.Errorf("stored Secrets are encrypted but secrets.encryptionKeyFile is not set — set it to the key they were written with: %w", err)
	}
}

// logBackupFindings logs config.CheckBackup's and config.CheckBlob's warnings, one line each (ADR-0205 Decision 3,
// ADR-0208 Decision 1); Validate refused their errors. With a target, envelope.New logs ADR-0204 Decision 2's two encryption warnings itself, so they are not
// repeated here.
func logBackupFindings(cfg config.Config, log *slog.Logger) {
	sealed := cfg.Backup.Target != ""
	for _, f := range slices.Concat(cfg.CheckBackup(), cfg.CheckBlob(), cfg.CheckBridge()) {
		if f.Error || sealed && (f.Key == "backup.encryption.none" || f.Key == "backup.encryption.recipients") {
			continue
		}
		log.Warn(f.Message, "key", f.Key)
	}
}

// bridgeAddress is the address the lake proxies, the SQL change feed and a derived S3 endpoint use (ADR-0238): the
// config's bridge address under containerd; false for the process runtime, which keeps the shared loopback.
func bridgeAddress(cfg config.Config) (netip.Addr, bool) {
	if cfg.Runtime.Mode != "containerd" {
		return netip.Addr{}, false
	}
	a, err := cfg.BridgeAddress()
	return a, err == nil
}

// internalAllow is the egress internal allow list: the configured entries and, where the engines run, the change
// feed on the bridge address (ADR-0235 Decision 2, ADR-0238).
func internalAllow(cfg config.Config) []string {
	internal := slices.Clone(cfg.Server.Network.InternalAllow)
	if bridge, ok := bridgeAddress(cfg); ok {
		internal = append(internal, net.JoinHostPort(bridge.String(), strconv.Itoa(cmp.Or(cfg.SQL.ChangeFeedPort, 7075))))
	}
	return internal
}

// s3Endpoint is the S3 URL a worker is given (ADR-0085 as ADR-0238 supersedes it in part): s3gateway.endpoint when set;
// else http://<bridge address>:<port> when the gateway listens on an empty or unspecified host or on the bridge address
// itself; else "", for the library's http://<listenAddr>.
func s3Endpoint(cfg config.Config) string {
	if cfg.S3Gateway.Endpoint != "" {
		return cfg.S3Gateway.Endpoint
	}
	bridge, ok := bridgeAddress(cfg)
	if !ok {
		return ""
	}
	host, port, err := net.SplitHostPort(cfg.S3Gateway.ListenAddr)
	if err != nil {
		return ""
	}
	if a, perr := netip.ParseAddr(host); host != "" && (perr != nil || !a.IsUnspecified() && a != bridge) {
		return ""
	}
	return "http://" + net.JoinHostPort(bridge.String(), port)
}

// backupRunner builds the backup runner when the platform backup (backup.target with storage.mode file) or the KV
// export is on (ADR-0205 Decision 2), nil otherwise; with the platform backup it opens the target, which the caller
// closes, and asks held before each run (ADR-0206 Decision 6; nil ⇒ never held). A backup.Open error refuses the start.
func backupRunner(ctx context.Context, cfg config.Config, sealer *envelope.Sealer, meter metric.Meter, log *slog.Logger, held *hold.Hold) (*runner.Runner, backup.Target, error) {
	file := cfg.Storage.Mode == "file"
	platform, kv := file && cfg.Backup.Target != "", file && cfg.Kvstore.Backup.Enabled
	if !platform && !kv {
		return nil, nil, nil
	}
	times, err := cfg.BackupTimes()
	if err != nil {
		return nil, nil, err
	}
	rc := runner.Config{Times: times, Meter: meter, Logger: log}
	if held != nil {
		rc.Hold = held
	}
	if platform {
		rc.Target, err = backup.Open(ctx, platformBackupConfig(cfg, log))
		if err != nil {
			return nil, nil, err
		}
		rc.Sealer = sealer
	}
	runs, err := runner.New(rc)
	if err != nil {
		if rc.Target != nil {
			_ = rc.Target.Close()
		}
		return nil, nil, err
	}
	return runs, rc.Target, nil
}

// platformBackupConfig is the platform backup target's backup.Config (ADR-0203), which the blob mirror opens too.
func platformBackupConfig(cfg config.Config, log *slog.Logger) backup.Config {
	r := cfg.Backup.Retention
	return backup.Config{
		Target:          cfg.Backup.Target,
		CredentialsFile: cfg.Backup.CredentialsFile,
		DataDir:         cfg.Storage.DataDir,
		SingleWriter:    cfg.Backup.SingleWriter,
		Retention:       backup.Retention{Hourly: r.Hourly, Daily: r.Daily, Weekly: r.Weekly, Verified: r.Verified},
		Logger:          log,
	}
}

// mirrorFor builds the local blob store's mirror while the platform backup runs and the store is local (ADR-0208
// Decision 4): its own bucket on backup.target, the target's Ready and Conditional, the run's sealer, the hold and
// Recorder("blob"). start runs its Loop on serve's signal context; closer waits for the Loop and closes the bucket.
func mirrorFor(ctx context.Context, cfg config.Config, runs *runner.Runner, target backup.Target, sealer *envelope.Sealer,
	held *hold.Hold, log *slog.Logger) (start func(context.Context), closer func() error, err error) {
	noop := func(context.Context) {}
	if target == nil || cfg.Blob.Target != "" || cfg.Storage.Mode != "file" {
		return noop, noopClose, nil
	}
	times, err := cfg.BlobTimes()
	if err != nil {
		return noop, noopClose, err
	}
	bt, err := cfg.BackupTimes()
	if err != nil {
		return noop, noopClose, err
	}
	url, err := backup.TargetURL(platformBackupConfig(cfg, log))
	if err != nil {
		return noop, noopClose, err
	}
	b, err := gocloud.OpenWith(ctx, url, gocloud.OpenOptions{CredentialsFile: cfg.Backup.CredentialsFile})
	if err != nil {
		return noop, noopClose, fault.Wrapf(err, fault.Invalid, "buildOptions", "backup.target: open it for the blob mirror")
	}
	mc := blobmirror.Config{
		Dir:           blobDir(cfg),
		Target:        b,
		Ready:         targetReady(target),
		Seal:          sealer.Seal(),
		Recipients:    sealer.Keys().Recipients,
		Interval:      times.Interval,
		Rebaseline:    times.Rebaseline,
		Retention:     times.Retention,
		RetryInterval: bt.RetryInterval,
		Logger:        log,
		Record:        runs.Recorder("blob"),
		LakeData:      funcd.LakeData,
	}
	if held != nil {
		mc.Hold = held
	}
	m, err := blobmirror.New(mc)
	if err != nil {
		_ = b.Close()
		return noop, noopClose, err
	}
	prefix, days := blobmirror.LifecycleRule(times.Rebaseline, times.Retention)
	log.Info("blob mirror: set one lifecycle expiry on the backup target's blob/ prefix (days)", "key", "backup.target",
		"prefix", prefix, "days", days)
	var started atomic.Bool
	done := make(chan struct{})
	start = func(runCtx context.Context) {
		started.Store(true)
		go func() {
			defer close(done)
			m.Loop(runCtx)
		}()
	}
	closer = func() error {
		if started.Load() {
			<-done
		}
		return b.Close()
	}
	return start, closer, nil
}

// blobStoreURL is the blob store's URL: blob.target, else the file:// URL of blob.dir.
func blobStoreURL(cfg config.Config) string {
	if cfg.Blob.Target != "" {
		return cfg.Blob.Target
	}
	return gocloud.FileURL(blobDir(cfg))
}

// blobDir is the local blob store, blob.dir, which config.Load derives as <storage.dataDir>/blob.
func blobDir(cfg config.Config) string {
	if cfg.Blob.Dir != "" {
		return cfg.Blob.Dir
	}
	return filepath.Join(cfg.Storage.DataDir, "blob")
}

// backupParent is the generation restore.json names while the metastore is on the timeline that restore minted
// (restore.Parent, ADR-0206): each generation's parent. ADR-0205 left it to the later of ADR-0206 and ADR-0207 to wire.
func backupParent(ctx context.Context, cfg config.Config, st store.Store) (*backup.GenRef, error) {
	tl, err := restore.Timeline(ctx, st)
	if err != nil {
		return nil, err
	}
	return restore.Parent(cfg.Storage.DataDir, tl)
}

// backupMeter is the backup runner's meter (ADR-0205 Decision 5); a no-op one without telemetry.
func backupMeter(t *observability.Telemetry) metric.Meter {
	if t == nil {
		return metricnoop.NewMeterProvider().Meter("funcd.backup")
	}
	return t.MeterProvider().Meter("funcd.backup")
}

// secretEncryptor builds the at-rest Secret encryptor from secrets.encryptionKeyFile (ADR-0022): a
// 32-byte key file → an AES-256-GCM encryptor, which also opens what secrets.previous names (ADR-0380);
// "" ⇒ nil (no encryption); a non-32-byte key ⇒ a fault.Invalid (never silently weak crypto).
func secretEncryptor(cfg config.Config) (store.Encryptor, error) {
	keys, err := envelope.ReadSecretsKeys(cfg)
	if err != nil || keys.Current == nil {
		return nil, err
	}
	return aesgcm.NewKeyring(keys)
}

// configSource labels where the config came from, for the startup log.
func configSource(path string) string {
	if path == "" {
		return "defaults (no funcdconfig.yaml)"
	}
	return path
}

// substrateOptions builds the blob + bus drivers for the daemon (ADR-0043): in-memory (ephemeral, no disk) under
// storage.mode memory, else a file-backed bus under the data dir and the blob store: the versioned S3-compatible
// blob.target (ADR-0208), checked before it serves and wrapped in blob.NoSign, or the local store at blob.dir. The
// backup targets are checked against the store's failure domain. It returns the options, the active substrate label
// for the startup log, and the bucket and bus (so the opt-in KV CDC can publish to the bus, ADR-0068, and a failed
// buildOptions can close both). The platform owns + closes the drivers.
func substrateOptions(ctx context.Context, cfg config.Config, log *slog.Logger) (_ []funcd.Option, _ string, _ blob.Bucket, _ bus.Bus, err error) {
	if cfg.Storage.Mode == "memory" {
		bucket, err := gocloud.Open(ctx, "mem://")
		if err != nil {
			return nil, "", nil, nil, fmt.Errorf("open in-memory blob: %w", err)
		}
		messaging, err := nats.Open(ctx, nats.Options{Storage: nats.MemoryStorage})
		if err != nil {
			return nil, "", nil, nil, fmt.Errorf("open in-memory bus: %w", err)
		}
		return []funcd.Option{funcd.WithBlob(bucket), funcd.WithBus(messaging)}, "memory", bucket, messaging, nil
	}
	if err := checkDomains(cfg, log); err != nil {
		return nil, "", nil, nil, err
	}
	natsDir := filepath.Join(cfg.Storage.DataDir, "nats")
	if err := os.MkdirAll(natsDir, 0o700); err != nil {
		return nil, "", nil, nil, fmt.Errorf("create nats dir %s: %w", natsDir, err)
	}
	var bucket blob.Bucket
	if cfg.Blob.Target != "" {
		if bucket, err = remoteStore(ctx, cfg, log); err != nil {
			return nil, "", nil, nil, err
		}
	} else {
		dir := blobDir(cfg)
		if err := os.MkdirAll(dir, 0o700); err != nil {
			return nil, "", nil, nil, fmt.Errorf("create blob dir %s: %w", dir, err)
		}
		if bucket, err = gocloud.Open(ctx, gocloud.FileURL(dir)); err != nil {
			return nil, "", nil, nil, fmt.Errorf("open file blob: %w", err)
		}
	}
	messaging, err := nats.Open(ctx, nats.Options{Storage: nats.FileStorage, StoreDir: natsDir})
	if err != nil {
		_ = bucket.Close()
		return nil, "", nil, nil, fmt.Errorf("open file bus: %w", err)
	}
	return []funcd.Option{funcd.WithBlob(bucket), funcd.WithBus(messaging)}, "file", bucket, messaging, nil
}

// remoteStore opens blob.target and checks its protection (ADR-0208 Decision 2): versioning not Enabled, or a
// refused or unimplemented read, refuses the start naming blob.allowUnversioned (with it true, a warning); no Object
// Lock warns once; no answer refuses it with fault.Unavailable.
func remoteStore(ctx context.Context, cfg config.Config, log *slog.Logger) (blob.Bucket, error) {
	const op = "buildOptions"
	b, err := gocloud.OpenWith(ctx, cfg.Blob.Target, gocloud.OpenOptions{CredentialsFile: cfg.Blob.CredentialsFile})
	if err != nil {
		return nil, fault.Wrapf(err, fault.Invalid, op, "blob.target: open the store")
	}
	v, ok := b.(blob.Versioned)
	if !ok {
		_ = b.Close()
		return nil, fault.Invalidf(op, "blob.target %q is no versioned store", cfg.Blob.Target)
	}
	st, err := v.Versioning(ctx)
	switch {
	case fault.KindOf(err) == fault.NotFound:
		_ = b.Close()
		return nil, fault.Wrapf(err, fault.Invalid, op, "blob.target: the bucket does not exist")
	case err != nil:
		_ = b.Close()
		return nil, fault.Wrapf(err, fault.Unavailable, op, "blob.target: read its versioning")
	case !st.Enabled && !cfg.Blob.AllowUnversioned:
		_ = b.Close()
		return nil, fault.Invalidf(op, "blob.target keeps no versions (versioning off, suspended or unreadable), so "+
			"nothing protects an object a bug or a leaked credential deletes; enable versioning, or set "+
			"blob.allowUnversioned to accept it")
	case !st.Enabled:
		log.WarnContext(ctx, "blob store keeps no versions: a deleted or overwritten object is gone", "key", "blob.allowUnversioned")
	case !st.ObjectLock:
		log.WarnContext(ctx, "blob store has no Object Lock: an administrator credential can still erase its versions",
			"key", "blob.target")
	}
	return blob.NoSign(b), nil
}

// checkDomains guards the backup targets against the store's failure domain (ADR-0208 Decision 3): the store itself
// refuses the start naming the key, the same provider warns. The KV export's target is the resolved one (ADR-0209
// Decision 1), named kvstore.backup.target only when it is the KV's own.
func checkDomains(cfg config.Config, log *slog.Logger) error {
	store := blobStoreURL(cfg)
	targets := []struct{ key, url string }{{"backup.target", cfg.Backup.Target}}
	if cfg.Kvstore.Backup.Enabled {
		kb, err := cfg.ResolveKVBackup()
		if err != nil {
			return err
		}
		if !kb.Shared { // an inherited target is backup.target, checked under its own key
			targets = append(targets, struct{ key, url string }{"kvstore.backup.target", kb.Target})
		}
	}
	for _, t := range targets {
		if t.url == "" {
			continue
		}
		o, err := gocloud.CompareDomains(store, t.url)
		if err != nil {
			return fault.Wrapf(err, fault.Invalid, "buildOptions", "%s", t.key)
		}
		switch o {
		case gocloud.OverlapStore:
			return fault.Invalidf("buildOptions", "%s is inside the blob store (the same bucket, or a directory in or "+
				"around blob.dir): a backup there falls with the store and its credential can delete it", t.key)
		case gocloud.OverlapProvider:
			log.Warn("backup target shares the blob store's provider (the same endpoint or device): one failure "+
				"takes both", "key", t.key)
		}
	}
	return nil
}

// bootSweeper is the containerd driver's boot sweep of every funcd namespace (ADR-0167, ADR-0186); off Linux the driver
// is a stub.
type bootSweeper interface {
	BootSweep(ctx context.Context) error
}

// noopClose is the execution closer for the process lane (nothing to tear down).
func noopClose() error { return nil }

// telemetryCloseTimeout bounds the telemetry shutdown of a failed buildOptions: nothing was recorded yet, so an
// unreachable collector must not delay the error (issue #507).
const telemetryCloseTimeout = time.Second

// telemetryCloser adapts the Telemetry's context-bounded Shutdown to buildOptions' io.Closer cleanup.
type telemetryCloser struct{ tel *observability.Telemetry }

func (c telemetryCloser) Close() error {
	ctx, cancel := context.WithTimeout(context.Background(), telemetryCloseTimeout)
	defer cancel()
	return c.tel.Shutdown(ctx)
}

// executionOptions selects the runtime driver + function-execution wiring from the resolved
// runtime.mode (ADR-0036/0061): "containerd" → the containerd/crun worker running curated images
// (its lane settings from cfg.Runtime.Containerd); else (default) → the process driver running the embedded
// Node shim. It returns a closer the caller must defer — for containerd mode it stops the
// ctrmanager-supervised private containerd (ADR-0054); for process mode it is a no-op.
func executionOptions(ctx context.Context, cfg config.Config, logger *slog.Logger) ([]funcd.Option, func() error, error) {
	grace, err := processStopGrace(cfg)
	if err != nil {
		return nil, noopClose, err
	}
	ctrGrace, err := containerdStopGrace(cfg)
	if err != nil {
		return nil, noopClose, err
	}
	if cfg.Runtime.Mode == "containerd" {
		return containerdOptions(ctx, cfg, ctrGrace, logger, ctrmanager.New, containerd.New)
	}

	// process mode (default, cross-platform): run the embedded Node shim and pool host on the process driver, which
	// reaps the workers a crashed run left in <dataDir>/process before the controllers start (ADR-0167).
	logger.WarnContext(ctx, "funcd: runtime.mode process — functions run as the daemon's OS user with no isolation (dev/test only, ADR-0011); set runtime.mode: containerd for untrusted functions")
	rt, err := process.Open(ctx, filepath.Join(cfg.Storage.DataDir, "process"), grace, logger)
	if err != nil {
		return nil, noopClose, fmt.Errorf("process runtime: %w", err)
	}
	opts, err := processShimOptions(ctx, cfg, logger)
	if err != nil {
		_ = rt.Close()
		return nil, noopClose, err
	}
	return append([]funcd.Option{funcd.WithRuntime(rt)}, opts...), rt.Close, nil
}

// containerdOptions brings the container runtime up through newManager (ctrmanager.New) and the containerd driver
// through newRuntime (containerd.New), where a test passes fakes, with stopGrace as its stop grace, and sweeps the
// funcd namespaces before any controller starts.
func containerdOptions(ctx context.Context, cfg config.Config, stopGrace time.Duration, logger *slog.Logger,
	newManager func(ctrmanager.Config) (ctrmanager.Manager, error),
	newRuntime func(containerd.Config) (fnruntime.Runtime, error),
) ([]funcd.Option, func() error, error) {
	c := cfg.Runtime.Containerd
	// ADR-0054: bring the container runtime up through the Manager. By default it starts +
	// supervises a PRIVATE containerd and imports the embedded curated images; with an external
	// socket set it returns that socket and starts no child. The driver dials whatever Ensure yields.
	mgrCfg := ctrmanager.Config{
		ExternalSocket: c.Socket,
		DataRoot:       c.Root,
		ImageOverride:  c.ImageOverride,
	}
	mgr, err := newManager(mgrCfg)
	if err != nil {
		return nil, noopClose, fmt.Errorf("build container manager: %w", err)
	}
	socket, err := mgr.Ensure(ctx)
	if err != nil {
		_ = mgr.Close()
		return nil, noopClose, fmt.Errorf("ensure container runtime (private containerd is Linux+root; set runtime.containerd.socket otherwise): %w", err)
	}
	curated := mgrCfg.Pullable(c.ImagePrefix)
	bridge, _ := bridgeAddress(cfg)
	cd, err := newRuntime(containerd.Config{
		Socket:      socket,
		Snapshotter: c.Snapshotter,
		CNIBinDir:   c.CNIBinDir,
		CNIConfDir:  c.CNIConfDir,
		StateDir:    c.StateDir,
		SubnetCIDR:  c.SubnetCIDR,
		Logger:      logger,
		StopGrace:   stopGrace,
		// An Addon's image is pulled from a registry that addons.registries lists, as its admission checked (ADR-0332).
		Pullable: func(ref string) bool {
			return curated(ref) || controlplane.AddonImageAllowed(ref, cfg.Addons.Registries)
		},
		Private:       c.Socket == "",
		Exited:        mgr.Exited(),
		Egress:        cfg.Server.Network.Egress,
		BridgeAddress: bridge,
	})
	if err != nil {
		_ = mgr.Close()
		return nil, noopClose, fmt.Errorf("containerd runtime (runtime.mode: containerd is Linux-only): %w", err)
	}
	// What a funcd namespace holds is a leftover of an earlier run: this driver runs none yet, so the sweep removes it
	// before any controller starts (ADR-0167, ADR-0186).
	if sw, ok := cd.(bootSweeper); ok {
		if serr := sw.BootSweep(ctx); serr != nil {
			logger.WarnContext(ctx, "funcd: could not clear everything an earlier run left in containerd", "error", serr)
		}
	}
	root, closeRoot, err := providerStorageRoot(cfg)
	if err != nil {
		_ = mgr.Close()
		return nil, noopClose, err
	}
	volOpts, closeVolumes, err := functionVolumes(ctx, cfg)
	if err != nil {
		_ = mgr.Close()
		_ = closeRoot()
		return nil, noopClose, err
	}
	closer := func() error { return errors.Join(mgr.Close(), closeVolumes(), closeRoot()) }
	scratchBytes, err := cfg.LakeScratchBytes()
	if err != nil {
		_ = closer()
		return nil, noopClose, err
	}
	scratchRoot, scratchMount := lakeScratchRoots(cfg)
	if cfg.Storage.Mode == "memory" {
		scratchRoot = filepath.Join(root, ".scratch") // removed with the temporary engine storage root
	}
	opts := []funcd.Option{funcd.WithRuntime(cd), funcd.WithContainerExecution(mgrCfg.ImageFor(c.ImagePrefix)),
		funcd.WithProviderStorage(root), funcd.WithLakeScratch(scratchBytes, scratchRoot, scratchMount)}
	if cfg.Storage.Mode == "memory" {
		opts = append(opts, funcd.WithEphemeralProviderStorage())
	}
	return append(opts, volOpts...), closer, nil
}

// functionVolumes opens the volume image on the containerd runtime when volumes.capacityBytes is set (ADR-0262 Decision
// 3): <dataDir>/volumes.img mounted at <dataDir>/volumes, or under storage.mode memory in a temporary directory the
// closer removes. Without the key volumes stay off; the process runtime never calls it, so a daemon there refuses them.
func functionVolumes(ctx context.Context, cfg config.Config) ([]funcd.Option, func() error, error) {
	capacity := cfg.Volumes.CapacityBytes
	if c := cfg.Volumes.Capacity; c != "" {
		if capacity != 0 {
			return nil, noopClose, errors.New("volumes.capacity and volumes.capacityBytes are both set: want at most one (ADR-0266)")
		}
		n, err := v1.ByteSize(c).Bytes()
		if err != nil {
			return nil, noopClose, fmt.Errorf("volumes.capacity: %w", err)
		}
		capacity = n
	}
	if capacity == 0 {
		return nil, noopClose, nil
	}
	dir, cleanup := cfg.Storage.DataDir, noopClose
	ephemeral := cfg.Storage.Mode == "memory"
	if ephemeral {
		tmp, err := os.MkdirTemp("", "funcd-volumes-")
		if err != nil {
			return nil, noopClose, fmt.Errorf("create the temporary volume directory: %w", err)
		}
		dir, cleanup = tmp, func() error { return os.RemoveAll(tmp) }
	}
	fs, err := quotafs.Open(ctx, quotafs.Config{Image: filepath.Join(dir, "volumes.img"), Mount: filepath.Join(dir, "volumes"), CapacityBytes: capacity})
	if err != nil {
		_ = cleanup()
		return nil, noopClose, fmt.Errorf("open the volume image (volumes.capacityBytes): %w", err)
	}
	opt := funcd.WithFunctionVolumes(volume.Options{Root: fs.Root(), Limiter: fs, CapacityBytes: capacity}, ephemeral)
	return []funcd.Option{opt}, func() error { return errors.Join(fs.Close(), cleanup()) }, nil
}

// lakeScratchRoots are where the Lake engines' scratch images and their mount points live on the containerd runtime
// (ADR-0294): <dataDir>/scratch, mounted under <stateDir>/scratch.
func lakeScratchRoots(cfg config.Config) (images, mounts string) {
	return filepath.Join(cfg.Storage.DataDir, "scratch"), filepath.Join(cfg.Runtime.Containerd.StateDir, "scratch")
}

// providerStorageRoot is the add-on engines' storage root on the containerd runtime (ADR-0231 Decision 5):
// <dataDir>/providers, or with storage.mode memory a temporary directory that the returned closer removes.
func providerStorageRoot(cfg config.Config) (string, func() error, error) {
	if cfg.Storage.Mode != "memory" {
		return filepath.Join(cfg.Storage.DataDir, "providers"), noopClose, nil
	}
	dir, err := os.MkdirTemp("", "funcd-providers-")
	if err != nil {
		return "", noopClose, fmt.Errorf("create the temporary engine storage root: %w", err)
	}
	return dir, func() error { return os.RemoveAll(dir) }, nil
}

// processShimOptions extracts the embedded Node shim and pool host, and the Python shim when a usable python3 is
// present, for the process driver.
func processShimOptions(ctx context.Context, cfg config.Config, logger *slog.Logger) ([]funcd.Option, error) {
	var opts []funcd.Option
	node := envOr("FUNCD_NODE", "")
	if node == "" {
		if p, lerr := exec.LookPath("node"); lerr == nil {
			node = p
		}
	}
	if node == "" {
		logger.WarnContext(ctx, "funcd: node not found — functions will NOT execute (control plane only); set FUNCD_NODE or FUNCD_RUNTIME=containerd")
		return opts, nil
	}
	shimPath := filepath.Join(cfg.Storage.DataDir, "shim.mjs")
	if werr := os.WriteFile(shimPath, shimnode.Shim, 0o600); werr != nil {
		return nil, fmt.Errorf("extract runtime shim to %s: %w", shimPath, werr)
	}
	// The node pool host (ADR-0046): node functions that name one spec.pooling.worker share it.
	poolPath := filepath.Join(cfg.Storage.DataDir, "pool.mjs")
	if werr := os.WriteFile(poolPath, shimnode.Pool, 0o600); werr != nil {
		return nil, fmt.Errorf("extract pool shim to %s: %w", poolPath, werr)
	}
	opts = append(opts, funcd.WithRuntimeShim(node, shimPath), funcd.WithPoolShim(node, poolPath),
		funcd.WithPoolManifestDir(filepath.Join(cfg.Storage.DataDir, "pool")))

	// Optional second curated language — the Python shim (ADR-0049). If a python3 is present and can
	// import the extracted shim package (it needs Python ≥3.12 and only its stdlib, ADR-0304), register
	// it for the `python*` runtime family; node functions are unaffected when it is absent or unusable.
	python := envOr("FUNCD_PYTHON", "")
	if python == "" {
		if p, lerr := exec.LookPath("python3"); lerr == nil {
			python = p
		}
	}
	if python == "" {
		logger.InfoContext(ctx, "funcd: python3 not found — python functions will not execute in process mode (set FUNCD_PYTHON); node functions unaffected")
		return opts, nil
	}
	shimEntry, poolEntry, perr := shimpython.Extract(filepath.Join(cfg.Storage.DataDir, "shim-python"))
	if perr != nil {
		return nil, fmt.Errorf("extract python runtime shim: %w", perr)
	}
	if reason := process.PythonShimLoadError(ctx, python, filepath.Dir(shimEntry)); reason != "" {
		logger.WarnContext(ctx, "funcd: python cannot load the runtime shim — python functions will not execute in process mode (set FUNCD_PYTHON to a Python ≥3.12); node functions unaffected",
			"python", python, "reason", reason)
		return opts, nil
	}
	opts = append(opts, funcd.WithRuntimeShimFor("python", python, shimEntry))

	// Python worker pooling (ADR-0050) needs `concurrent.interpreters` (Python ≥3.14). Register the
	// subinterpreter pool host for the python* family only when the interpreter supports it; below
	// 3.14, python functions still run solo (the runtime shim above), they just don't co-pool.
	if pythonAtLeast314(python) {
		opts = append(opts, funcd.WithPoolShimFor("python", python, poolEntry))
	} else {
		logger.InfoContext(ctx, "funcd: python < 3.14 — python worker pooling disabled (needs concurrent.interpreters); python functions run solo")
	}
	return opts, nil
}

// pythonAtLeast314 reports whether the interpreter at path is Python ≥3.14 (the floor for the
// subinterpreter pool host, ADR-0050). Best-effort: a non-zero exit / missing interpreter ⇒ false.
func pythonAtLeast314(python string) bool {
	cmd := exec.Command(python, "-c", "import sys; raise SystemExit(0 if sys.version_info >= (3, 14) else 1)")
	return cmd.Run() == nil
}

// envOr returns the env var value or a default.
func envOr(key, def string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return def
}
