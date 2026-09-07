package collector

import (
	"bufio"
	"context"
	"errors"
	"io"
	"math"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/Sil3ntVip3r/Mac-Power-Lab/internal/execx"
	plistx "github.com/Sil3ntVip3r/Mac-Power-Lab/internal/plist"
)

func fixture(t testing.TB, name string) []byte {
	_, file, _, _ := runtime.Caller(0)
	path := filepath.Join(filepath.Dir(file), "..", "..", "testdata", "golden", name)
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func TestParsePowermetrics(t *testing.T) {
	value, err := plistx.Parse(fixture(t, "powermetrics.plist"))
	if err != nil {
		t.Fatal(err)
	}
	s := ParsePowermetrics(value.(map[string]any))
	if s.Components.CPUWatts != 18.5 ||
		s.Components.GPUWatts != 12.25 ||
		s.Components.PackageWatts != 36 {
		t.Fatalf("components=%+v", s.Components)
	}
	if len(s.Components.Clusters) != 2 {
		t.Fatalf("clusters=%d", len(s.Components.Clusters))
	}
	if len(s.Processes) != 2 || s.Processes[0].CoalitionID == 0 {
		t.Fatalf("processes=%+v", s.Processes)
	}
	if s.Thermal.MacOSPressure != "Nominal" {
		t.Fatalf("thermal=%q", s.Thermal.MacOSPressure)
	}
	if s.Status != "ok" {
		t.Fatalf("status=%q want=ok", s.Status)
	}
}

func TestReadNULFrameBoundsAndResynchronizes(t *testing.T) {
	reader := bufio.NewReader(strings.NewReader("12345\x00ok\x00"))
	if _, err := readNULFrame(reader, 4); err == nil {
		t.Fatal("expected oversized frame error")
	}
	frame, err := readNULFrame(reader, 4)
	if err != nil {
		t.Fatal(err)
	}
	if string(frame) != "ok" {
		t.Fatalf("frame=%q", frame)
	}
}

func TestPowermetricsStreamTerminationStopsAndReapsProcess(t *testing.T) {
	const helperEnvironment = "MACPOWERLAB_POWERMETRICS_CLOSED_STDOUT_HELPER"
	if os.Getenv(helperEnvironment) == "1" {
		_ = os.Stdout.Close()
		for {
			time.Sleep(time.Hour)
		}
	}

	t.Setenv(helperEnvironment, "1")
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	cmd, stdout, stderr, err := execx.Start(
		ctx,
		os.Args[0],
		"-test.run=^TestPowermetricsStreamTerminationStopsAndReapsProcess$",
	)
	if err != nil {
		t.Fatal(err)
	}
	stderrDone := make(chan error, 1)
	go func() {
		_, copyErr := io.Copy(io.Discard, stderr)
		stderrDone <- copyErr
	}()
	_, readErr := readNULFrame(bufio.NewReader(stdout), 1024)
	if !errors.Is(readErr, io.EOF) {
		t.Fatalf("read error=%v want EOF", readErr)
	}

	started := time.Now()
	if err := finishPowermetricsProcess(ctx, cmd, true); err != nil {
		t.Fatal(err)
	}
	if elapsed := time.Since(started); elapsed >= 2*time.Second {
		t.Fatalf("stream termination took %s to reap process", elapsed)
	}
	if err := <-stderrDone; err != nil && !errors.Is(err, os.ErrClosed) {
		t.Fatal(err)
	}
	if cmd.ProcessState == nil {
		t.Fatal("powermetrics helper was not waited and reaped")
	}
}

func TestPowermetricsCancellationKillsGroupHoldingStdout(t *testing.T) {
	const leaderEnvironment = "MACPOWERLAB_POWERMETRICS_GROUP_LEADER_HELPER"
	const childEnvironment = "MACPOWERLAB_POWERMETRICS_GROUP_CHILD_HELPER"
	const childPIDEnvironment = "MACPOWERLAB_POWERMETRICS_GROUP_CHILD_PID_FILE"

	if os.Getenv(childEnvironment) == "1" {
		signal.Ignore(syscall.SIGTERM)
		_ = os.WriteFile(
			os.Getenv(childPIDEnvironment),
			[]byte(strconv.Itoa(os.Getpid())),
			0o600,
		)
		for {
			time.Sleep(time.Hour)
		}
	}
	if os.Getenv(leaderEnvironment) == "1" {
		signal.Ignore(syscall.SIGTERM)
		child := exec.Command(
			os.Args[0],
			"-test.run=^TestPowermetricsCancellationKillsGroupHoldingStdout$",
		)
		child.Env = append(os.Environ(), childEnvironment+"=1")
		child.Stdout = os.Stdout
		child.Stderr = os.Stderr
		if err := child.Start(); err != nil {
			os.Exit(91)
		}
		if _, err := waitForPowermetricsPIDFile(
			os.Getenv(childPIDEnvironment),
			3*time.Second,
		); err != nil {
			os.Exit(92)
		}
		for {
			time.Sleep(time.Hour)
		}
	}

	pidPath := filepath.Join(t.TempDir(), "descendant.pid")
	t.Setenv(leaderEnvironment, "1")
	t.Setenv(childPIDEnvironment, pidPath)
	ctx, cancel := context.WithCancel(context.Background())
	cmd, stdout, stderr, err := execx.Start(
		ctx,
		os.Args[0],
		"-test.run=^TestPowermetricsCancellationKillsGroupHoldingStdout$",
	)
	if err != nil {
		cancel()
		t.Fatal(err)
	}
	childPID, err := waitForPowermetricsPIDFile(pidPath, 3*time.Second)
	if err != nil {
		cancel()
		_ = execx.StopGroup(cmd, 100*time.Millisecond)
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
		_ = syscall.Kill(childPID, syscall.SIGKILL)
	})

	stopTermination, terminationDone := watchPowermetricsCancellation(
		ctx,
		cmd,
		100*time.Millisecond,
	)
	readDone := make(chan error, 1)
	go func() {
		_, readErr := readNULFrame(bufio.NewReader(stdout), 1024)
		readDone <- readErr
	}()
	cancel()
	select {
	case <-readDone:
	case <-time.After(2 * time.Second):
		t.Fatal("powermetrics stdout remained blocked after cancellation")
	}
	if err := finishPowermetricsProcess(ctx, cmd, true); err != nil {
		t.Fatal(err)
	}
	if ctx.Err() == nil {
		stopTermination()
	}
	select {
	case <-terminationDone:
	case <-time.After(2 * time.Second):
		t.Fatal("powermetrics group termination did not finish")
	}
	_ = stderr.Close()
	if cmd.ProcessState == nil {
		t.Fatal("powermetrics leader was not waited and reaped")
	}
	assertPowermetricsProcessGone(t, childPID)
}

func waitForPowermetricsPIDFile(path string, timeout time.Duration) (int, error) {
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		value, err := os.ReadFile(path)
		if err == nil {
			pid, parseErr := strconv.Atoi(strings.TrimSpace(string(value)))
			if parseErr == nil && pid > 1 {
				return pid, nil
			}
		}
		time.Sleep(10 * time.Millisecond)
	}
	return 0, errors.New("powermetrics helper PID was not written")
}

func assertPowermetricsProcessGone(t *testing.T, pid int) {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if err := syscall.Kill(pid, 0); errors.Is(err, syscall.ESRCH) ||
			powermetricsProcessIsZombie(pid) {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatalf("powermetrics descendant PID %d survived cancellation", pid)
}

func powermetricsProcessIsZombie(pid int) bool {
	if runtime.GOOS != "linux" {
		return false
	}
	value, err := os.ReadFile("/proc/" + strconv.Itoa(pid) + "/stat")
	if err != nil {
		return false
	}
	fields := strings.Fields(string(value))
	return len(fields) > 2 && fields[2] == "Z"
}

func TestFrequencyMHzUsesExplicitUnits(t *testing.T) {
	if got := frequencyMHzFromMap(
		map[string]any{"frequency_mhz": float64(3800)},
		[]string{"frequency_mhz"}, nil, nil,
	); got != 3800 {
		t.Fatalf("MHz value converted incorrectly: %.1f", got)
	}
	if got := frequencyMHzFromMap(
		map[string]any{"freq_hz": float64(3_800_000_000)},
		nil, nil, []string{"freq_hz"},
	); got != 3800 {
		t.Fatalf("Hz value converted incorrectly: %.1f", got)
	}
}

func TestParseActivitiesNormalizesTotalsByElapsedTime(t *testing.T) {
	root := map[string]any{
		"tasks": []any{
			map[string]any{
				"name":              "App",
				"pid":               int64(10),
				"gputime_ms":        float64(200),
				"intr_wakeups":      float64(20),
				"diskio_bytesread":  float64(1000),
				"bytes_received":    float64(4000),
				"cputime_sample_ms": float64(500),
				"energy_impact":     float64(5),
			},
		},
	}
	activities := parseActivities(root, 2)
	if len(activities) != 1 {
		t.Fatalf("activities=%+v", activities)
	}
	activity := activities[0]
	if activity.GPUTimeMSPerS != 100 ||
		activity.InterruptWakeupsPerS != 10 ||
		activity.DiskReadBytesPerS != 500 ||
		activity.NetworkReadBytesPerS != 2000 ||
		activity.CPUTimeMSPerS != 250 {
		t.Fatalf("activity=%+v", activity)
	}
}

func TestParsePowermetricsUsesExplicitMilliwattUnits(t *testing.T) {
	root := map[string]any{
		"elapsed_ns": float64(5_000_000_000),
		"processor": map[string]any{
			"cpu_power":      float64(901.32),
			"gpu_power":      float64(162.35),
			"combined_power": float64(1063.66),
			"clusters": []any{
				map[string]any{"name": "E", "power": float64(2500)},
			},
		},
	}
	snapshot := ParsePowermetrics(root)
	assertClose := func(name string, got, want float64) {
		t.Helper()
		if math.Abs(got-want) > 1e-9 {
			t.Fatalf("%s=%v want=%v", name, got, want)
		}
	}
	assertClose("CPU", snapshot.Components.CPUWatts, 0.90132)
	assertClose("GPU", snapshot.Components.GPUWatts, 0.16235)
	assertClose("package", snapshot.Components.PackageWatts, 1.06366)
	if len(snapshot.Components.Clusters) != 1 {
		t.Fatalf("clusters=%+v", snapshot.Components.Clusters)
	}
	assertClose("cluster", snapshot.Components.Clusters[0].PowerWatts, 2.5)
}

func TestComponentPowerUsesMillijouleEnergyFallback(t *testing.T) {
	// 628 mJ over 504 ms is approximately 1.246 W, matching the raw
	// powermetrics cpu_power value from a real Apple Silicon sample.
	got := componentPower(
		map[string]any{"cpu_energy": float64(628)},
		0.504191708,
		"cpu_power",
		"cpu_energy",
	)
	want := 0.628 / 0.504191708
	if math.Abs(got-want) > 1e-9 {
		t.Fatalf("power=%v want=%v", got, want)
	}
}

func TestParsePowermetricsValidatesRequiredPowerSchema(t *testing.T) {
	validPower := func(cpu, gpu any) map[string]any {
		return map[string]any{
			"processor": map[string]any{
				"cpu_power_w": cpu,
				"gpu_power_w": gpu,
			},
		}
	}
	for _, test := range []struct {
		name string
		root map[string]any
		want string
	}{
		{name: "explicit zeros", root: validPower(float64(0), float64(0)), want: "ok"},
		{name: "missing CPU", root: validPower(nil, float64(1)), want: "invalid"},
		{name: "missing GPU", root: map[string]any{"processor": map[string]any{"cpu_power_w": float64(1)}}, want: "invalid"},
		{name: "negative CPU", root: validPower(float64(-1), float64(1)), want: "invalid"},
		{name: "NaN GPU", root: validPower(float64(1), math.NaN()), want: "invalid"},
		{name: "infinite CPU", root: validPower(math.Inf(1), float64(1)), want: "invalid"},
		{name: "non numeric GPU", root: validPower(float64(1), "not-power"), want: "invalid"},
		{name: "empty", root: map[string]any{}, want: "invalid"},
	} {
		t.Run(test.name, func(t *testing.T) {
			if got := ParsePowermetrics(test.root).Status; got != test.want {
				t.Fatalf("status=%q want=%q", got, test.want)
			}
		})
	}
}

func TestPowermetricsCandidateFallbackRequiresValidSample(t *testing.T) {
	invalid := ParsePowermetrics(map[string]any{
		"processor": map[string]any{"cpu_power_w": float64(1)},
	})
	if invalid.Status != "invalid" {
		t.Fatalf("status=%q want=invalid", invalid.Status)
	}
	if got := nextPowermetricsCandidateIndex(0, invalid.Status == "ok"); got != 1 {
		t.Fatalf("candidate after invalid parsed frame=%d want=1", got)
	}

	valid := ParsePowermetrics(map[string]any{
		"processor": map[string]any{
			"cpu_power_w": float64(0),
			"gpu_power_w": float64(0),
		},
	})
	if valid.Status != "ok" {
		t.Fatalf("status=%q want=ok", valid.Status)
	}
	if got := nextPowermetricsCandidateIndex(2, valid.Status == "ok"); got != 0 {
		t.Fatalf("candidate after valid parsed frame=%d want=0", got)
	}
}

func TestParsePowermetricsEnergyRequiresPositiveFiniteElapsedTime(t *testing.T) {
	energy := func(elapsed any) map[string]any {
		root := map[string]any{
			"processor": map[string]any{
				"cpu_energy": float64(1000),
				"gpu_energy": float64(500),
			},
		}
		if elapsed != nil {
			root["elapsed_ns"] = elapsed
		}
		return root
	}
	for _, test := range []struct {
		name    string
		elapsed any
		want    string
	}{
		{name: "positive", elapsed: float64(1_000_000_000), want: "ok"},
		{name: "missing", elapsed: nil, want: "invalid"},
		{name: "zero", elapsed: float64(0), want: "invalid"},
		{name: "negative", elapsed: float64(-1), want: "invalid"},
		{name: "NaN", elapsed: math.NaN(), want: "invalid"},
		{name: "infinite", elapsed: math.Inf(1), want: "invalid"},
	} {
		t.Run(test.name, func(t *testing.T) {
			snapshot := ParsePowermetrics(energy(test.elapsed))
			if snapshot.Status != test.want {
				t.Fatalf("status=%q want=%q", snapshot.Status, test.want)
			}
			if test.want == "ok" && (snapshot.Components.CPUWatts != 1 || snapshot.Components.GPUWatts != .5) {
				t.Fatalf("components=%+v", snapshot.Components)
			}
		})
	}

	t.Run("optional energy also requires elapsed", func(t *testing.T) {
		snapshot := ParsePowermetrics(map[string]any{
			"processor": map[string]any{
				"cpu_power_w": float64(1),
				"gpu_power_w": float64(1),
				"ane_energy":  float64(50),
			},
		})
		if snapshot.Status != "invalid" {
			t.Fatalf("status=%q want=invalid", snapshot.Status)
		}
	})
}

func TestParsePowermetricsPreservesExplicitZeroPackagePower(t *testing.T) {
	snapshot := ParsePowermetrics(map[string]any{
		"processor": map[string]any{
			"cpu_power_w":      float64(1),
			"gpu_power_w":      float64(2),
			"package_power_w":  float64(0),
			"combined_power_w": float64(9),
		},
	})
	if snapshot.Status != "ok" || snapshot.Components.PackageWatts != 0 {
		t.Fatalf("snapshot=%+v", snapshot)
	}
}

func BenchmarkParsePowermetricsFixture(b *testing.B) {
	value, err := plistx.Parse(fixture(b, "powermetrics.plist"))
	if err != nil {
		b.Fatal(err)
	}
	root := value.(map[string]any)
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		ParsePowermetrics(root)
	}
}

func TestPresentZeroEnergyImpactDoesNotFallBackToRaw(t *testing.T) {
	activities := parseActivities(map[string]any{
		"tasks": []any{map[string]any{
			"name":                "Idle",
			"pid":                 int64(1),
			"energy_impact":       float64(50),
			"energy_impact_per_s": float64(0),
		}},
	}, 1)
	if len(activities) != 1 {
		t.Fatalf("activities=%+v", activities)
	}
	if activities[0].EnergyImpactPerS != 0 {
		t.Fatalf("rate=%v want=0", activities[0].EnergyImpactPerS)
	}
}

func TestPublishLatestReplacesBufferedSnapshot(t *testing.T) {
	ch := make(chan PowermetricsSnapshot, 1)
	ch <- PowermetricsSnapshot{Status: "old"}
	publishLatest(context.Background(), ch, PowermetricsSnapshot{Status: "new"})
	if got := (<-ch).Status; got != "new" {
		t.Fatalf("status=%q want=new", got)
	}
}
