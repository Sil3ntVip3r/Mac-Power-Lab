package main

import (
	"context"
	"flag"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Sil3ntVip3r/Mac-Power-Lab/internal/config"
	"github.com/Sil3ntVip3r/Mac-Power-Lab/internal/model"
)

func TestPositiveInt(t *testing.T) {
	if v, err := parsePositiveInt("12"); err != nil || v != 12 {
		t.Fatal(v, err)
	}
	if _, err := parsePositiveInt("0"); err == nil {
		t.Fatal("expected validation error")
	}
}

func TestRuntimeFlagsApplyProfileAndIndependentOverrides(t *testing.T) {
	cfg := config.Default()
	fs := flag.NewFlagSet("test", flag.ContinueOnError)
	bindings := commonFlags(fs, &cfg)
	if err := fs.Parse([]string{
		"--profile=balanced",
		"--ui-refresh=750ms",
		"--battery-interval=3s",
		"--process-nice=2",
	}); err != nil {
		t.Fatal(err)
	}
	if err := bindings.apply(fs); err != nil {
		t.Fatal(err)
	}
	if cfg.Runtime.Profile != config.ProfileCustom {
		t.Fatalf("profile=%q want=%q", cfg.Runtime.Profile, config.ProfileCustom)
	}
	if cfg.Runtime.UIRefreshMS != 750 || cfg.Runtime.BatteryCollectionMS != 3000 {
		t.Fatalf("independent intervals were not applied: %+v", cfg.Runtime)
	}
	if cfg.Runtime.PowermetricsMS != 3000 || cfg.Runtime.LogIntervalMS != 5000 {
		t.Fatalf("unmodified balanced values were not retained: %+v", cfg.Runtime)
	}
	if cfg.Runtime.ProcessNice != 2 {
		t.Fatalf("process nice=%d want=2", cfg.Runtime.ProcessNice)
	}
}

func TestLegacyIntervalOverridesUIAndBattery(t *testing.T) {
	cfg := config.Default()
	fs := flag.NewFlagSet("test", flag.ContinueOnError)
	bindings := commonFlags(fs, &cfg)
	if err := fs.Parse([]string{"--interval=2500ms"}); err != nil {
		t.Fatal(err)
	}
	if err := bindings.apply(fs); err != nil {
		t.Fatal(err)
	}
	if cfg.Runtime.UIRefreshMS != 2500 || cfg.Runtime.BatteryCollectionMS != 2500 {
		t.Fatalf("legacy interval did not preserve coupled behavior: %+v", cfg.Runtime)
	}
	if cfg.Runtime.Profile != config.ProfileCustom {
		t.Fatalf("profile=%q want custom", cfg.Runtime.Profile)
	}
}

func TestCustomProfilePreservesLoadedValues(t *testing.T) {
	cfg := config.Default()
	loaded, err := config.SettingsForProfile(config.ProfileLowOverhead)
	if err != nil {
		t.Fatal(err)
	}
	cfg.Runtime = loaded
	fs := flag.NewFlagSet("test", flag.ContinueOnError)
	bindings := commonFlags(fs, &cfg)
	if err := fs.Parse([]string{"--profile=custom", "--ui-refresh=1500ms"}); err != nil {
		t.Fatal(err)
	}
	if err := bindings.apply(fs); err != nil {
		t.Fatal(err)
	}
	if cfg.Runtime.Profile != config.ProfileCustom || cfg.Runtime.UIRefreshMS != 1500 {
		t.Fatalf("custom profile was not applied: %+v", cfg.Runtime)
	}
	if cfg.Runtime.BatteryCollectionMS != loaded.BatteryCollectionMS ||
		cfg.Runtime.LogIntervalMS != loaded.LogIntervalMS ||
		cfg.Runtime.ProcessNice != loaded.ProcessNice {
		t.Fatalf("custom profile discarded loaded values: got=%+v loaded=%+v", cfg.Runtime, loaded)
	}
}

func TestLiveOnlyProfileAndLoggingOverride(t *testing.T) {
	t.Run("preset", func(t *testing.T) {
		cfg := config.Default()
		fs := flag.NewFlagSet("test", flag.ContinueOnError)
		bindings := commonFlags(fs, &cfg)
		if err := fs.Parse([]string{"--profile=live-only"}); err != nil {
			t.Fatal(err)
		}
		if err := bindings.apply(fs); err != nil {
			t.Fatal(err)
		}
		if cfg.Runtime.Profile != config.ProfileLiveOnly || cfg.Runtime.LoggingEnabled || cfg.Runtime.LogIntervalMS != 0 {
			t.Fatalf("unexpected live-only settings: %+v", cfg.Runtime)
		}
	})

	t.Run("enable logging", func(t *testing.T) {
		cfg := config.Default()
		fs := flag.NewFlagSet("test", flag.ContinueOnError)
		bindings := commonFlags(fs, &cfg)
		if err := fs.Parse([]string{"--profile=live-only", "--logging=true"}); err != nil {
			t.Fatal(err)
		}
		if err := bindings.apply(fs); err != nil {
			t.Fatal(err)
		}
		if cfg.Runtime.Profile != config.ProfileCustom || !cfg.Runtime.LoggingEnabled || cfg.Runtime.LogIntervalMS != 1000 {
			t.Fatalf("unexpected logging override: %+v", cfg.Runtime)
		}
	})
}

func TestRuntimeFlagsRejectInvalidValues(t *testing.T) {
	for _, args := range [][]string{
		{"--profile=unknown"},
		{"--ui-refresh=499ms"},
		{"--powermetrics-interval=1000us"},
		{"--logging=false", "--log-interval=1s"},
		{"--process-nice=11"},
	} {
		cfg := config.Default()
		fs := flag.NewFlagSet("test", flag.ContinueOnError)
		bindings := commonFlags(fs, &cfg)
		if err := fs.Parse(args); err != nil {
			t.Fatalf("parse %v: %v", args, err)
		}
		if err := bindings.apply(fs); err == nil {
			t.Fatalf("expected %v to fail validation", args)
		}
	}
}

func TestLoadRuntimeConfigUsesSelectedDataDirectory(t *testing.T) {
	dataDir := t.TempDir()
	want, err := config.SettingsForProfile(config.ProfileLowOverhead)
	if err != nil {
		t.Fatal(err)
	}
	if err := config.SaveRuntimeSettings(dataDir, want); err != nil {
		t.Fatal(err)
	}
	cfg, err := loadRuntimeConfig([]string{"--data-dir", dataDir})
	if err != nil {
		t.Fatal(err)
	}
	if cfg.DataDir != dataDir || !config.RuntimeSettingsEqual(cfg.Runtime, want) {
		t.Fatalf("loaded config=%+v want dataDir=%q settings=%+v", cfg, dataDir, want)
	}
}

func TestBenchmarkCLIOptionsHonorExplicitNativePaths(t *testing.T) {
	root := filepath.Join(string(filepath.Separator), "project", "root")
	tests := []struct {
		name       string
		args       []string
		wantNative string
		wantBin    string
	}{
		{
			name:       "project defaults",
			wantNative: filepath.Join(root, "native"),
			wantBin:    filepath.Join(root, "bin", "native"),
		},
		{
			name:       "both explicit",
			args:       []string{"--native-dir", "custom/source", "--native-bin-dir", "custom/bin"},
			wantNative: "custom/source",
			wantBin:    "custom/bin",
		},
		{
			name:       "source only",
			args:       []string{"--native-dir=custom/source"},
			wantNative: "custom/source",
			wantBin:    filepath.Join(root, "bin", "native"),
		},
		{
			name:       "binary only",
			args:       []string{"--native-bin-dir=custom/bin"},
			wantNative: filepath.Join(root, "native"),
			wantBin:    "custom/bin",
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			cfg := config.Default()
			fs := flag.NewFlagSet("benchmark", flag.ContinueOnError)
			bindings := commonFlags(fs, &cfg)
			if err := fs.Parse(test.args); err != nil {
				t.Fatal(err)
			}
			if err := bindings.apply(fs); err != nil {
				t.Fatal(err)
			}
			options := benchmarkCLIOptions(fs, cfg, root, 4096, "extreme")
			if options.NativeDir != test.wantNative || options.BinDir != test.wantBin {
				t.Fatalf("options paths=(%q, %q) want=(%q, %q)", options.NativeDir, options.BinDir, test.wantNative, test.wantBin)
			}
			if options.MemoryMB != 4096 || options.GPUProfile != "extreme" || options.ProcessNice != cfg.Runtime.ProcessNice {
				t.Fatalf("options=%+v", options)
			}
		})
	}
}

func TestExternalWorkContextHelpersRejectNilParent(t *testing.T) {
	if err := ensureSudoContext(nil, true); err == nil {
		t.Fatal("expected sudo nil-parent error")
	}
	if err := applyConfiguredPriority(nil, model.RuntimeSettings{}); err == nil {
		t.Fatal("expected priority nil-parent error")
	}
}

func TestSignalContextSupportsExplicitCancellation(t *testing.T) {
	ctx, cancel := signalContext()
	cancel()
	select {
	case <-ctx.Done():
		if err := ctx.Err(); err != context.Canceled {
			t.Fatalf("signal context error=%v want canceled", err)
		}
	default:
		t.Fatal("signal context was not canceled")
	}
}

func TestResolveServePathsPreservesCallerPathsAndRootsResources(t *testing.T) {
	callerDir := filepath.Join(t.TempDir(), "caller")
	resourceRoot := filepath.Join(t.TempDir(), "resources")
	cfg := config.Default()
	cfg.DataDir = filepath.Join("state", "data")
	cfg.LegacyDir = "legacy"
	cfg.NativeDir = "native"
	cfg.NativeBinDir = filepath.Join("bin", "native")
	tokenFile := filepath.Join("state", "auth", "api.token")

	if err := resolveServePaths(callerDir, resourceRoot, &cfg, &tokenFile); err != nil {
		t.Fatal(err)
	}
	if cfg.DataDir != filepath.Join(callerDir, "state", "data") {
		t.Fatalf("data directory=%q", cfg.DataDir)
	}
	if tokenFile != filepath.Join(callerDir, "state", "auth", "api.token") {
		t.Fatalf("token file=%q", tokenFile)
	}
	if cfg.LegacyDir != filepath.Join(resourceRoot, "legacy") {
		t.Fatalf("legacy directory=%q", cfg.LegacyDir)
	}
	if cfg.NativeDir != filepath.Join(resourceRoot, "native") {
		t.Fatalf("native directory=%q", cfg.NativeDir)
	}
	if cfg.NativeBinDir != filepath.Join(resourceRoot, "bin", "native") {
		t.Fatalf("native bin directory=%q", cfg.NativeBinDir)
	}
}

func TestRunServeDoesNotChangeGlobalWorkingDirectory(t *testing.T) {
	data, err := os.ReadFile("main.go")
	if err != nil {
		t.Fatal(err)
	}
	text := string(data)
	start := strings.Index(text, "func runServe(")
	end := strings.Index(text, "func runLegacy(")
	if start < 0 || end <= start {
		t.Fatal("could not locate runServe source")
	}
	if strings.Contains(text[start:end], "os.Chdir(") {
		t.Fatal("runServe must not mutate the process working directory")
	}
}

func TestSupportPackCreatesSanitizedArchive(t *testing.T) {
	dataDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dataDir, "api.token"), []byte("secret"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dataDir, "runtime-settings.json"), []byte("{}"), 0o600); err != nil {
		t.Fatal(err)
	}
	output := filepath.Join(t.TempDir(), "support.tar.gz")
	if err := runSupport([]string{
		"pack",
		"--data-dir", dataDir,
		"--output", output,
	}); err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(output)
	if err != nil {
		t.Fatal(err)
	}
	if info.Size() == 0 {
		t.Fatal("support archive is empty")
	}
}

func TestParseParityCommandOptionsPlacesImplicitOutputUnderDataDir(t *testing.T) {
	dataDir := filepath.Join(t.TempDir(), "private-data")
	options, err := parseParityCommandOptions([]string{
		"--data-dir", dataDir,
		"--iterations", "4",
	})
	if err != nil {
		t.Fatal(err)
	}
	if options.cfg.DataDir != dataDir {
		t.Fatalf("data dir=%q want=%q", options.cfg.DataDir, dataDir)
	}
	wantOutput := filepath.Join(dataDir, "parity_report.json")
	if options.output != wantOutput {
		t.Fatalf("output=%q want=%q", options.output, wantOutput)
	}
	if options.iterations != 4 {
		t.Fatalf("iterations=%d want=4", options.iterations)
	}
}

func TestParseParityCommandOptionsPreservesExplicitOutput(t *testing.T) {
	dataDir := filepath.Join(t.TempDir(), "private-data")
	explicit := filepath.Join(t.TempDir(), "explicit.json")
	options, err := parseParityCommandOptions([]string{
		"--output", explicit,
		"--data-dir", dataDir,
	})
	if err != nil {
		t.Fatal(err)
	}
	if options.output != explicit {
		t.Fatalf("output=%q want=%q", options.output, explicit)
	}
}

func TestParseParityCommandOptionsRejectsIterationBounds(t *testing.T) {
	for _, value := range []string{"0", "101"} {
		if _, err := parseParityCommandOptions([]string{"--iterations", value}); err == nil {
			t.Fatalf("iterations=%s unexpectedly accepted", value)
		}
	}
}

func TestRunParseRejectsOversizedInputsBeforeParsing(t *testing.T) {
	path := filepath.Join(t.TempDir(), "oversized-input")
	if err := os.WriteFile(path, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Truncate(path, maxParseInputBytes+1); err != nil {
		t.Fatal(err)
	}
	for _, kind := range []string{"plist", "powermetrics", "legacy-csv"} {
		t.Run(kind, func(t *testing.T) {
			err := runParse([]string{kind, path})
			if err == nil || !strings.Contains(err.Error(), "input limit") {
				t.Fatalf("error=%v want bounded-input rejection", err)
			}
		})
	}
}

func TestLifecycleCLISignal(t *testing.T) {
	root, signal := context.WithCancel(context.Background())
	defer signal()
	monitor, stop, err := startBenchmarkMonitor(root, func(context.Context) error { return nil })
	if err != nil {
		t.Fatal(err)
	}
	defer stop()
	signal()
	if monitor.Err() != nil {
		t.Fatal("signal closed monitor before terminal write")
	}
	stop()
	if monitor.Err() == nil {
		t.Fatal("monitor escaped CLI owner")
	}
}

func TestLifecycleCLISignalDuringStart(t *testing.T) {
	root, signal := context.WithCancel(context.Background())
	defer signal()
	_, _, err := startBenchmarkMonitor(root, func(ctx context.Context) error {
		signal()
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(time.Second):
			t.Fatal("startup ignored signal")
			return nil
		}
	})
	if err != context.Canceled {
		t.Fatalf("startup: %v", err)
	}
}

func TestAdmissionDurationFlag(t *testing.T) {
	for _, tc := range []struct {
		raw     string
		want    time.Duration
		invalid bool
	}{
		{"0", 0, false}, {"0.0s", 0, false}, {"1.5s", 1500 * time.Millisecond, false}, {"0.1ns", 0, true}, {"-0.1ns", 0, true}, {"999999999999h", 0, true},
	} {
		fs := flag.NewFlagSet("test", flag.ContinueOnError)
		d := benchmarkDurationFlag(fs, "duration", "test")
		err := fs.Set("duration", tc.raw)
		if (err != nil) != tc.invalid || *d != tc.want {
			t.Errorf("%q: %v %v", tc.raw, *d, err)
		}
	}
}
