package report

import (
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
	"unsafe"

	"github.com/Sil3ntVip3r/Mac-Power-Lab/internal/model"
	"github.com/Sil3ntVip3r/Mac-Power-Lab/internal/store"
	"github.com/Sil3ntVip3r/Mac-Power-Lab/internal/version"
)

func TestGenerate(t *testing.T) {
	base := t.TempDir()
	session := model.Session{Schema: version.SessionSchema, ID: "test", Version: version.Version, StartedAt: time.Now(), DataDirectory: base}
	st, err := store.NewSession(base, session, false)
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 3; i++ {
		ts := time.Now().Add(time.Duration(i) * time.Second)
		sample := model.PowerSample{Schema: version.PowerSampleSchema, Timestamp: ts, SessionID: "test", Sequence: uint64(i + 1), PrimaryLoadW: 40 + float64(i), Battery: model.BatterySample{NetWatts: -40, TemperatureC: 35}, Attribution: model.AttributionResult{Apps: []model.AppPower{{Schema: version.AppPowerSchema, Timestamp: ts, Key: "app", Name: "App", EstimatedDynamicW: 10, EstimatedEnergyWh: float64(i) * .01, Confidence: "high", AttributionSource: "test"}}}}
		if err := st.WriteSample(sample); err != nil {
			t.Fatal(err)
		}
	}
	if err := st.Close(); err != nil {
		t.Fatal(err)
	}
	dir := filepath.Join(base, "sessions", "test")
	artifact, err := Generate(dir)
	if err != nil {
		t.Fatal(err)
	}
	summary := artifact.Summary
	if summary.SampleCount != 3 || summary.PeakPrimaryLoadW != 42 {
		t.Fatalf("summary=%+v", summary)
	}
	for _, path := range []string{artifact.SummaryPath, artifact.MarkdownPath, artifact.HTMLPath, filepath.Join(artifact.Directory, "artifact.json")} {
		if _, err := os.Stat(path); err != nil {
			t.Fatal(err)
		}
	}
	if filepath.Dir(artifact.Directory) != filepath.Join(dir, reportsDirectoryName) {
		t.Fatalf("artifact directory=%q", artifact.Directory)
	}
}

func TestGenerateUsesTimeWeightedAverageAndDeduplicatesRuns(t *testing.T) {
	base := t.TempDir()
	started := time.Unix(1_700_000_000, 0)
	session := model.Session{Schema: version.SessionSchema, ID: "weighted", Version: version.Version, StartedAt: started}
	st, err := store.NewSession(base, session, false)
	if err != nil {
		t.Fatal(err)
	}
	for _, sample := range []model.PowerSample{
		{Schema: version.PowerSampleSchema, Timestamp: started, SessionID: session.ID, Sequence: 1, PrimaryLoadW: 10, Battery: model.BatterySample{NetWatts: -10}},
		{Schema: version.PowerSampleSchema, Timestamp: started.Add(time.Second), SessionID: session.ID, Sequence: 2, PrimaryLoadW: 20, Battery: model.BatterySample{NetWatts: -20}},
		{Schema: version.PowerSampleSchema, Timestamp: started.Add(9 * time.Second), SessionID: session.ID, Sequence: 3, PrimaryLoadW: 30, Battery: model.BatterySample{NetWatts: -30}},
	} {
		if err := st.WriteSample(sample); err != nil {
			t.Fatal(err)
		}
	}
	running := model.TestRun{ID: "run", SessionID: session.ID, Name: "CPU", Status: "running", StartedAt: started, RequestedSeconds: 60}
	final := running
	final.Status = "complete"
	final.EndedAt = started.Add(time.Minute)
	final.ActualSeconds = 60
	final.Priority = &model.BenchmarkPriorityObservation{
		CapturedAt:            started.Add(time.Second),
		Supported:             true,
		RequestedBackendNice:  -5,
		ObservedBackendNice:   -5,
		RequestedWorkloadNice: 0,
		Workloads: []model.ProcessPriorityObservation{{
			PID:   123,
			Label: "cpu_stress[1]",
			Nice:  0,
		}},
	}
	if err := st.WriteTestRun(running); err != nil {
		t.Fatal(err)
	}
	if err := st.WriteTestRun(final); err != nil {
		t.Fatal(err)
	}
	if err := st.Close(); err != nil {
		t.Fatal(err)
	}

	artifact, err := Generate(filepath.Join(base, "sessions", session.ID))
	if err != nil {
		t.Fatal(err)
	}
	summary := artifact.Summary
	wantAverage := (10.0*1 + 20.0*8) / 9
	if math.Abs(summary.AveragePrimaryLoadW-wantAverage) > 0.001 {
		t.Fatalf("average=%.4f want=%.4f", summary.AveragePrimaryLoadW, wantAverage)
	}
	if len(summary.TestRuns) != 1 || summary.TestRuns[0].Status != "complete" {
		t.Fatalf("test runs=%+v", summary.TestRuns)
	}
	markdown, err := os.ReadFile(artifact.MarkdownPath)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(markdown), "|-5|") &&
		!strings.Contains(string(markdown), "| -5 |") {
		t.Fatalf("benchmark priority missing from report: %s", markdown)
	}
	if !strings.Contains(string(markdown), "cpu_stress[1]=0") {
		t.Fatalf("workload priority missing from report: %s", markdown)
	}
}

func TestBenchmarkWorkloadNiceExplainsMissingObservation(t *testing.T) {
	idle := model.TestRun{Priority: &model.BenchmarkPriorityObservation{
		Supported:             true,
		RequestedWorkloadNice: 0,
	}}
	if got := benchmarkWorkloadNice(idle); got != "none" {
		t.Fatalf("idle workload nice=%q want none", got)
	}

	failed := idle
	failed.Priority = &model.BenchmarkPriorityObservation{
		Supported: true,
		Errors:    []string{"read workload nice: process exited"},
	}
	if got := benchmarkWorkloadNice(failed); got != "capture failed" {
		t.Fatalf("failed workload nice=%q want capture failed", got)
	}
}

func TestGenerateSkipsSleepSizedIntegrationGap(t *testing.T) {
	base := t.TempDir()
	started := time.Unix(1_700_000_000, 0)
	session := model.Session{ID: "gap", StartedAt: started}
	st, err := store.NewSession(base, session, false)
	if err != nil {
		t.Fatal(err)
	}
	for _, sample := range []model.PowerSample{
		{Timestamp: started, SessionID: session.ID, PrimaryLoadW: 100, Battery: model.BatterySample{NetWatts: -100}},
		{Timestamp: started.Add(time.Hour), SessionID: session.ID, PrimaryLoadW: 100, Battery: model.BatterySample{NetWatts: -100}},
	} {
		if err := st.WriteSample(sample); err != nil {
			t.Fatal(err)
		}
	}
	if err := st.Close(); err != nil {
		t.Fatal(err)
	}
	artifact, err := Generate(filepath.Join(base, "sessions", session.ID))
	if err != nil {
		t.Fatal(err)
	}
	summary := artifact.Summary
	if summary.EnergyDischargedWh != 0 {
		t.Fatalf("sleep gap was integrated: %.3f Wh", summary.EnergyDischargedWh)
	}
	if summary.AveragePrimaryLoadW != 0 || summary.AverageBatteryDrawW != 0 {
		t.Fatalf("sleep-gap endpoints were averaged: load=%.3f draw=%.3f", summary.AveragePrimaryLoadW, summary.AverageBatteryDrawW)
	}
	if len(summary.Warnings) == 0 {
		t.Fatal("expected integration-gap warning")
	}
}

func TestSampleAccumulatorSkipsOnlyMarkedBatteryContinuityInterval(t *testing.T) {
	base := time.Unix(1_700_000_000, 0)
	tests := []struct {
		name                  string
		markRecovery          bool
		netWatts              float64
		wantIntegratedSeconds float64
		wantDischargedWh      float64
		wantChargedWh         float64
		wantBatteryGaps       int
	}{
		{
			name:                  "continuous discharge remains unchanged",
			netWatts:              -100,
			wantIntegratedSeconds: 10,
			wantDischargedWh:      1000.0 / 3600.0,
		},
		{
			name:                  "marked discharge gap",
			markRecovery:          true,
			netWatts:              -100,
			wantIntegratedSeconds: 2,
			wantDischargedWh:      200.0 / 3600.0,
			wantBatteryGaps:       1,
		},
		{
			name:                  "marked charge gap",
			markRecovery:          true,
			netWatts:              100,
			wantIntegratedSeconds: 2,
			wantChargedWh:         200.0 / 3600.0,
			wantBatteryGaps:       1,
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			accumulator := sampleAccumulator{}
			for index, offset := range []time.Duration{0, time.Second, 9 * time.Second, 10 * time.Second} {
				sample := model.PowerSample{
					Timestamp:    base.Add(offset),
					PrimaryLoadW: 100,
					Battery:      model.BatterySample{NetWatts: test.netWatts},
				}
				if index == 2 && test.markRecovery {
					sample.CollectorStatus = map[string]string{
						model.BatteryContinuityStatusKey: model.BatteryContinuityGapBeforeSampleStatus,
					}
				}
				accumulator.observe(sample)
			}
			if accumulator.integratedSeconds != test.wantIntegratedSeconds ||
				math.Abs(accumulator.dischargedWh-test.wantDischargedWh) > 1e-12 ||
				math.Abs(accumulator.chargedWh-test.wantChargedWh) > 1e-12 ||
				accumulator.batteryGaps != test.wantBatteryGaps {
				t.Fatalf("accumulator=%+v", accumulator)
			}
		})
	}
}

func TestSampleAccumulatorDoesNotAverageAcrossOnlySkippedIntervals(t *testing.T) {
	base := time.Unix(1_700_000_000, 0)
	for _, test := range []struct {
		name   string
		second model.PowerSample
	}{
		{
			name: "long timestamp gap",
			second: model.PowerSample{
				Timestamp:    base.Add(maxIntegrationGap + time.Second),
				PrimaryLoadW: 90,
				Battery:      model.BatterySample{NetWatts: -100},
			},
		},
		{
			name: "mandatory battery continuity gap",
			second: model.PowerSample{
				Timestamp:    base.Add(time.Second),
				PrimaryLoadW: 90,
				Battery:      model.BatterySample{NetWatts: -100},
				CollectorStatus: map[string]string{
					model.BatteryContinuityStatusKey: model.BatteryContinuityGapBeforeSampleStatus,
				},
			},
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			accumulator := sampleAccumulator{}
			accumulator.observe(model.PowerSample{
				Timestamp:    base,
				PrimaryLoadW: 10,
				Battery:      model.BatterySample{NetWatts: -20},
			})
			accumulator.observe(test.second)
			if accumulator.integratedSeconds != 0 || accumulator.dischargedWh != 0 ||
				accumulator.averageLoad(2) != 0 || accumulator.averageDraw(2) != 0 {
				t.Fatalf("all-skipped accumulator=%+v", accumulator)
			}
		})
	}

	single := sampleAccumulator{}
	single.observe(model.PowerSample{
		Timestamp:    base,
		PrimaryLoadW: 10,
		Battery:      model.BatterySample{NetWatts: -20},
	})
	if single.averageLoad(1) != 10 || single.averageDraw(1) != 20 {
		t.Fatalf("single-sample fallback changed: load=%.2f draw=%.2f", single.averageLoad(1), single.averageDraw(1))
	}
}

func TestGenerateCreatesImmutableCumulativeSnapshots(t *testing.T) {
	base := t.TempDir()
	started := time.Unix(1_700_000_000, 0)
	session := model.Session{Schema: version.SessionSchema, ID: "cumulative", Version: version.Version, StartedAt: started}
	st, err := store.NewSession(base, session, false)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	writeSample := func(sequence uint64, load float64) {
		t.Helper()
		if err := st.WriteSample(model.PowerSample{
			Schema:       version.PowerSampleSchema,
			Timestamp:    started.Add(time.Duration(sequence-1) * time.Minute),
			SessionID:    session.ID,
			Sequence:     sequence,
			PrimaryLoadW: load,
			Battery:      model.BatterySample{NetWatts: -load},
		}); err != nil {
			t.Fatal(err)
		}
	}

	writeSample(1, 10)
	firstSnapshot, err := st.Snapshot()
	if err != nil {
		t.Fatal(err)
	}
	first, err := GenerateSnapshot(firstSnapshot)
	if err != nil {
		t.Fatal(err)
	}
	firstHTML, err := os.ReadFile(first.HTMLPath)
	if err != nil {
		t.Fatal(err)
	}

	writeSample(2, 20)
	secondSnapshot, err := st.Snapshot()
	if err != nil {
		t.Fatal(err)
	}
	second, err := GenerateSnapshot(secondSnapshot)
	if err != nil {
		t.Fatal(err)
	}

	if first.Directory == second.Directory || first.HTMLPath == second.HTMLPath {
		t.Fatalf("reports were overwritten: first=%q second=%q", first.Directory, second.Directory)
	}
	if first.Summary.SampleCount != 1 || second.Summary.SampleCount != 2 {
		t.Fatalf("cumulative counts first=%d second=%d", first.Summary.SampleCount, second.Summary.SampleCount)
	}
	unchanged, err := os.ReadFile(first.HTMLPath)
	if err != nil {
		t.Fatal(err)
	}
	if string(unchanged) != string(firstHTML) {
		t.Fatal("first report changed after generating the second report")
	}
	latest, err := Latest(filepath.Join(base, "sessions", session.ID))
	if err != nil {
		t.Fatal(err)
	}
	if latest.HTMLPath != second.HTMLPath {
		t.Fatalf("latest=%q want=%q", latest.HTMLPath, second.HTMLPath)
	}
}

func TestLatestPreservesPersistedPathSpellingAcrossAncestorAlias(t *testing.T) {
	parent := t.TempDir()
	realParent := filepath.Join(parent, "real")
	if err := os.Mkdir(realParent, 0o700); err != nil {
		t.Fatal(err)
	}
	aliasParent := filepath.Join(parent, "alias")
	if err := os.Symlink(realParent, aliasParent); err != nil {
		t.Fatal(err)
	}
	aliasBase := filepath.Join(aliasParent, "data")
	sessionDir, published := generateClosedReport(t, aliasBase, "published-spelling", version.SessionSchema)
	if !strings.HasPrefix(published.Directory, aliasBase+string(filepath.Separator)) {
		t.Fatalf("published path %q does not retain ancestor alias %q", published.Directory, aliasBase)
	}

	latest, err := Latest(sessionDir)
	if err != nil {
		t.Fatal(err)
	}
	for _, path := range []struct {
		name string
		got  string
		want string
	}{
		{"directory", latest.Directory, published.Directory},
		{"summary", latest.SummaryPath, published.SummaryPath},
		{"Markdown", latest.MarkdownPath, published.MarkdownPath},
		{"HTML", latest.HTMLPath, published.HTMLPath},
	} {
		if path.got != path.want {
			t.Fatalf("latest %s path=%q want published spelling %q", path.name, path.got, path.want)
		}
	}
}

func TestLatestCleansPersistedPathSpellingBeforeReturn(t *testing.T) {
	base := t.TempDir()
	sessionDir, artifact := generateClosedReport(t, base, "clean-persisted-spelling", version.SessionSchema)
	originalSummary := artifact.SummaryPath
	summaryName := filepath.Base(originalSummary)

	external := t.TempDir()
	externalChild := filepath.Join(external, "child")
	if err := os.Mkdir(externalChild, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(external, summaryName), []byte("external"), 0o600); err != nil {
		t.Fatal(err)
	}
	detour := filepath.Join(artifact.Directory, "detour")
	if err := os.Symlink(externalChild, detour); err != nil {
		t.Fatal(err)
	}
	rawSummary := artifact.Directory + string(filepath.Separator) +
		"detour" + string(filepath.Separator) + ".." + string(filepath.Separator) + summaryName
	rawData, err := os.ReadFile(rawSummary)
	if err != nil {
		t.Fatal(err)
	}
	if string(rawData) != "external" {
		t.Fatalf("fixture path did not traverse the symlink: %q", rawData)
	}

	artifact.SummaryPath = rawSummary
	writeReportJSON(t, filepath.Join(sessionDir, reportsDirectoryName, "latest.json"), artifact)
	writeReportJSON(t, filepath.Join(artifact.Directory, "artifact.json"), artifact)

	latest, err := Latest(sessionDir)
	if err != nil {
		t.Fatal(err)
	}
	if latest.SummaryPath != filepath.Clean(rawSummary) {
		t.Fatalf("latest summary path=%q want clean spelling %q", latest.SummaryPath, filepath.Clean(rawSummary))
	}
	if !sameRegularFile(latest.SummaryPath, originalSummary) {
		t.Fatalf("latest summary does not identify published summary: %q", latest.SummaryPath)
	}
}

func TestGenerateSnapshotSurvivesSessionCloseMetadataPublication(t *testing.T) {
	base := t.TempDir()
	session := model.Session{ID: "snapshot-close", StartedAt: time.Now()}
	st, err := store.NewSession(base, session, false)
	if err != nil {
		t.Fatal(err)
	}
	if err := st.WriteSample(model.PowerSample{SessionID: session.ID, Timestamp: time.Now()}); err != nil {
		t.Fatal(err)
	}
	snapshot, err := st.Snapshot()
	if err != nil {
		t.Fatal(err)
	}
	if err := st.Close(); err != nil {
		t.Fatal(err)
	}

	artifact, err := GenerateSnapshot(snapshot)
	if err != nil {
		t.Fatal(err)
	}
	if artifact.Summary.Session.ID != session.ID || artifact.Summary.SampleCount != 1 {
		t.Fatalf("summary after close=%+v", artifact.Summary)
	}
}

func TestGenerateRejectsReportsSymlinkWithoutWritingOutsideSession(t *testing.T) {
	base := t.TempDir()
	session := model.Session{ID: "report-link", StartedAt: time.Now()}
	st, err := store.NewSession(base, session, false)
	if err != nil {
		t.Fatal(err)
	}
	if err := st.Close(); err != nil {
		t.Fatal(err)
	}

	external := t.TempDir()
	sentinel := filepath.Join(external, "sentinel")
	if err := os.WriteFile(sentinel, []byte("unchanged"), 0o600); err != nil {
		t.Fatal(err)
	}
	reports := filepath.Join(st.Dir, reportsDirectoryName)
	if err := os.Symlink(external, reports); err != nil {
		t.Fatal(err)
	}

	if _, err := Generate(st.Dir); err == nil || !strings.Contains(err.Error(), "reports path must be a real directory") {
		t.Fatalf("reports symlink error=%v", err)
	}
	data, err := os.ReadFile(sentinel)
	if err != nil {
		t.Fatal(err)
	}
	if string(data) != "unchanged" {
		t.Fatalf("external sentinel changed: %q", data)
	}
	entries, err := os.ReadDir(external)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 1 || entries[0].Name() != "sentinel" {
		t.Fatalf("report wrote through external directory symlink: %v", entries)
	}
}

func TestGenerateSnapshotRejectsCanonicalSourceReplacement(t *testing.T) {
	base := t.TempDir()
	session := model.Session{ID: "source-replacement", StartedAt: time.Now()}
	st, err := store.NewSession(base, session, false)
	if err != nil {
		t.Fatal(err)
	}
	if err := st.WriteSample(model.PowerSample{SessionID: session.ID, Timestamp: time.Now()}); err != nil {
		t.Fatal(err)
	}
	if err := st.Close(); err != nil {
		t.Fatal(err)
	}
	snapshot, err := store.SnapshotDir(st.Dir)
	if err != nil {
		t.Fatal(err)
	}

	external := filepath.Join(t.TempDir(), "samples.jsonl")
	externalSample, err := json.Marshal(model.PowerSample{
		SessionID:    session.ID,
		Timestamp:    time.Now(),
		PrimaryLoadW: 999,
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(external, append(externalSample, '\n'), 0o600); err != nil {
		t.Fatal(err)
	}
	samples := filepath.Join(st.Dir, "samples.jsonl")
	if err := os.Remove(samples); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(external, samples); err != nil {
		t.Fatal(err)
	}

	if _, err := GenerateSnapshot(snapshot); err == nil || !strings.Contains(err.Error(), "changed identity") {
		t.Fatalf("canonical source replacement error=%v", err)
	}
	if _, err := os.Lstat(filepath.Join(st.Dir, reportsDirectoryName)); !os.IsNotExist(err) {
		t.Fatalf("report directory was created after source replacement: %v", err)
	}
}

func TestLatestRejectsExternalAndSymlinkedArtifactPaths(t *testing.T) {
	newReport := func(t *testing.T, id string) (string, Artifact) {
		t.Helper()
		base := t.TempDir()
		st, err := store.NewSession(base, model.Session{ID: id, StartedAt: time.Now()}, false)
		if err != nil {
			t.Fatal(err)
		}
		if err := st.Close(); err != nil {
			t.Fatal(err)
		}
		artifact, err := Generate(st.Dir)
		if err != nil {
			t.Fatal(err)
		}
		return st.Dir, artifact
	}

	t.Run("external artifact file", func(t *testing.T) {
		dir, artifact := newReport(t, "external-artifact")
		external := filepath.Join(t.TempDir(), "outside.html")
		if err := os.WriteFile(external, []byte("external"), 0o600); err != nil {
			t.Fatal(err)
		}
		artifact.HTMLPath = external
		data, err := json.Marshal(artifact)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, reportsDirectoryName, "latest.json"), data, 0o600); err != nil {
			t.Fatal(err)
		}
		if _, err := Latest(dir); err == nil || !strings.Contains(err.Error(), "outside the reports directory") {
			t.Fatalf("external artifact error=%v", err)
		}
	})

	t.Run("symlinked artifact file", func(t *testing.T) {
		dir, artifact := newReport(t, "symlinked-artifact")
		external := filepath.Join(t.TempDir(), "outside.html")
		if err := os.WriteFile(external, []byte("external"), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.Remove(artifact.HTMLPath); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(external, artifact.HTMLPath); err != nil {
			t.Fatal(err)
		}
		if _, err := Latest(dir); err == nil || !strings.Contains(err.Error(), "contains symlink") {
			t.Fatalf("symlinked artifact error=%v", err)
		}
	})

	t.Run("symlinked artifact directory inside reports", func(t *testing.T) {
		dir, artifact := newReport(t, "symlinked-directory")
		alias := filepath.Join(dir, reportsDirectoryName, "artifact-alias")
		if err := os.Symlink(artifact.Directory, alias); err != nil {
			t.Fatal(err)
		}
		artifact.Directory = alias
		artifact.SummaryPath = filepath.Join(alias, filepath.Base(artifact.SummaryPath))
		artifact.MarkdownPath = filepath.Join(alias, filepath.Base(artifact.MarkdownPath))
		artifact.HTMLPath = filepath.Join(alias, filepath.Base(artifact.HTMLPath))
		writeReportJSON(t, filepath.Join(dir, reportsDirectoryName, "latest.json"), artifact)
		if _, err := Latest(dir); err == nil || !strings.Contains(err.Error(), "contains symlink") {
			t.Fatalf("symlinked artifact directory error=%v", err)
		}
	})

	t.Run("managed symlink hidden behind external wrapper", func(t *testing.T) {
		dir, artifact := newReport(t, "wrapped-managed-symlink")
		managedAlias := filepath.Join(dir, reportsDirectoryName, "managed-alias")
		if err := os.Symlink(artifact.Directory, managedAlias); err != nil {
			t.Fatal(err)
		}
		externalWrapper := filepath.Join(t.TempDir(), "external-wrapper")
		if err := os.Symlink(managedAlias, externalWrapper); err != nil {
			t.Fatal(err)
		}
		artifact.Directory = externalWrapper
		artifact.SummaryPath = filepath.Join(externalWrapper, filepath.Base(artifact.SummaryPath))
		artifact.MarkdownPath = filepath.Join(externalWrapper, filepath.Base(artifact.MarkdownPath))
		artifact.HTMLPath = filepath.Join(externalWrapper, filepath.Base(artifact.HTMLPath))
		writeReportJSON(t, filepath.Join(dir, reportsDirectoryName, "latest.json"), artifact)
		if _, err := Latest(dir); err == nil || !strings.Contains(err.Error(), "contains symlink") {
			t.Fatalf("wrapped managed symlink error=%v", err)
		}
	})

	t.Run("symlinked latest pointer", func(t *testing.T) {
		dir, artifact := newReport(t, "symlinked-latest")
		external := filepath.Join(t.TempDir(), "latest.json")
		data, err := json.Marshal(artifact)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(external, data, 0o600); err != nil {
			t.Fatal(err)
		}
		latest := filepath.Join(dir, reportsDirectoryName, "latest.json")
		if err := os.Remove(latest); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(external, latest); err != nil {
			t.Fatal(err)
		}
		if _, err := Latest(dir); err == nil || !strings.Contains(err.Error(), "regular file") {
			t.Fatalf("symlinked latest error=%v", err)
		}
	})
}

func TestGeneratePropagatesMalformedAppLog(t *testing.T) {
	base := t.TempDir()
	session := model.Session{ID: "malformed", StartedAt: time.Now()}
	st, err := store.NewSession(base, session, false)
	if err != nil {
		t.Fatal(err)
	}
	if err := st.WriteSample(model.PowerSample{Timestamp: time.Now(), SessionID: session.ID}); err != nil {
		t.Fatal(err)
	}
	if err := st.Close(); err != nil {
		t.Fatal(err)
	}
	dir := filepath.Join(base, "sessions", session.ID)
	if err := os.WriteFile(filepath.Join(dir, "apps.jsonl"), []byte("not-json\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := Generate(dir); err == nil {
		t.Fatal("expected malformed app log error")
	}
}

func TestGenerateIncludesCollectorErrorEvents(t *testing.T) {
	base := t.TempDir()
	session := model.Session{ID: "events", StartedAt: time.Now()}
	st, err := store.NewSession(base, session, false)
	if err != nil {
		t.Fatal(err)
	}
	if err := st.WriteSample(model.PowerSample{Timestamp: time.Now(), SessionID: session.ID}); err != nil {
		t.Fatal(err)
	}
	if err := st.WriteEvent(model.Event{Timestamp: time.Now(), SessionID: session.ID, Type: "collector_error", Message: "powermetrics restarted"}); err != nil {
		t.Fatal(err)
	}
	if err := st.Close(); err != nil {
		t.Fatal(err)
	}
	artifact, err := Generate(filepath.Join(base, "sessions", session.ID))
	if err != nil {
		t.Fatal(err)
	}
	summary := artifact.Summary
	found := false
	for _, warning := range summary.Warnings {
		if warning == "collector_error: powermetrics restarted" {
			found = true
		}
	}
	if !found {
		t.Fatalf("warnings=%v", summary.Warnings)
	}
}

func TestGenerateValidatesAuxiliaryRecordContracts(t *testing.T) {
	started := time.Unix(1_700_000_000, 0).UTC()
	tests := []struct {
		name   string
		file   string
		record any
		want   string
	}{
		{
			name: "application schema",
			file: "apps.jsonl",
			record: model.AppPower{
				Schema:    "macpowerlab.app_power.v999",
				Timestamp: started,
				Key:       "app",
			},
			want: "unsupported application attribution schema",
		},
		{
			name: "event schema",
			file: "events.jsonl",
			record: model.Event{
				Schema:    "macpowerlab.event.v999",
				Timestamp: started,
			},
			want: "unsupported event schema",
		},
		{
			name: "benchmark schema",
			file: "test_runs.jsonl",
			record: model.TestRun{
				Schema:    "macpowerlab.test_run.v999",
				ID:        "run",
				StartedAt: started,
			},
			want: "unsupported benchmark run schema",
		},
		{
			name: "benchmark session",
			file: "test_runs.jsonl",
			record: model.TestRun{
				Schema:    version.TestRunSchema,
				ID:        "run",
				SessionID: "other",
				StartedAt: started,
			},
			want: "benchmark run session \"other\" does not match session",
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			base := t.TempDir()
			st, err := store.NewSession(base, model.Session{ID: "expected", StartedAt: started}, false)
			if err != nil {
				t.Fatal(err)
			}
			if err := st.Close(); err != nil {
				t.Fatal(err)
			}
			writeJSONLFixture(t, filepath.Join(st.Dir, test.file), test.record)
			if _, err := Generate(st.Dir); err == nil || !strings.Contains(err.Error(), test.want) {
				t.Fatalf("auxiliary record error=%v want substring %q", err, test.want)
			}
			if _, err := os.Lstat(filepath.Join(st.Dir, reportsDirectoryName)); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("invalid auxiliary record partially published a report: %v", err)
			}
		})
	}

	t.Run("historical blank fields", func(t *testing.T) {
		base := t.TempDir()
		st, err := store.NewSession(base, model.Session{ID: "historical", StartedAt: started}, false)
		if err != nil {
			t.Fatal(err)
		}
		if err := st.Close(); err != nil {
			t.Fatal(err)
		}
		writeJSONLFixture(t, filepath.Join(st.Dir, "apps.jsonl"), model.AppPower{
			Timestamp: started,
			Key:       "app",
			Name:      "Historical App",
		})
		writeJSONLFixture(t, filepath.Join(st.Dir, "events.jsonl"), model.Event{
			Timestamp: started,
			Type:      "warning",
			Message:   "historical warning",
		})
		writeJSONLFixture(t, filepath.Join(st.Dir, "test_runs.jsonl"), model.TestRun{
			ID:        "run",
			StartedAt: started,
			Status:    "complete",
		})
		artifact, err := Generate(st.Dir)
		if err != nil {
			t.Fatalf("supported historical records: %v", err)
		}
		if len(artifact.Summary.TopApps) != 1 || len(artifact.Summary.TestRuns) != 1 ||
			len(artifact.Summary.Warnings) != 1 {
			t.Fatalf("historical summary=%+v", artifact.Summary)
		}
	})
}

func TestCompareLatestRejectsSymlinkedSessionsContainer(t *testing.T) {
	externalBase := t.TempDir()
	generateClosedReport(t, externalBase, "first", version.SessionSchema)
	generateClosedReport(t, externalBase, "second", version.SessionSchema)
	base := t.TempDir()
	if err := os.Symlink(filepath.Join(externalBase, "sessions"), filepath.Join(base, "sessions")); err != nil {
		t.Fatal(err)
	}
	if _, err := CompareLatest(base); err == nil || !strings.Contains(err.Error(), "sessions directory must be a real directory") {
		t.Fatalf("symlinked comparison discovery error=%v", err)
	}
	entries, err := os.ReadDir(base)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 1 || entries[0].Name() != "sessions" {
		t.Fatalf("comparison wrote outside rejected discovery root: %v", entries)
	}
}

func TestCompareLatestValidatesLegacySessionAndSummaryMetadata(t *testing.T) {
	started := time.Unix(1_700_000_000, 0).UTC()
	for _, test := range []struct {
		name          string
		mutateSession func(*model.Session)
		mutateSummary func(*model.SessionSummary)
	}{
		{
			name: "session schema",
			mutateSession: func(session *model.Session) {
				session.Schema = "macpowerlab.session.v999"
			},
		},
		{
			name: "session identity",
			mutateSession: func(session *model.Session) {
				session.ID = "another-session"
			},
		},
		{
			name: "summary schema",
			mutateSummary: func(summary *model.SessionSummary) {
				summary.Schema = "macpowerlab.session_summary.v999"
			},
		},
		{
			name: "summary session identity",
			mutateSummary: func(summary *model.SessionSummary) {
				summary.Session.ID = "another-session"
			},
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			base := t.TempDir()
			writeLegacySummaryFixture(t, base, "historical", "", "", started, 10, started)
			writeLegacySummaryFixture(
				t,
				base,
				"current",
				version.SessionSchema,
				version.SummarySchema,
				started.Add(time.Hour),
				20,
				started.Add(time.Hour),
			)
			invalidDir := writeLegacySummaryFixture(
				t,
				base,
				"invalid",
				version.SessionSchema,
				version.SummarySchema,
				started.Add(2*time.Hour),
				999,
				started.Add(2*time.Hour),
			)

			if test.mutateSession != nil {
				var session model.Session
				readReportJSON(t, filepath.Join(invalidDir, "session.json"), &session)
				test.mutateSession(&session)
				writeReportJSON(t, filepath.Join(invalidDir, "session.json"), session)
			}
			if test.mutateSummary != nil {
				path := filepath.Join(invalidDir, "summary.json")
				var summary model.SessionSummary
				readReportJSON(t, path, &summary)
				test.mutateSummary(&summary)
				writeReportJSON(t, path, summary)
				if err := os.Chtimes(path, started.Add(2*time.Hour), started.Add(2*time.Hour)); err != nil {
					t.Fatal(err)
				}
			}

			output, err := CompareLatest(base)
			if err != nil {
				t.Fatalf("compare supported legacy summaries: %v", err)
			}
			data, err := os.ReadFile(output)
			if err != nil {
				t.Fatal(err)
			}
			if strings.Contains(string(data), "999.00") {
				t.Fatalf("invalid legacy summary entered comparison:\n%s", data)
			}
			if !strings.Contains(string(data), "10.00") || !strings.Contains(string(data), "20.00") {
				t.Fatalf("valid current/historical summaries missing:\n%s", data)
			}
		})
	}
}

func TestLegacyComparisonItemRetainsValidatedSummaryValue(t *testing.T) {
	base := t.TempDir()
	started := time.Unix(1_700_000_000, 0).UTC()
	dir := writeLegacySummaryFixture(t, base, "retained", "", "", started, 10, started)
	item, err := readComparisonItem(dir)
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "summary.json")
	replacement := item.summary
	replacement.PeakPrimaryLoadW = 999
	writeReportJSON(t, path, replacement)
	if item.summary.PeakPrimaryLoadW != 10 {
		t.Fatalf("comparison item followed a later path replacement: %+v", item.summary)
	}
}

func TestGenerateRejectsMismatchedSessionSample(t *testing.T) {
	base := t.TempDir()
	session := model.Session{ID: "expected", StartedAt: time.Now()}
	st, err := store.NewSession(base, session, false)
	if err != nil {
		t.Fatal(err)
	}
	if err := st.Close(); err != nil {
		t.Fatal(err)
	}
	writeJSONLFixture(t, filepath.Join(st.Dir, "samples.jsonl"), model.PowerSample{
		Schema:    version.PowerSampleSchema,
		Timestamp: time.Now(),
		SessionID: "other",
	})
	if _, err := Generate(st.Dir); err == nil || !strings.Contains(err.Error(), "does not match session") {
		t.Fatalf("session mismatch error=%v", err)
	}
	if _, err := os.Lstat(filepath.Join(st.Dir, reportsDirectoryName)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("mismatched sample partially published a report: %v", err)
	}
}

func TestGenerateRejectsInvalidSampleTimestampsWithoutPublishing(t *testing.T) {
	start := time.Unix(1_700_000_000, 0).UTC()
	for _, test := range []struct {
		name    string
		records []any
		want    string
	}{
		{
			name: "zero",
			records: []any{model.PowerSample{
				Schema:    version.PowerSampleSchema,
				SessionID: "zero",
			}},
			want: "timestamp is required",
		},
		{
			name: "equal",
			records: []any{
				model.PowerSample{Schema: version.PowerSampleSchema, Timestamp: start, SessionID: "equal"},
				model.PowerSample{Schema: version.PowerSampleSchema, Timestamp: start, SessionID: "equal"},
			},
			want: "must advance",
		},
		{
			name: "backward",
			records: []any{
				model.PowerSample{Schema: version.PowerSampleSchema, Timestamp: start.Add(time.Second), SessionID: "backward"},
				model.PowerSample{Schema: version.PowerSampleSchema, Timestamp: start, SessionID: "backward"},
			},
			want: "must advance",
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			base := t.TempDir()
			st, err := store.NewSession(base, model.Session{ID: test.name, StartedAt: start}, false)
			if err != nil {
				t.Fatal(err)
			}
			if err := st.Close(); err != nil {
				t.Fatal(err)
			}
			writeJSONLFixtures(t, filepath.Join(st.Dir, "samples.jsonl"), test.records...)
			if _, err := Generate(st.Dir); err == nil || !strings.Contains(err.Error(), test.want) {
				t.Fatalf("invalid timestamp error=%v want substring %q", err, test.want)
			}
			if _, err := os.Lstat(filepath.Join(st.Dir, reportsDirectoryName)); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("invalid timestamp partially published a report: %v", err)
			}
		})
	}
}

func TestLatestAcceptsEquivalentPhysicalAliases(t *testing.T) {
	t.Run("ancestor symlink in artifact paths", func(t *testing.T) {
		parent := t.TempDir()
		realParent := filepath.Join(parent, "real")
		if err := os.Mkdir(realParent, 0o700); err != nil {
			t.Fatal(err)
		}
		realBase := filepath.Join(realParent, "data")
		sessionDir, artifact := generateClosedReport(t, realBase, "ancestor-alias", version.SessionSchema)
		originalHTML := artifact.HTMLPath
		aliasParent := filepath.Join(parent, "alias")
		if err := os.Symlink(realParent, aliasParent); err != nil {
			t.Fatal(err)
		}
		aliasBase := filepath.Join(aliasParent, "data")
		artifact = rewriteArtifactBase(t, artifact, realBase, aliasBase)
		writeReportJSON(t, filepath.Join(sessionDir, reportsDirectoryName, "latest.json"), artifact)

		latest, err := Latest(sessionDir)
		if err != nil {
			t.Fatalf("equivalent ancestor alias: %v", err)
		}
		if !sameRegularFile(latest.HTMLPath, originalHTML) {
			t.Fatalf("latest HTML did not resolve to the aliased artifact: %q", latest.HTMLPath)
		}
	})

	t.Run("direct reports-root ancestor alias", func(t *testing.T) {
		base := t.TempDir()
		sessionDir, artifact := generateClosedReport(t, base, "direct-reports-alias", version.SessionSchema)
		originalHTML := artifact.HTMLPath
		alias := filepath.Join(t.TempDir(), "reports-alias")
		if err := os.Symlink(filepath.Join(sessionDir, reportsDirectoryName), alias); err != nil {
			t.Fatal(err)
		}
		artifactName := filepath.Base(artifact.Directory)
		artifact.Directory = filepath.Join(alias, artifactName)
		artifact.SummaryPath = filepath.Join(artifact.Directory, filepath.Base(artifact.SummaryPath))
		artifact.MarkdownPath = filepath.Join(artifact.Directory, filepath.Base(artifact.MarkdownPath))
		artifact.HTMLPath = filepath.Join(artifact.Directory, filepath.Base(artifact.HTMLPath))
		writeReportJSON(t, filepath.Join(sessionDir, reportsDirectoryName, "latest.json"), artifact)

		latest, err := Latest(sessionDir)
		if err != nil {
			t.Fatalf("direct reports-root alias: %v", err)
		}
		if !sameRegularFile(latest.HTMLPath, originalHTML) {
			t.Fatalf("latest HTML did not resolve through direct reports alias: %q", latest.HTMLPath)
		}
	})

	t.Run("case alias in session and artifact paths", func(t *testing.T) {
		parent := t.TempDir()
		realBase := filepath.Join(parent, "CaseData")
		sessionDir, artifact := generateClosedReport(t, realBase, "CaseSession", version.SessionSchema)
		aliasBase := filepath.Join(parent, "casedata")
		realInfo, realErr := os.Stat(realBase)
		aliasInfo, aliasErr := os.Stat(aliasBase)
		if realErr != nil || aliasErr != nil || !os.SameFile(realInfo, aliasInfo) {
			t.Skip("filesystem is case-sensitive")
		}
		artifact = rewriteArtifactBase(t, artifact, realBase, aliasBase)
		writeReportJSON(t, filepath.Join(sessionDir, reportsDirectoryName, "latest.json"), artifact)
		aliasSession := filepath.Join(aliasBase, "sessions", "casesession")

		latest, err := Latest(aliasSession)
		if err != nil {
			t.Fatalf("equivalent case alias: %v", err)
		}
		if latest.SessionID != "CaseSession" {
			t.Fatalf("latest session=%q want CaseSession", latest.SessionID)
		}
	})
}

func TestLatestAcceptsHistoricalRelativeArtifactPathsFromAnotherWorkingDirectory(t *testing.T) {
	base := t.TempDir()
	sessionDir, artifact := generateClosedReport(t, base, "relative-history", version.SessionSchema)
	originalDirectory := artifact.Directory
	originalHTML := artifact.HTMLPath
	artifactName := filepath.Base(originalDirectory)
	relativeDirectory := filepath.Join(
		"relative-data",
		"sessions",
		artifact.SessionID,
		reportsDirectoryName,
		artifactName,
	)
	artifact.Directory = relativeDirectory
	artifact.SummaryPath = filepath.Join(relativeDirectory, filepath.Base(artifact.SummaryPath))
	artifact.MarkdownPath = filepath.Join(relativeDirectory, filepath.Base(artifact.MarkdownPath))
	artifact.HTMLPath = filepath.Join(relativeDirectory, filepath.Base(artifact.HTMLPath))
	writeReportJSON(t, filepath.Join(sessionDir, reportsDirectoryName, "latest.json"), artifact)
	writeReportJSON(t, filepath.Join(originalDirectory, "artifact.json"), artifact)

	originalWorkingDirectory, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Chdir(t.TempDir()); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := os.Chdir(originalWorkingDirectory); err != nil {
			t.Errorf("restore working directory: %v", err)
		}
	})

	latest, err := Latest(sessionDir)
	if err != nil {
		t.Fatalf("historical relative artifact from another working directory: %v", err)
	}
	if !sameRegularFile(latest.HTMLPath, originalHTML) {
		t.Fatalf("historical relative HTML resolved to %q want %q", latest.HTMLPath, originalHTML)
	}
}

func TestLatestRejectsTraversalBearingHistoricalRelativePaths(t *testing.T) {
	base := t.TempDir()
	sessionDir, artifact := generateClosedReport(t, base, "relative-traversal", version.SessionSchema)
	artifact.Directory = filepath.Join("..", "..", "outside", filepath.Base(artifact.Directory))
	writeReportJSON(t, filepath.Join(sessionDir, reportsDirectoryName, "latest.json"), artifact)
	if _, err := Latest(sessionDir); err == nil || !strings.Contains(err.Error(), "reports/<artifact> layout") {
		t.Fatalf("relative traversal error=%v", err)
	}
}

func TestLatestValidatesAndCrossChecksPersistedMetadata(t *testing.T) {
	tests := []struct {
		name       string
		mutate     func(Artifact) Artifact
		want       string
		persistent bool
	}{
		{
			name: "artifact schema",
			mutate: func(artifact Artifact) Artifact {
				artifact.Schema = "macpowerlab.report_artifact.v999"
				return artifact
			},
			want: "unsupported report artifact schema",
		},
		{
			name: "required timestamp",
			mutate: func(artifact Artifact) Artifact {
				artifact.GeneratedAt = time.Time{}
				return artifact
			},
			want: "no generation time",
		},
		{
			name: "artifact session identity",
			mutate: func(artifact Artifact) Artifact {
				artifact.SessionID = "another-session"
				return artifact
			},
			want: "does not match session",
		},
		{
			name: "summary schema",
			mutate: func(artifact Artifact) Artifact {
				artifact.Summary.Schema = "macpowerlab.session_summary.v999"
				return artifact
			},
			want: "unsupported report summary schema",
		},
		{
			name: "summary session identity",
			mutate: func(artifact Artifact) Artifact {
				artifact.Summary.Session.ID = "another-session"
				return artifact
			},
			want: "report summary session",
		},
		{
			name: "latest differs from immutable artifact",
			mutate: func(artifact Artifact) Artifact {
				artifact.Summary.SampleCount++
				return artifact
			},
			want: "does not match persisted artifact metadata",
		},
		{
			name: "immutable artifact schema",
			mutate: func(artifact Artifact) Artifact {
				artifact.Schema = "macpowerlab.report_artifact.v999"
				return artifact
			},
			want:       "unsupported report artifact schema",
			persistent: true,
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			base := t.TempDir()
			sessionDir, artifact := generateClosedReport(t, base, "metadata", version.SessionSchema)
			artifact = test.mutate(artifact)
			path := filepath.Join(sessionDir, reportsDirectoryName, "latest.json")
			if test.persistent {
				path = filepath.Join(artifact.Directory, "artifact.json")
			}
			writeReportJSON(t, path, artifact)
			if _, err := Latest(sessionDir); err == nil || !strings.Contains(err.Error(), test.want) {
				t.Fatalf("metadata validation error=%v want substring %q", err, test.want)
			}
		})
	}

	t.Run("persisted summary differs from inline summary", func(t *testing.T) {
		base := t.TempDir()
		sessionDir, artifact := generateClosedReport(t, base, "summary-mismatch", version.SessionSchema)
		summary := artifact.Summary
		summary.SampleCount++
		writeReportJSON(t, artifact.SummaryPath, summary)
		if _, err := Latest(sessionDir); err == nil || !strings.Contains(err.Error(), "does not match persisted report summary") {
			t.Fatalf("persisted summary mismatch error=%v", err)
		}
	})

	t.Run("historical blank embedded session schema", func(t *testing.T) {
		base := t.TempDir()
		sessionDir, _ := generateClosedReport(t, base, "historical", "")
		if _, err := Latest(sessionDir); err != nil {
			t.Fatalf("supported historical report: %v", err)
		}
	})

	t.Run("current session schema", func(t *testing.T) {
		base := t.TempDir()
		sessionDir, artifact := generateClosedReport(t, base, "session-schema", version.SessionSchema)
		session := artifact.Summary.Session
		session.Schema = "macpowerlab.session.v999"
		writeReportJSON(t, filepath.Join(sessionDir, "session.json"), session)
		if _, err := Latest(sessionDir); err == nil || !strings.Contains(err.Error(), "unsupported session schema") {
			t.Fatalf("unsupported current session schema error=%v", err)
		}
	})

	t.Run("current session directory identity", func(t *testing.T) {
		base := t.TempDir()
		sessionDir, artifact := generateClosedReport(t, base, "session-identity", version.SessionSchema)
		session := artifact.Summary.Session
		session.ID = "another-session"
		writeReportJSON(t, filepath.Join(sessionDir, "session.json"), session)
		if _, err := Latest(sessionDir); err == nil || !strings.Contains(err.Error(), "does not match the session directory identity") {
			t.Fatalf("current session identity error=%v", err)
		}
	})
}

func TestReportBoundsAreExactAndAggregationIsBounded(t *testing.T) {
	t.Run("JSON bytes", func(t *testing.T) {
		type payload struct {
			Value string `json:"value"`
		}
		empty, err := json.MarshalIndent(payload{}, "", "  ")
		if err != nil {
			t.Fatal(err)
		}
		value := strings.Repeat("x", int(maxReportMetadata)-len(empty))
		atLimit, err := marshalBoundedReportJSON(payload{Value: value}, maxReportMetadata)
		if err != nil {
			t.Fatalf("exact report JSON limit: %v", err)
		}
		if int64(len(atLimit)) != maxReportMetadata {
			t.Fatalf("encoded report bytes=%d want=%d", len(atLimit), maxReportMetadata)
		}
		if _, err := marshalBoundedReportJSON(payload{Value: value + "x"}, maxReportMetadata); err == nil ||
			!strings.Contains(err.Error(), "exceeds") {
			t.Fatalf("over-limit report JSON error=%v", err)
		}
	})

	t.Run("warning bytes and count", func(t *testing.T) {
		warnings := make(map[string]struct{})
		if err := addReportWarning(warnings, strings.Repeat("w", maxReportWarningBytes)); err != nil {
			t.Fatalf("warning at byte limit: %v", err)
		}
		if err := addReportWarning(warnings, strings.Repeat("w", maxReportWarningBytes+1)); err == nil {
			t.Fatal("warning over byte limit was accepted")
		}
		padded := strings.Repeat(" ", 4096) + "owned-warning" + strings.Repeat(" ", 4096)
		trimmedView := strings.TrimSpace(padded)
		if err := addReportWarning(warnings, padded); err != nil {
			t.Fatalf("padded warning: %v", err)
		}
		for warning := range warnings {
			if warning == trimmedView && unsafe.StringData(warning) == unsafe.StringData(trimmedView) {
				t.Fatal("retained warning aliases the padded source allocation")
			}
		}
		warnings = make(map[string]struct{})
		for index := 0; index < maxReportWarnings; index++ {
			if err := addReportWarning(warnings, fmt.Sprintf("warning-%03d", index)); err != nil {
				t.Fatalf("warning %d at count limit: %v", index, err)
			}
		}
		if err := addReportWarning(warnings, "one-too-many"); err == nil {
			t.Fatal("warning over count limit was accepted")
		}
	})

	for _, limit := range []struct {
		name string
		max  int
	}{
		{"applications", maxReportUniqueApps},
		{"benchmark runs", maxReportTestRuns},
	} {
		t.Run(limit.name, func(t *testing.T) {
			items := make(map[string]int, limit.max)
			for index := 0; index < limit.max; index++ {
				key := fmt.Sprintf("item-%04d", index)
				if err := reserveReportKey(items, key, limit.name, limit.max); err != nil {
					t.Fatalf("key %d at count limit: %v", index, err)
				}
				items[key] = index
			}
			if err := reserveReportKey(items, "one-too-many", limit.name, limit.max); err == nil {
				t.Fatal("key over count limit was accepted")
			}
		})
	}
}

func TestGenerateRejectsOversizedRetainedRecordWithoutPublishing(t *testing.T) {
	base := t.TempDir()
	session := model.Session{Schema: version.SessionSchema, ID: "oversized-record", StartedAt: time.Now()}
	st, err := store.NewSession(base, session, false)
	if err != nil {
		t.Fatal(err)
	}
	if err := st.WriteTestRun(model.TestRun{
		Schema:    version.TestRunSchema,
		ID:        "large",
		SessionID: session.ID,
		StartedAt: session.StartedAt,
		Error:     strings.Repeat("x", maxReportRetainedRecord),
	}); err != nil {
		t.Fatal(err)
	}
	if err := st.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err := Generate(st.Dir); err == nil || !strings.Contains(err.Error(), "retained report limit") {
		t.Fatalf("oversized retained record error=%v", err)
	}
	if _, err := os.Lstat(filepath.Join(st.Dir, reportsDirectoryName)); !os.IsNotExist(err) {
		t.Fatalf("oversized report partially published: %v", err)
	}
}

func TestWriteArtifactChecksBothMetadataBoundsBeforePublication(t *testing.T) {
	base := t.TempDir()
	session := model.Session{Schema: version.SessionSchema, ID: "artifact-bound", StartedAt: time.Now()}
	st, err := store.NewSession(base, session, false)
	if err != nil {
		t.Fatal(err)
	}
	if err := st.Close(); err != nil {
		t.Fatal(err)
	}
	snapshot, err := store.SnapshotDir(st.Dir)
	if err != nil {
		t.Fatal(err)
	}
	summary := model.SessionSummary{
		Schema: version.SummarySchema,
		Session: model.Session{
			Schema:    version.SessionSchema,
			ID:        session.ID,
			StartedAt: session.StartedAt,
			Metadata:  map[string]string{"payload": ""},
		},
	}
	empty, err := json.MarshalIndent(summary, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	summary.Session.Metadata["payload"] = strings.Repeat("x", int(maxReportMetadata)-len(empty))
	atLimit, err := marshalBoundedReportJSON(summary, maxReportMetadata)
	if err != nil {
		t.Fatalf("summary at report-reader limit: %v", err)
	}
	if int64(len(atLimit)) != maxReportMetadata {
		t.Fatalf("summary bytes=%d want=%d", len(atLimit), maxReportMetadata)
	}

	if _, err := writeArtifact(snapshot, summary); err == nil || !strings.Contains(err.Error(), "bounded report artifact") {
		t.Fatalf("artifact wrapper over reader limit error=%v", err)
	}
	if _, err := os.Lstat(filepath.Join(st.Dir, reportsDirectoryName)); !os.IsNotExist(err) {
		t.Fatalf("over-limit artifact partially published: %v", err)
	}
}

func generateClosedReport(t *testing.T, base, id, sessionSchema string) (string, Artifact) {
	t.Helper()
	session := model.Session{Schema: sessionSchema, ID: id, StartedAt: time.Unix(1_700_000_000, 0).UTC()}
	st, err := store.NewSession(base, session, false)
	if err != nil {
		t.Fatal(err)
	}
	if err := st.Close(); err != nil {
		t.Fatal(err)
	}
	artifact, err := Generate(st.Dir)
	if err != nil {
		t.Fatal(err)
	}
	return st.Dir, artifact
}

func rewriteArtifactBase(t *testing.T, artifact Artifact, oldBase, newBase string) Artifact {
	t.Helper()
	rewrite := func(path string) string {
		if path != oldBase && !strings.HasPrefix(path, oldBase+string(filepath.Separator)) {
			t.Fatalf("artifact path %q is not below %q", path, oldBase)
		}
		return newBase + strings.TrimPrefix(path, oldBase)
	}
	artifact.Directory = rewrite(artifact.Directory)
	artifact.SummaryPath = rewrite(artifact.SummaryPath)
	artifact.MarkdownPath = rewrite(artifact.MarkdownPath)
	artifact.HTMLPath = rewrite(artifact.HTMLPath)
	return artifact
}

func writeReportJSON(t *testing.T, path string, value any) {
	t.Helper()
	data, err := json.MarshalIndent(value, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, data, 0o600); err != nil {
		t.Fatal(err)
	}
}

func readReportJSON(t *testing.T, path string, value any) {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(data, value); err != nil {
		t.Fatal(err)
	}
}

func writeLegacySummaryFixture(
	t *testing.T,
	base, id, sessionSchema, summarySchema string,
	started time.Time,
	peak float64,
	modified time.Time,
) string {
	t.Helper()
	st, err := store.NewSession(base, model.Session{Schema: sessionSchema, ID: id, StartedAt: started}, false)
	if err != nil {
		t.Fatal(err)
	}
	if err := st.Close(); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(st.Dir, "summary.json")
	writeReportJSON(t, path, model.SessionSummary{
		Schema:           summarySchema,
		Session:          st.Session,
		PeakPrimaryLoadW: peak,
	})
	if err := os.Chtimes(path, modified, modified); err != nil {
		t.Fatal(err)
	}
	return st.Dir
}

func writeJSONLFixture(t *testing.T, path string, value any) {
	t.Helper()
	writeJSONLFixtures(t, path, value)
}

func writeJSONLFixtures(t *testing.T, path string, values ...any) {
	t.Helper()
	var data []byte
	for _, value := range values {
		encoded, err := json.Marshal(value)
		if err != nil {
			t.Fatal(err)
		}
		data = append(data, encoded...)
		data = append(data, '\n')
	}
	if err := os.WriteFile(path, data, 0o600); err != nil {
		t.Fatal(err)
	}
}

func TestMaximumBatteryTemperature(t *testing.T) {
	for _, tc := range []struct {
		name     string
		readings []string
		want     string
	}{
		{"missing", []string{`{}`, `{"temperature_c":null}`, `{"virtual_temperature_c":30}`}, "n/a"},
		{"negative", []string{`{"temperature_c":-5}`, `{"temperature_c":-2}`}, "-2.00 °C"},
		{"mixed", []string{`{}`, `{"temperature_c":-3}`, `{}`}, "-3.00 °C"},
		{"zero", []string{`{"temperature_c":-2}`, `{"temperature_c":0}`, `{}`}, "0.00 °C"},
		{"positive", []string{`{"temperature_c":30}`, `{}`, `{"temperature_c":20}`}, "30.00 °C"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			base := t.TempDir()
			start := time.Unix(1700000000, 0)
			writeLegacySummaryFixture(t, base, "old", "", "", start, 10, start)
			dir := writeLegacySummaryFixture(t, base, "new", version.SessionSchema, version.SummarySchema, start.Add(time.Hour), 20, start.Add(time.Hour))
			var samples []any
			for i, battery := range tc.readings {
				samples = append(samples, map[string]any{"timestamp": start.Add(time.Hour + time.Duration(i)*time.Second), "battery": json.RawMessage(battery)})
			}
			writeJSONLFixtures(t, filepath.Join(dir, "samples.jsonl"), samples...)
			if _, err := Generate(dir); err != nil {
				t.Fatal(err)
			}
			artifact, err := Latest(dir)
			if err != nil {
				t.Fatal(err)
			}
			if got := maxTemperature(artifact.Summary, " °C"); got != tc.want {
				t.Fatalf("readback=%s want %s", got, tc.want)
			}
			comparison, err := CompareLatest(base)
			if err != nil {
				t.Fatal(err)
			}
			for path, want := range map[string]string{
				artifact.MarkdownPath: "Max battery temperature: " + tc.want,
				artifact.HTMLPath:     `Max battery temp<div class="value">` + tc.want + "</div>",
				comparison:            "| Max temperature C | n/a | " + strings.TrimSuffix(tc.want, " °C") + " | n/a |",
			} {
				data, err := os.ReadFile(path)
				if err != nil {
					t.Fatal(err)
				}
				if !strings.Contains(string(data), want) {
					t.Errorf("%s missing %q", path, want)
				}
			}
		})
	}
}
