// Command macpowerlab is the production Go entry point for monitoring,
// attribution, benchmark control, reports, parity, packaging, and the local API.
package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/Sil3ntVip3r/Mac-Power-Lab/internal/archive"
	"github.com/Sil3ntVip3r/Mac-Power-Lab/internal/benchmark"
	"github.com/Sil3ntVip3r/Mac-Power-Lab/internal/collector"
	"github.com/Sil3ntVip3r/Mac-Power-Lab/internal/config"
	"github.com/Sil3ntVip3r/Mac-Power-Lab/internal/execx"
	"github.com/Sil3ntVip3r/Mac-Power-Lab/internal/legacy"
	"github.com/Sil3ntVip3r/Mac-Power-Lab/internal/model"
	"github.com/Sil3ntVip3r/Mac-Power-Lab/internal/parity"
	plistx "github.com/Sil3ntVip3r/Mac-Power-Lab/internal/plist"
	"github.com/Sil3ntVip3r/Mac-Power-Lab/internal/priority"
	"github.com/Sil3ntVip3r/Mac-Power-Lab/internal/report"
	"github.com/Sil3ntVip3r/Mac-Power-Lab/internal/server"
	"github.com/Sil3ntVip3r/Mac-Power-Lab/internal/store"
	"github.com/Sil3ntVip3r/Mac-Power-Lab/internal/tui"
	"github.com/Sil3ntVip3r/Mac-Power-Lab/internal/version"
)

const maxParseInputBytes int64 = 32 << 20

func main() {
	if err := run(os.Args[1:]); err != nil {
		fmt.Fprintln(os.Stderr, "ERROR:", err)
		os.Exit(1)
	}
}

func run(args []string) error {
	if len(args) == 0 {
		usage()
		return nil
	}
	switch args[0] {
	case "monitor":
		return runMonitor(args[1:])
	case "apps":
		return runApps(args[1:])
	case "benchmark":
		return runBenchmark(args[1:])
	case "build-native":
		return runBuildNative(args[1:])
	case "report":
		return runReport(args[1:])
	case "compare":
		return runCompare(args[1:])
	case "sensors":
		return runSensors(args[1:])
	case "logs":
		return runLogs(args[1:])
	case "support":
		return runSupport(args[1:])
	case "parity":
		return runParity(args[1:])
	case "parse":
		return runParse(args[1:])
	case "serve":
		return runServe(args[1:])
	case "legacy":
		return runLegacy(args[1:])
	case "version", "--version", "-v":
		fmt.Printf("MacPowerLab v%s (%s/%s)\n", version.Version, runtime.GOOS, runtime.GOARCH)
		return nil
	case "help", "--help", "-h":
		usage()
		return nil
	default:
		return fmt.Errorf("unknown command %q; run `macpowerlab help`", args[0])
	}
}

type commonFlagBindings struct {
	cfg                  *config.Config
	profile              string
	legacyInterval       time.Duration
	uiRefresh            time.Duration
	batteryInterval      time.Duration
	powermetricsInterval time.Duration
	processInterval      time.Duration
	logging              bool
	logInterval          time.Duration
	processNice          int
}

func commonFlags(fs *flag.FlagSet, cfg *config.Config) *commonFlagBindings {
	runtimeSettings := cfg.Runtime
	bindings := &commonFlagBindings{
		cfg:                  cfg,
		profile:              runtimeSettings.Profile,
		legacyInterval:       time.Duration(runtimeSettings.BatteryCollectionMS) * time.Millisecond,
		uiRefresh:            time.Duration(runtimeSettings.UIRefreshMS) * time.Millisecond,
		batteryInterval:      time.Duration(runtimeSettings.BatteryCollectionMS) * time.Millisecond,
		powermetricsInterval: time.Duration(runtimeSettings.PowermetricsMS) * time.Millisecond,
		processInterval:      time.Duration(runtimeSettings.AppAttributionMS) * time.Millisecond,
		logging:              runtimeSettings.LoggingEnabled,
		logInterval:          time.Duration(runtimeSettings.LogIntervalMS) * time.Millisecond,
		processNice:          runtimeSettings.ProcessNice,
	}
	fs.StringVar(&cfg.DataDir, "data-dir", cfg.DataDir, "private data directory")
	fs.StringVar(&bindings.profile, "profile", bindings.profile, "runtime profile: default, high-responsiveness, balanced, low-overhead, live-only, custom")
	fs.DurationVar(&bindings.legacyInterval, "interval", bindings.legacyInterval, "legacy battery/UI interval override")
	fs.DurationVar(&bindings.uiRefresh, "ui-refresh", bindings.uiRefresh, "live UI refresh interval")
	fs.DurationVar(&bindings.batteryInterval, "battery-interval", bindings.batteryInterval, "battery collection interval")
	fs.DurationVar(&bindings.powermetricsInterval, "powermetrics-interval", bindings.powermetricsInterval, "system powermetrics sample interval")
	fs.DurationVar(&bindings.processInterval, "process-interval", bindings.processInterval, "process/app attribution sample interval")
	fs.BoolVar(&bindings.logging, "logging", bindings.logging, "enable durable power/app sample logging")
	fs.DurationVar(&bindings.logInterval, "log-interval", bindings.logInterval, "durable sample log interval")
	fs.IntVar(&bindings.processNice, "process-nice", bindings.processNice, "ordinary process nice value (-5 through 10)")
	fs.IntVar(&cfg.TopApps, "top-apps", cfg.TopApps, "number of attributed apps retained")
	fs.BoolVar(&cfg.AppAttribution, "apps", cfg.AppAttribution, "enable app power attribution")
	fs.BoolVar(&cfg.SQLite, "sqlite", cfg.SQLite, "write optional SQLite mirror when sqlite3 is available")
	fs.StringVar(&cfg.NativeDir, "native-dir", cfg.NativeDir, "native workload source directory")
	fs.StringVar(&cfg.NativeBinDir, "native-bin-dir", cfg.NativeBinDir, "native workload binary directory")
	fs.BoolVar(&cfg.NoColor, "no-color", cfg.NoColor, "disable ANSI colors")
	return bindings
}

func (bindings *commonFlagBindings) apply(fs *flag.FlagSet) error {
	if bindings == nil || bindings.cfg == nil {
		return errors.New("runtime flag bindings are not initialized")
	}
	visited := make(map[string]bool)
	fs.Visit(func(value *flag.Flag) { visited[value.Name] = true })
	settings := bindings.cfg.Runtime
	if visited["profile"] {
		profile := strings.ToLower(strings.TrimSpace(bindings.profile))
		profile = strings.NewReplacer("-", "_", " ", "_").Replace(profile)
		if profile == config.ProfileCustom {
			settings.Profile = config.ProfileCustom
		} else {
			var err error
			settings, err = config.SettingsForProfile(profile)
			if err != nil {
				return err
			}
		}
	}

	individualOverride := false
	applyDuration := func(name string, value time.Duration, destination *int64) error {
		if !visited[name] {
			return nil
		}
		if value%time.Millisecond != 0 {
			return fmt.Errorf("--%s must use whole milliseconds: %s", name, value)
		}
		*destination = value.Milliseconds()
		individualOverride = true
		return nil
	}
	if visited["interval"] {
		if bindings.legacyInterval%time.Millisecond != 0 {
			return fmt.Errorf("--interval must use whole milliseconds: %s", bindings.legacyInterval)
		}
		settings.UIRefreshMS = bindings.legacyInterval.Milliseconds()
		settings.BatteryCollectionMS = bindings.legacyInterval.Milliseconds()
		individualOverride = true
	}
	if err := applyDuration("ui-refresh", bindings.uiRefresh, &settings.UIRefreshMS); err != nil {
		return err
	}
	if err := applyDuration("battery-interval", bindings.batteryInterval, &settings.BatteryCollectionMS); err != nil {
		return err
	}
	if err := applyDuration("powermetrics-interval", bindings.powermetricsInterval, &settings.PowermetricsMS); err != nil {
		return err
	}
	if err := applyDuration("process-interval", bindings.processInterval, &settings.AppAttributionMS); err != nil {
		return err
	}
	if visited["logging"] {
		settings.LoggingEnabled = bindings.logging
		if !bindings.logging && !visited["log-interval"] {
			settings.LogIntervalMS = 0
		}
		if bindings.logging && settings.LogIntervalMS == 0 && !visited["log-interval"] {
			settings.LogIntervalMS = 1000
		}
		individualOverride = true
	}
	if err := applyDuration("log-interval", bindings.logInterval, &settings.LogIntervalMS); err != nil {
		return err
	}
	if visited["process-nice"] {
		settings.ProcessNice = bindings.processNice
		individualOverride = true
	}
	if individualOverride {
		config.ReconcileProfile(&settings)
	}
	bindings.cfg.Runtime = settings
	return bindings.cfg.Validate()
}

func loadRuntimeConfig(args []string) (config.Config, error) {
	cfg := config.Default()
	dataDir, err := dataDirOverride(args, cfg.DataDir)
	if err != nil {
		return config.Config{}, err
	}
	cfg.DataDir = dataDir
	settings, _, err := config.LoadRuntimeSettings(dataDir)
	if err != nil {
		return config.Config{}, err
	}
	cfg.Runtime = settings
	return cfg, nil
}

func dataDirOverride(args []string, fallback string) (string, error) {
	value := fallback
	for index := 0; index < len(args); index++ {
		argument := args[index]
		if argument == "--" {
			break
		}
		if argument == "--data-dir" || argument == "-data-dir" {
			if index+1 >= len(args) {
				return "", errors.New("data-dir flag requires a value")
			}
			index++
			value = args[index]
			continue
		}
		for _, prefix := range []string{"--data-dir=", "-data-dir="} {
			if strings.HasPrefix(argument, prefix) {
				value = strings.TrimPrefix(argument, prefix)
			}
		}
	}
	return value, nil
}

func applyConfiguredPriority(parent context.Context, settings model.RuntimeSettings) error {
	if parent == nil {
		return errors.New("priority parent context must not be nil")
	}
	ctx, cancel := context.WithTimeout(parent, 15*time.Second)
	defer cancel()
	return priority.Set(ctx, settings.ProcessNice)
}

func runMonitor(args []string) error {
	cfg, err := loadRuntimeConfig(args)
	if err != nil {
		return err
	}
	fs := flag.NewFlagSet("monitor", flag.ContinueOnError)
	bindings := commonFlags(fs, &cfg)
	duration := fs.Duration("duration", 0, "optional monitor duration; zero runs until Ctrl+C")
	safeMode := fs.Bool("safe", false, "disable app attribution and SQLite for minimum-overhead diagnostics")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if err := bindings.apply(fs); err != nil {
		return err
	}
	if *safeMode {
		cfg.AppAttribution = false
		cfg.SQLite = false
		cfg.SafeMode = true
		if cfg.Runtime.PowermetricsMS < 3000 {
			cfg.Runtime.PowermetricsMS = 3000
			config.ReconcileProfile(&cfg.Runtime)
		}
		if err := cfg.Validate(); err != nil {
			return err
		}
	}
	ctx, cancel := signalContext()
	defer cancel()
	if err := ensureSudoContext(ctx, true); err != nil {
		return err
	}
	if err := applyConfiguredPriority(ctx, cfg.Runtime); err != nil {
		return err
	}
	if *duration > 0 {
		var timedCancel context.CancelFunc
		ctx, timedCancel = context.WithTimeout(ctx, *duration)
		defer timedCancel()
	}
	m, err := collector.NewManager(cfg)
	if err != nil {
		return err
	}
	if err := m.Start(ctx, map[string]string{"command": "monitor"}); err != nil {
		return err
	}
	err = tui.Run(ctx, m, nil, !cfg.NoColor)
	stopCtx, stopCancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer stopCancel()
	stopErr := m.Stop(stopCtx)
	if stopErr != nil {
		return errors.Join(err, stopErr)
	}
	if dir := m.SessionDir(); dir != "" {
		if _, reportErr := report.Generate(dir); reportErr != nil {
			fmt.Fprintln(os.Stderr, "report warning:", reportErr)
		} else {
			fmt.Println("\nSession:", dir)
		}
	}
	return err
}

func runApps(args []string) error {
	cfg, err := loadRuntimeConfig(args)
	if err != nil {
		return err
	}
	fs := flag.NewFlagSet("apps", flag.ContinueOnError)
	bindings := commonFlags(fs, &cfg)
	duration := fs.Duration("duration", 8*time.Second, "sampling duration")
	jsonOutput := fs.Bool("json", false, "print JSON")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if err := bindings.apply(fs); err != nil {
		return err
	}
	if *duration < 2*time.Second || *duration > 10*time.Minute {
		return errors.New("duration must be between 2s and 10m")
	}
	rootCtx, rootCancel := signalContext()
	defer rootCancel()
	if err := ensureSudoContext(rootCtx, true); err != nil {
		return err
	}
	if err := applyConfiguredPriority(rootCtx, cfg.Runtime); err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(rootCtx, *duration)
	defer cancel()
	m, err := collector.NewManager(cfg)
	if err != nil {
		return err
	}
	if err := m.Start(ctx, map[string]string{"command": "apps"}); err != nil {
		return err
	}
	<-ctx.Done()
	stopCtx, stopCancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer stopCancel()
	if err := m.Stop(stopCtx); err != nil {
		return err
	}
	if err := rootCtx.Err(); err != nil {
		return err
	}
	sample := m.LastSample()
	if sample == nil {
		return errors.New("no sample collected")
	}
	if *jsonOutput {
		return json.NewEncoder(os.Stdout).Encode(sample.Attribution)
	}
	fmt.Printf("Model: %s, confidence: %s, total %.2f W, baseline %.2f W\n", sample.Attribution.Method, sample.Attribution.Confidence, sample.PrimaryLoadW, sample.Attribution.BaselineWatts)
	fmt.Printf("%-3s %-28s %10s %10s %10s %s\n", "#", "Application", "Total W", "Dynamic W", "Energy Wh", "Confidence")
	for i, app := range sample.Attribution.Apps {
		fmt.Printf("%-3d %-28.28s %10.2f %10.2f %10.4f %s\n", i+1, app.Name, app.EstimatedShareW, app.EstimatedDynamicW, app.EstimatedEnergyWh, app.Confidence)
	}
	return nil
}

// benchmarkDurationFlag keeps zero as a sentinel only for explicit zero values.
func benchmarkDurationFlag(fs *flag.FlagSet, name, usage string) *time.Duration {
	var duration time.Duration
	fs.Func(name, usage, func(raw string) error {
		value, err := time.ParseDuration(raw)
		if err != nil {
			return err
		}
		if value == 0 && strings.ContainsAny(raw, "123456789") {
			return errors.New("nonzero duration is below nanosecond precision")
		}
		duration = value
		return nil
	})
	return &duration
}

func runBenchmark(args []string) error {
	if len(args) == 0 {
		return errors.New("benchmark requires a preset name, custom, or list")
	}
	kind := args[0]
	if kind == "list" {
		for _, definition := range benchmark.Catalog() {
			fmt.Printf(
				"%-12s %-28s %6.1f min  %-13s %s\n",
				definition.ID,
				definition.Name,
				definition.TypicalDurationSeconds/60,
				powerRequirementLabel(definition.RequiredPowerSource),
				definition.Summary,
			)
		}
		return nil
	}

	cfg, err := loadRuntimeConfig(args[1:])
	if err != nil {
		return err
	}
	fs := flag.NewFlagSet("benchmark "+kind, flag.ContinueOnError)
	bindings := commonFlags(fs, &cfg)
	duration := benchmarkDurationFlag(fs, "duration", "preset duration override or custom workload duration")
	memoryMB := fs.Int("memory-mb", 0, "memory stress allocation in MiB (128–262144); zero uses native default")
	profile := fs.String("gpu-profile", "high", "GPU profile: normal, high, extreme")
	pack := fs.Bool("pack", true, "create compressed session archive after benchmark")

	customCPU := fs.Bool("cpu", false, "custom mode: include CPU stress")
	customGPU := fs.Bool("gpu", false, "custom mode: include GPU stress")
	customMemory := fs.Bool("memory", false, "custom mode: include memory stress")
	customBaseline := benchmarkDurationFlag(fs, "baseline", "custom mode: optional idle baseline duration")
	customCooldown := benchmarkDurationFlag(fs, "cooldown", "custom mode: optional cooldown duration")
	customPower := fs.String("power-source", "any", "custom mode: any, battery, or ac")
	customName := fs.String("name", "Custom workload", "custom mode display name")

	if err := fs.Parse(args[1:]); err != nil {
		return err
	}
	if err := bindings.apply(fs); err != nil {
		return err
	}
	if *duration < 0 || *duration > 24*time.Hour {
		return errors.New("duration must be between 0 and 24h")
	}
	if *memoryMB < 0 || *memoryMB > benchmark.MaxMemoryMB {
		return errors.New("memory-mb must be between 0 and 262144")
	}
	if *profile != "normal" && *profile != "high" && *profile != "extreme" {
		return errors.New("gpu-profile must be normal, high, or extreme")
	}
	if *customBaseline < 0 || *customBaseline > time.Hour {
		return errors.New("baseline must be between 0 and 1h")
	}
	if *customCooldown < 0 || *customCooldown > time.Hour {
		return errors.New("cooldown must be between 0 and 1h")
	}

	var plan benchmark.Plan
	if kind == "custom" {
		workloadDuration := *duration
		if workloadDuration == 0 {
			workloadDuration = 5 * time.Minute
		}
		plan, err = benchmark.CustomPlan(benchmark.CustomSpec{
			DisplayName:         *customName,
			RequiredPowerSource: *customPower,
			CPU:                 *customCPU,
			GPU:                 *customGPU,
			Memory:              *customMemory,
			GPUProfile:          *profile,
			MemoryMB:            *memoryMB,
			WorkloadDuration:    workloadDuration,
			BaselineDuration:    *customBaseline,
			CooldownDuration:    *customCooldown,
		})
	} else {
		plan, err = benchmark.PlanByID(kind, *duration)
	}
	if err != nil {
		return err
	}

	options := benchmarkCLIOptions(fs, cfg, projectRoot(), *memoryMB, *profile)
	if err := benchmark.ValidatePlan(plan, options); err != nil {
		return err
	}

	ctx, cancel := signalContext()
	defer cancel()
	if err := ensureSudoContext(ctx, true); err != nil {
		return err
	}
	if err := applyConfiguredPriority(ctx, cfg.Runtime); err != nil {
		return err
	}
	m, err := collector.NewManager(cfg)
	if err != nil {
		return err
	}
	monitorCtx, stopMonitor, err := startBenchmarkMonitor(ctx, func(parent context.Context) error {
		return m.Start(parent, map[string]string{"command": "benchmark", "plan": kind})
	})
	if err != nil {
		return err
	}
	defer stopMonitor()
	controller := benchmark.New(m)

	tuiDone := make(chan error, 1)
	go func() { tuiDone <- tui.Run(monitorCtx, m, controller, !cfg.NoColor) }()
	runErr := controller.Run(ctx, plan, options)
	stopMonitor()
	cancel()

	stopCtx, stopCancel := context.WithTimeout(context.Background(), 15*time.Second)
	stopErr := m.Stop(stopCtx)
	stopCancel()
	var tuiErr error
	select {
	case tuiErr = <-tuiDone:
	case <-time.After(2 * time.Second):
		tuiErr = errors.New("terminal UI did not stop within 2 seconds")
	}
	if stopErr != nil || tuiErr != nil {
		return errors.Join(runErr, stopErr, tuiErr)
	}

	dir := m.SessionDir()
	if dir != "" {
		if _, err := report.Generate(dir); err != nil {
			fmt.Fprintln(os.Stderr, "report warning:", err)
		}
		if *pack {
			out := filepath.Join(cfg.DataDir, "exports", archive.DefaultName("macpowerlab_"+kind))
			if err := archive.Create(dir, out); err != nil {
				fmt.Fprintln(os.Stderr, "archive warning:", err)
			} else {
				fmt.Println("Archive:", out)
			}
		}
	}
	return runErr
}

// Forward signals during startup. Once Start succeeds, the CLI owns
// monitor cancellation until Run has attempted its terminal write.
func startBenchmarkMonitor(root context.Context, start func(context.Context) error) (context.Context, context.CancelFunc, error) {
	if err := root.Err(); err != nil {
		return nil, nil, err
	}
	monitor, cancel := context.WithCancel(context.WithoutCancel(root))
	stop := context.AfterFunc(root, cancel)
	err := start(monitor)
	stop()
	if err != nil {
		cancel()
		return nil, nil, err
	}
	return monitor, cancel, nil
}

func powerRequirementLabel(source string) string {
	if source == "" {
		return "Any power"
	}
	return source
}

func benchmarkCLIOptions(
	fs *flag.FlagSet,
	cfg config.Config,
	root string,
	memoryMB int,
	profile string,
) benchmark.Options {
	options := benchmark.Options{
		NativeDir:   filepath.Join(root, "native"),
		BinDir:      filepath.Join(root, "bin", "native"),
		MemoryMB:    memoryMB,
		GPUProfile:  profile,
		ProcessNice: cfg.Runtime.ProcessNice,
	}
	fs.Visit(func(value *flag.Flag) {
		switch value.Name {
		case "native-dir":
			options.NativeDir = cfg.NativeDir
		case "native-bin-dir":
			options.BinDir = cfg.NativeBinDir
		}
	})
	return options
}

func runBuildNative(args []string) error {
	fs := flag.NewFlagSet("build-native", flag.ContinueOnError)
	root := projectRoot()
	native := fs.String("native-dir", filepath.Join(root, "native"), "native source directory")
	bin := fs.String("bin-dir", filepath.Join(root, "bin", "native"), "native binary directory")
	if err := fs.Parse(args); err != nil {
		return err
	}
	ctx, cancel := signalContext()
	defer cancel()
	return benchmark.BuildNative(ctx, *native, *bin)
}

func runReport(args []string) error {
	cfg := config.Default()
	fs := flag.NewFlagSet("report", flag.ContinueOnError)
	bindings := commonFlags(fs, &cfg)
	if err := fs.Parse(args); err != nil {
		return err
	}
	if err := bindings.apply(fs); err != nil {
		return err
	}
	dir := ""
	if fs.NArg() > 0 {
		dir = fs.Arg(0)
	} else {
		var err error
		dir, err = store.LatestSessionDir(cfg.DataDir)
		if err != nil {
			return err
		}
	}
	artifact, err := report.Generate(dir)
	if err != nil {
		return err
	}
	summary := artifact.Summary
	fmt.Printf(
		"Report: %s\nData through: %s\nPeak load: %.2f W; discharged: %.2f Wh; top apps: %d\n",
		artifact.HTMLPath,
		artifact.DataThrough.Format(time.RFC3339),
		summary.PeakPrimaryLoadW,
		summary.EnergyDischargedWh,
		len(summary.TopApps),
	)
	return nil
}

func runCompare(args []string) error {
	cfg := config.Default()
	fs := flag.NewFlagSet("compare", flag.ContinueOnError)
	bindings := commonFlags(fs, &cfg)
	if err := fs.Parse(args); err != nil {
		return err
	}
	if err := bindings.apply(fs); err != nil {
		return err
	}
	out, err := report.CompareLatest(cfg.DataDir)
	if err != nil {
		return err
	}
	fmt.Println("Comparison:", out)
	return nil
}

func runSensors(args []string) error {
	if len(args) == 0 || args[0] != "scan" {
		return errors.New("usage: macpowerlab sensors scan")
	}
	rootCtx, rootCancel := signalContext()
	defer rootCancel()
	if err := ensureSudoContext(rootCtx, true); err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(rootCtx, 20*time.Second)
	defer cancel()
	sample, err := collector.CollectOnce(ctx)
	if err != nil {
		return err
	}
	return json.NewEncoder(os.Stdout).Encode(sample)
}

func runLogs(args []string) error {
	if len(args) == 0 || args[0] != "pack" {
		return errors.New("usage: macpowerlab logs pack [session-dir]")
	}
	cfg := config.Default()
	fs := flag.NewFlagSet("logs pack", flag.ContinueOnError)
	bindings := commonFlags(fs, &cfg)
	output := fs.String("output", "", "archive output path")
	if err := fs.Parse(args[1:]); err != nil {
		return err
	}
	if err := bindings.apply(fs); err != nil {
		return err
	}
	dir := ""
	if fs.NArg() > 0 {
		dir = fs.Arg(0)
	} else {
		var err error
		dir, err = store.LatestSessionDir(cfg.DataDir)
		if err != nil {
			return err
		}
	}
	if *output == "" {
		*output = filepath.Join(cfg.DataDir, "exports", archive.DefaultName("macpowerlab_logs"))
	}
	if err := archive.Create(dir, *output); err != nil {
		return err
	}
	fmt.Println(*output)
	return nil
}

func runSupport(args []string) error {
	if len(args) == 0 || args[0] != "pack" {
		return errors.New("usage: macpowerlab support pack [--output FILE]")
	}
	cfg := config.Default()
	fs := flag.NewFlagSet("support pack", flag.ContinueOnError)
	bindings := commonFlags(fs, &cfg)
	output := fs.String("output", "", "sanitized support archive output path")
	if err := fs.Parse(args[1:]); err != nil {
		return err
	}
	if err := bindings.apply(fs); err != nil {
		return err
	}
	if *output == "" {
		home, err := os.UserHomeDir()
		if err != nil {
			return err
		}
		*output = filepath.Join(
			home,
			"Downloads",
			archive.DefaultName("MacPowerLab_Support"),
		)
	}
	if err := archive.Create(cfg.DataDir, *output); err != nil {
		return err
	}
	fmt.Println(*output)
	return nil
}

type parityCommandOptions struct {
	cfg        config.Config
	iterations int
	output     string
	legacyDir  string
}

func parseParityCommandOptions(args []string) (parityCommandOptions, error) {
	cfg := config.Default()
	fs := flag.NewFlagSet("parity", flag.ContinueOnError)
	bindings := commonFlags(fs, &cfg)
	iterations := fs.Int("iterations", 3, "number of live comparisons")
	output := fs.String("output", "", "report path; defaults under the selected data directory")
	legacyDir := fs.String("legacy-dir", filepath.Join(projectRoot(), "legacy"), "legacy implementation directory")
	if err := fs.Parse(args); err != nil {
		return parityCommandOptions{}, err
	}
	if err := bindings.apply(fs); err != nil {
		return parityCommandOptions{}, err
	}
	if *iterations < 1 || *iterations > 100 {
		return parityCommandOptions{}, errors.New("iterations must be between 1 and 100")
	}
	resolvedOutput := *output
	if resolvedOutput == "" {
		resolvedOutput = filepath.Join(cfg.DataDir, "parity_report.json")
	}
	return parityCommandOptions{
		cfg:        cfg,
		iterations: *iterations,
		output:     resolvedOutput,
		legacyDir:  *legacyDir,
	}, nil
}

func runParity(args []string) error {
	options, err := parseParityCommandOptions(args)
	if err != nil {
		return err
	}
	ctx, cancel := signalContext()
	defer cancel()
	if err := ensureSudoContext(ctx, true); err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(options.output), 0o700); err != nil {
		return err
	}
	reportValue, err := parity.Run(
		ctx,
		options.legacyDir,
		options.output,
		options.iterations,
	)
	if err != nil {
		return err
	}
	fmt.Printf("Parity passed: %t; report: %s\n", reportValue.Passed, options.output)
	if !reportValue.Passed {
		return errors.New("parity differences exceeded tolerances")
	}
	return nil
}

func runParse(args []string) error {
	if len(args) < 2 {
		return errors.New("usage: macpowerlab parse plist|powermetrics|legacy-csv FILE")
	}
	kind, path := args[0], args[1]
	encoder := json.NewEncoder(os.Stdout)
	encoder.SetIndent("", "  ")
	switch kind {
	case "plist":
		data, err := readBoundedParseInput(path)
		if err != nil {
			return err
		}
		v, err := plistx.Parse(data)
		if err != nil {
			return err
		}
		return encoder.Encode(v)
	case "powermetrics":
		data, err := readBoundedParseInput(path)
		if err != nil {
			return err
		}
		values, err := plistx.ParseNUL(data)
		if err != nil {
			return err
		}
		var out []collector.PowermetricsSnapshot
		for _, v := range values {
			m, ok := v.(map[string]any)
			if ok {
				out = append(out, collector.ParsePowermetrics(m))
			}
		}
		return encoder.Encode(out)
	case "legacy-csv":
		v, err := legacy.ReadLatestCSVRow(path)
		if err != nil {
			return err
		}
		return encoder.Encode(v)
	default:
		return fmt.Errorf("unsupported parse type %q", kind)
	}
}

func readBoundedParseInput(path string) ([]byte, error) {
	file, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer file.Close()
	data, err := io.ReadAll(io.LimitReader(file, maxParseInputBytes+1))
	if err != nil {
		return nil, fmt.Errorf("read parse input: %w", err)
	}
	if int64(len(data)) > maxParseInputBytes {
		return nil, fmt.Errorf("parse input exceeds %d-byte input limit", maxParseInputBytes)
	}
	return data, nil
}

func runServe(args []string) error {
	callerDir, err := os.Getwd()
	if err != nil {
		return fmt.Errorf("get serve working directory: %w", err)
	}
	cfg, err := loadRuntimeConfig(args)
	if err != nil {
		return err
	}
	fs := flag.NewFlagSet("serve", flag.ContinueOnError)
	bindings := commonFlags(fs, &cfg)
	addr := fs.String("addr", "127.0.0.1:0", "loopback listen address")
	tokenFile := fs.String("token-file", "", "private API token file")
	autoMonitor := fs.Bool("auto-monitor", false, "start monitoring when server starts")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if err := bindings.apply(fs); err != nil {
		return err
	}
	if err := resolveServePaths(callerDir, projectRoot(), &cfg, tokenFile); err != nil {
		return err
	}
	if err := cfg.Prepare(); err != nil {
		return err
	}
	ctx, cancel := signalContext()
	defer cancel()
	return server.Serve(ctx, *addr, *tokenFile, server.NewEngine(cfg), *autoMonitor)
}

func resolveServePaths(callerDir, resourceRoot string, cfg *config.Config, tokenFile *string) error {
	if cfg == nil || tokenFile == nil {
		return errors.New("serve paths are not initialized")
	}
	callerDir, err := filepath.Abs(callerDir)
	if err != nil {
		return fmt.Errorf("resolve serve working directory: %w", err)
	}
	if resourceRoot == "." {
		resourceRoot = callerDir
	} else if !filepath.IsAbs(resourceRoot) {
		resourceRoot = filepath.Join(callerDir, resourceRoot)
	}
	resourceRoot = filepath.Clean(resourceRoot)

	cfg.DataDir = resolvePathFrom(callerDir, cfg.DataDir)
	if *tokenFile != "" {
		*tokenFile = resolvePathFrom(callerDir, *tokenFile)
	}
	cfg.LegacyDir = resolvePathFrom(resourceRoot, cfg.LegacyDir)
	cfg.NativeDir = resolvePathFrom(resourceRoot, cfg.NativeDir)
	cfg.NativeBinDir = resolvePathFrom(resourceRoot, cfg.NativeBinDir)
	return nil
}

func resolvePathFrom(base, value string) string {
	if filepath.IsAbs(value) {
		return filepath.Clean(value)
	}
	return filepath.Clean(filepath.Join(base, value))
}

func runLegacy(args []string) error {
	if len(args) == 0 {
		return errors.New("legacy requires a script name")
	}
	root := projectRoot()
	ctx, cancel := signalContext()
	defer cancel()
	return legacy.RunScript(ctx, filepath.Join(root, "legacy"), args[0], args[1:]...)
}

func ensureSudoContext(parent context.Context, interactive bool) error {
	if parent == nil {
		return errors.New("sudo parent context must not be nil")
	}
	if runtime.GOOS != "darwin" {
		return nil
	}
	ctx, cancel := context.WithTimeout(parent, 2*time.Minute)
	defer cancel()
	return execx.EnsureSudo(ctx, interactive)
}

func signalContext() (context.Context, context.CancelFunc) {
	ctx, cancel := context.WithCancel(context.Background())
	ch := make(chan os.Signal, 2)
	signal.Notify(ch, os.Interrupt, syscall.SIGTERM)
	go func() {
		select {
		case <-ch:
			cancel()
		case <-ctx.Done():
		}
		signal.Stop(ch)
	}()
	return ctx, cancel
}

func projectRoot() string {
	if hasProjectFiles(".") {
		root, _ := filepath.Abs(".")
		return root
	}
	exe, _ := os.Executable()
	candidates := []string{
		filepath.Dir(exe),
		filepath.Dir(filepath.Dir(exe)),
		filepath.Join(filepath.Dir(exe), "..", "Resources"),
	}
	for _, candidate := range candidates {
		candidate = filepath.Clean(candidate)
		if hasProjectFiles(candidate) {
			return candidate
		}
	}
	return "."
}

func hasProjectFiles(dir string) bool {
	for _, name := range []string{"native", "legacy", "contracts"} {
		if info, err := os.Stat(filepath.Join(dir, name)); err != nil || !info.IsDir() {
			return false
		}
	}
	return true
}

func usage() {
	fmt.Print(`MacPowerLab v` + version.Version + `

Usage:
  macpowerlab monitor [flags]
  macpowerlab apps [--duration 8s] [--json]
  macpowerlab benchmark list
  macpowerlab benchmark quick|idle|cpu|gpu|memory|mixed|app-audit|battery|ac|thermal|extreme [flags]
  macpowerlab benchmark custom --cpu|--gpu|--memory [flags]
  macpowerlab build-native
  macpowerlab report [session-dir]
  macpowerlab compare
  macpowerlab sensors scan
  macpowerlab logs pack [session-dir]
  macpowerlab support pack [--output FILE]
  macpowerlab parity [--iterations 3]
  macpowerlab parse plist|powermetrics|legacy-csv FILE
  macpowerlab serve [--auto-monitor]
  macpowerlab legacy SCRIPT [args...]
  macpowerlab version

Examples:
  macpowerlab monitor
  macpowerlab monitor --safe
  macpowerlab benchmark list
  macpowerlab benchmark battery
  macpowerlab benchmark extreme --duration 30m
  macpowerlab benchmark custom --cpu --gpu --duration 10m --power-source battery
  macpowerlab apps --duration 10s
`)
}

// parsePositiveInt is retained for compatibility wrapper validation.
func parsePositiveInt(s string) (int, error) {
	v, err := strconv.Atoi(strings.TrimSpace(s))
	if err != nil || v <= 0 {
		return 0, fmt.Errorf("expected positive integer, got %q", s)
	}
	return v, nil
}
