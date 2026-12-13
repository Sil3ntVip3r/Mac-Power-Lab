// Package report aggregates session JSONL into stable JSON, Markdown, and HTML.
package report

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"html/template"
	"io"
	"math"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/Sil3ntVip3r/Mac-Power-Lab/internal/model"
	"github.com/Sil3ntVip3r/Mac-Power-Lab/internal/store"
	"github.com/Sil3ntVip3r/Mac-Power-Lab/internal/version"
)

const maxIntegrationGap = 30 * time.Second

const reportsDirectoryName = "reports"

const (
	maxReportMetadata       = 4 << 20
	maxReportRetainedRecord = 16 << 10
	maxReportWarningBytes   = 2 << 10
	maxReportWarnings       = 512
	maxReportUniqueApps     = 4096
	maxReportTestRuns       = 1024
)

// Artifact describes one immutable, cumulative report snapshot. Every report
// has its own timestamped directory and files; latest.json is only a pointer to
// the newest artifact and never replaces historical output.
type Artifact struct {
	Schema       string               `json:"schema"`
	GeneratedAt  time.Time            `json:"generated_at"`
	DataThrough  time.Time            `json:"data_through"`
	SessionID    string               `json:"session_id"`
	Directory    string               `json:"directory"`
	SummaryPath  string               `json:"summary_path"`
	MarkdownPath string               `json:"markdown_path"`
	HTMLPath     string               `json:"html_path"`
	Summary      model.SessionSummary `json:"summary"`
}

type reportDocument struct {
	model.SessionSummary
	GeneratedAt time.Time
	DataThrough time.Time
}

type sampleAccumulator struct {
	first             time.Time
	last              time.Time
	previous          *model.PowerSample
	sumLoad           float64
	sumDraw           float64
	loadWattSeconds   float64
	drawWattSeconds   float64
	integratedSeconds float64
	dischargedWh      float64
	chargedWh         float64
	skippedGaps       int
	batteryGaps       int
}

// Generate creates an immutable timestamped report from a closed or externally
// selected session directory. The report is cumulative through the captured
// byte boundaries returned by store.SnapshotDir.
func Generate(sessionDir string) (Artifact, error) {
	snapshot, err := store.SnapshotDir(sessionDir)
	if err != nil {
		return Artifact{}, err
	}
	return GenerateSnapshot(snapshot)
}

// GenerateSnapshot aggregates exactly the records present at snapshot capture.
// The underlying JSONL files may continue growing while this function runs.
func GenerateSnapshot(snapshot store.SessionSnapshot) (Artifact, error) {
	var artifact Artifact
	if strings.TrimSpace(snapshot.Dir) == "" {
		return artifact, errors.New("session snapshot directory is required")
	}
	if snapshot.CapturedAt.IsZero() {
		return artifact, errors.New("session snapshot capture time is required")
	}

	summary, err := aggregateSnapshot(snapshot)
	if err != nil {
		return artifact, err
	}
	return writeArtifact(snapshot, summary)
}

func aggregateSnapshot(snapshot store.SessionSnapshot) (model.SessionSummary, error) {
	var summary model.SessionSummary
	session, err := readSession(snapshot)
	if err != nil {
		return summary, err
	}
	if err := validateReportSession(session, snapshot.Dir); err != nil {
		return summary, err
	}
	summary.Schema = version.SummarySchema
	summary.Session = session

	accumulator := sampleAccumulator{}
	warningSet := make(map[string]struct{})
	if err := readSnapshotJSONL[model.PowerSample](snapshot, "samples.jsonl", func(sample model.PowerSample) error {
		if sample.Schema != "" && sample.Schema != version.PowerSampleSchema {
			return fmt.Errorf("unsupported sample schema %q", sample.Schema)
		}
		if sample.SessionID != "" && sample.SessionID != session.ID {
			return fmt.Errorf("sample session %q does not match session %q", sample.SessionID, session.ID)
		}
		if sample.Timestamp.IsZero() {
			return errors.New("sample timestamp is required")
		}
		if accumulator.previous != nil && !sample.Timestamp.After(accumulator.previous.Timestamp) {
			return fmt.Errorf(
				"sample timestamp must advance beyond %s: %s",
				accumulator.previous.Timestamp,
				sample.Timestamp,
			)
		}
		summary.SampleCount++
		accumulator.observe(sample)
		if sample.PrimaryLoadW > summary.PeakPrimaryLoadW {
			summary.PeakPrimaryLoadW = sample.PrimaryLoadW
		}
		draw := math.Max(0, -sample.Battery.NetWatts)
		if draw > summary.PeakBatteryDrawW {
			summary.PeakBatteryDrawW = draw
		}
		if sample.Battery.NetWatts > summary.PeakChargeW {
			summary.PeakChargeW = sample.Battery.NetWatts
		}
		if sample.Battery.HasTemperatureC() && (!summary.HasMaxBatteryTempC() || sample.Battery.TemperatureC > summary.MaxBatteryTempC) {
			summary.SetMaxBatteryTempC(sample.Battery.TemperatureC)
		}
		for _, warning := range sample.Warnings {
			if err := addReportWarning(warningSet, warning); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		return summary, fmt.Errorf("read power samples: %w", err)
	}

	summary.DurationSeconds = accumulator.durationSeconds()
	summary.AveragePrimaryLoadW = accumulator.averageLoad(summary.SampleCount)
	summary.AverageBatteryDrawW = accumulator.averageDraw(summary.SampleCount)
	summary.EnergyDischargedWh = accumulator.dischargedWh
	summary.EnergyChargedWh = accumulator.chargedWh
	if accumulator.skippedGaps > 0 {
		if err := addReportWarning(warningSet, fmt.Sprintf(
			"energy integration skipped %d sample gap(s) longer than %s",
			accumulator.skippedGaps,
			maxIntegrationGap,
		)); err != nil {
			return summary, err
		}
	}
	if accumulator.batteryGaps > 0 {
		if err := addReportWarning(warningSet, fmt.Sprintf(
			"energy integration skipped %d mandatory battery continuity gap(s)",
			accumulator.batteryGaps,
		)); err != nil {
			return summary, err
		}
	}

	topApps, err := readTopApps(snapshot, 20)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return summary, fmt.Errorf("read application attribution: %w", err)
	}
	summary.TopApps = topApps

	testRuns, err := readFinalTestRuns(snapshot, session.ID)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return summary, fmt.Errorf("read benchmark runs: %w", err)
	}
	summary.TestRuns = testRuns

	if err := readSnapshotJSONL[model.Event](snapshot, "events.jsonl", func(event model.Event) error {
		if event.Schema != "" && event.Schema != version.EventSchema {
			return fmt.Errorf("unsupported event schema %q", event.Schema)
		}
		if event.SessionID != "" && event.SessionID != session.ID {
			return fmt.Errorf("event session %q does not match session %q", event.SessionID, session.ID)
		}
		if event.Type == "collector_error" || event.Type == "warning" {
			message := strings.TrimSpace(event.Message)
			if message != "" {
				if err := addReportWarning(warningSet, event.Type+": "+message); err != nil {
					return err
				}
			}
		}
		return nil
	}); err != nil && !errors.Is(err, os.ErrNotExist) {
		return summary, fmt.Errorf("read session events: %w", err)
	}

	summary.Warnings = make([]string, 0, len(warningSet))
	for warning := range warningSet {
		summary.Warnings = append(summary.Warnings, warning)
	}
	sort.Strings(summary.Warnings)
	return summary, nil
}

func addReportWarning(set map[string]struct{}, warning string) error {
	warning = strings.TrimSpace(warning)
	if warning == "" {
		return nil
	}
	if len(warning) > maxReportWarningBytes {
		return fmt.Errorf("report warning exceeds %d bytes", maxReportWarningBytes)
	}
	if _, exists := set[warning]; exists {
		return nil
	}
	if len(set) >= maxReportWarnings {
		return fmt.Errorf("report warning count exceeds %d", maxReportWarnings)
	}
	// TrimSpace may return a small view backed by the entire scanner-sized input.
	// Retain an owned copy so the byte limit also bounds live aggregation memory.
	warning = strings.Clone(warning)
	set[warning] = struct{}{}
	return nil
}

func validateRetainedReportRecord(name string, value any) error {
	data, err := json.Marshal(value)
	if err != nil {
		return fmt.Errorf("marshal %s: %w", name, err)
	}
	if len(data) > maxReportRetainedRecord {
		return fmt.Errorf("%s exceeds retained report limit of %d bytes", name, maxReportRetainedRecord)
	}
	return nil
}

func reserveReportKey[T any](items map[string]T, key, name string, max int) error {
	if _, exists := items[key]; exists {
		return nil
	}
	if len(items) >= max {
		return fmt.Errorf("%s unique-key count exceeds %d", name, max)
	}
	return nil
}

func readSnapshotJSONL[T any](snapshot store.SessionSnapshot, name string, fn func(T) error) error {
	return store.ReadSnapshotJSONL(snapshot, name, fn)
}

func writeArtifact(snapshot store.SessionSnapshot, summary model.SessionSummary) (_ Artifact, retErr error) {
	if err := snapshot.Verify(); err != nil {
		return Artifact{}, fmt.Errorf("verify report snapshot: %w", err)
	}
	summaryJSON, err := marshalBoundedReportJSON(summary, maxReportMetadata)
	if err != nil {
		return Artifact{}, fmt.Errorf("encode bounded report summary: %w", err)
	}
	reportsRoot := filepath.Join(snapshot.Dir, reportsDirectoryName)
	localCapture := snapshot.CapturedAt.Local()
	directoryStamp := localCapture.Format("20060102_150405.000000000-0700")
	fileStamp := localCapture.Format("20060102_150405-0700")
	finalDir, err := uniqueReportDirectory(reportsRoot, directoryStamp)
	if err != nil {
		return Artifact{}, err
	}
	summaryName := "MacPowerLab_Summary_" + fileStamp + ".json"
	markdownName := "MacPowerLab_Report_" + fileStamp + ".md"
	htmlName := "MacPowerLab_Report_" + fileStamp + ".html"
	artifact := Artifact{
		Schema:       version.ReportArtifactSchema,
		GeneratedAt:  time.Now(),
		DataThrough:  snapshot.CapturedAt,
		SessionID:    summary.Session.ID,
		Directory:    finalDir,
		SummaryPath:  filepath.Join(finalDir, summaryName),
		MarkdownPath: filepath.Join(finalDir, markdownName),
		HTMLPath:     filepath.Join(finalDir, htmlName),
		Summary:      summary,
	}
	document := reportDocument{
		SessionSummary: summary,
		GeneratedAt:    artifact.GeneratedAt,
		DataThrough:    artifact.DataThrough,
	}
	artifactJSON, err := marshalBoundedReportJSON(artifact, maxReportMetadata)
	if err != nil {
		return Artifact{}, fmt.Errorf("encode bounded report artifact: %w", err)
	}
	reportsDirectory, err := openPrivateReportDirectory(reportsRoot)
	if err != nil {
		return Artifact{}, err
	}
	defer reportsDirectory.close()
	if err := reportsDirectory.verify(); err != nil {
		return Artifact{}, err
	}

	tempDir, err := os.MkdirTemp(reportsRoot, ".building-*")
	if err != nil {
		return Artifact{}, fmt.Errorf("create report staging directory: %w", err)
	}
	tempInfo, err := os.Lstat(tempDir)
	if err != nil {
		return Artifact{}, fmt.Errorf("inspect report staging directory: %w", err)
	}
	defer func() {
		if retErr != nil {
			removeAllReportDirectoryIfSame(tempDir, tempInfo)
		}
	}()

	if err := atomicWrite(filepath.Join(tempDir, summaryName), summaryJSON, 0o600); err != nil {
		return Artifact{}, err
	}
	if err := writeMarkdown(filepath.Join(tempDir, markdownName), document); err != nil {
		return Artifact{}, err
	}
	if err := writeHTML(filepath.Join(tempDir, htmlName), document); err != nil {
		return Artifact{}, err
	}
	if err := atomicWrite(filepath.Join(tempDir, "artifact.json"), artifactJSON, 0o600); err != nil {
		return Artifact{}, err
	}
	if err := errors.Join(snapshot.Verify(), reportsDirectory.verify()); err != nil {
		return Artifact{}, fmt.Errorf("verify report destination before publish: %w", err)
	}
	if err := os.Rename(tempDir, finalDir); err != nil {
		return Artifact{}, fmt.Errorf("publish report snapshot: %w", err)
	}
	publishedDirectory, err := openExistingReportDirectory(finalDir)
	if err != nil {
		return Artifact{}, fmt.Errorf("pin published report directory: %w", err)
	}
	defer publishedDirectory.close()
	if err := errors.Join(snapshot.Verify(), reportsDirectory.verify(), publishedDirectory.verify()); err != nil {
		return Artifact{}, err
	}
	if err := atomicWrite(filepath.Join(reportsRoot, "latest.json"), artifactJSON, 0o600); err != nil {
		return artifact, fmt.Errorf("write latest report pointer: %w", err)
	}
	if err := errors.Join(snapshot.Verify(), reportsDirectory.verify(), publishedDirectory.verify()); err != nil {
		return artifact, fmt.Errorf("verify report after latest publication: %w", err)
	}
	return artifact, nil
}

func uniqueReportDirectory(root, stamp string) (string, error) {
	for index := 0; index < 1000; index++ {
		name := stamp
		if index > 0 {
			name = fmt.Sprintf("%s-%03d", stamp, index)
		}
		path := filepath.Join(root, name)
		_, err := os.Lstat(path)
		switch {
		case errors.Is(err, os.ErrNotExist):
			return path, nil
		case err != nil:
			return "", err
		}
	}
	return "", errors.New("could not allocate unique report directory")
}

// Directory pinning supplies identity checkpoints around path-based operations.
// It does not make those operations an atomic openat/no-follow transaction.
type pinnedReportDirectory struct {
	path           string
	file           *os.File
	info           os.FileInfo
	requirePrivate bool
}

func openPrivateReportDirectory(path string) (*pinnedReportDirectory, error) {
	err := os.Mkdir(path, 0o700)
	if err != nil && !errors.Is(err, os.ErrExist) {
		return nil, fmt.Errorf("create reports directory: %w", err)
	}
	expected, err := os.Lstat(path)
	if err != nil {
		return nil, fmt.Errorf("inspect reports directory: %w", err)
	}
	if expected.Mode()&os.ModeSymlink != 0 || !expected.IsDir() {
		return nil, errors.New("reports path must be a real directory, not a symlink or other file")
	}
	directory, err := os.Open(path)
	if err != nil {
		return nil, fmt.Errorf("open reports directory: %w", err)
	}
	actual, err := directory.Stat()
	if err != nil {
		_ = directory.Close()
		return nil, fmt.Errorf("stat reports directory: %w", err)
	}
	if !actual.IsDir() || !os.SameFile(expected, actual) {
		_ = directory.Close()
		return nil, errors.New("reports directory changed while opening")
	}
	if err := directory.Chmod(0o700); err != nil {
		_ = directory.Close()
		return nil, fmt.Errorf("set reports directory permissions: %w", err)
	}
	actual, err = directory.Stat()
	if err != nil {
		_ = directory.Close()
		return nil, fmt.Errorf("verify reports directory permissions: %w", err)
	}
	if actual.Mode().Perm() != 0o700 {
		_ = directory.Close()
		return nil, fmt.Errorf("reports directory must be private (0700), got %04o", actual.Mode().Perm())
	}
	result := &pinnedReportDirectory{path: path, file: directory, info: actual, requirePrivate: true}
	if err := result.verify(); err != nil {
		_ = directory.Close()
		return nil, err
	}
	return result, nil
}

func (directory *pinnedReportDirectory) verify() error {
	if directory == nil || directory.file == nil || directory.info == nil {
		return errors.New("reports directory is not pinned")
	}
	current, err := os.Lstat(directory.path)
	if err != nil {
		return fmt.Errorf("reinspect reports directory: %w", err)
	}
	if current.Mode()&os.ModeSymlink != 0 || !current.IsDir() || !os.SameFile(directory.info, current) {
		return errors.New("reports directory changed identity")
	}
	opened, err := directory.file.Stat()
	if err != nil {
		return fmt.Errorf("restat reports directory: %w", err)
	}
	if !os.SameFile(directory.info, opened) {
		return errors.New("reports directory changed identity")
	}
	if directory.requirePrivate && opened.Mode().Perm() != 0o700 {
		return errors.New("reports directory changed private permissions")
	}
	return nil
}

func (directory *pinnedReportDirectory) close() {
	if directory != nil && directory.file != nil {
		_ = directory.file.Close()
	}
}

func openExistingReportDirectory(path string) (*pinnedReportDirectory, error) {
	expected, err := os.Lstat(path)
	if err != nil {
		return nil, err
	}
	if expected.Mode()&os.ModeSymlink != 0 || !expected.IsDir() {
		return nil, errors.New("reports path must be a real directory, not a symlink or other file")
	}
	directory, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	actual, err := directory.Stat()
	if err != nil {
		_ = directory.Close()
		return nil, err
	}
	if !actual.IsDir() || !os.SameFile(expected, actual) {
		_ = directory.Close()
		return nil, errors.New("reports directory changed while opening")
	}
	result := &pinnedReportDirectory{path: path, file: directory, info: actual}
	if err := result.verify(); err != nil {
		_ = directory.Close()
		return nil, err
	}
	return result, nil
}

func readPinnedRegularFile(path string, max int64) ([]byte, error) {
	data, _, err := readPinnedRegularFileWithInfo(path, max)
	return data, err
}

func readPinnedRegularFileWithInfo(path string, max int64) ([]byte, os.FileInfo, error) {
	expected, err := os.Lstat(path)
	if err != nil {
		return nil, nil, err
	}
	if !expected.Mode().IsRegular() {
		return nil, nil, fmt.Errorf("path must be a regular file, not a symlink or other file: %s", path)
	}
	if expected.Size() > max {
		return nil, nil, fmt.Errorf("file exceeds %d bytes: %s", max, path)
	}
	file, err := os.Open(path)
	if err != nil {
		return nil, nil, err
	}
	defer file.Close()
	actual, err := file.Stat()
	if err != nil {
		return nil, nil, err
	}
	if !actual.Mode().IsRegular() || !os.SameFile(expected, actual) {
		return nil, nil, fmt.Errorf("regular file changed while opening: %s", path)
	}
	data, err := io.ReadAll(io.LimitReader(file, max+1))
	if err != nil {
		return nil, nil, err
	}
	if int64(len(data)) > max {
		return nil, nil, fmt.Errorf("file exceeds %d bytes: %s", max, path)
	}
	current, err := os.Lstat(path)
	if err != nil {
		return nil, nil, err
	}
	if !current.Mode().IsRegular() || !os.SameFile(actual, current) {
		return nil, nil, fmt.Errorf("regular file changed after reading: %s", path)
	}
	return data, current, nil
}

func validateReportPath(root *pinnedReportDirectory, path string, wantDirectory bool) (string, error) {
	if err := root.verify(); err != nil {
		return "", err
	}
	if strings.TrimSpace(path) == "" {
		return "", errors.New("path is empty")
	}
	path, err := filepath.Abs(filepath.Clean(path))
	if err != nil {
		return "", err
	}
	if err := rejectManagedReportSymlinks(root, path); err != nil {
		return "", err
	}
	resolved, err := filepath.EvalSymlinks(path)
	if err != nil {
		return "", err
	}
	resolved, err = filepath.Abs(filepath.Clean(resolved))
	if err != nil {
		return "", err
	}
	target, err := os.Lstat(resolved)
	if err != nil {
		return "", err
	}
	if target.Mode()&os.ModeSymlink != 0 {
		return "", fmt.Errorf("resolved report path contains symlink: %s", resolved)
	}
	if (wantDirectory && !target.IsDir()) || (!wantDirectory && !target.Mode().IsRegular()) {
		return "", fmt.Errorf("report path has unexpected file type; expected regular file=%t: %s", !wantDirectory, resolved)
	}
	if wantDirectory && os.SameFile(root.info, target) {
		return "", errors.New("path is the reports directory, not an artifact beneath it")
	}

	current := resolved
	if !wantDirectory {
		current = filepath.Dir(resolved)
	}
	for {
		info, statErr := os.Lstat(current)
		if statErr != nil {
			return "", statErr
		}
		if info.Mode()&os.ModeSymlink != 0 {
			return "", fmt.Errorf("report path contains symlink: %s", current)
		}
		if !info.IsDir() {
			return "", fmt.Errorf("report path parent is not a directory: %s", current)
		}
		if os.SameFile(root.info, info) {
			if err := root.verify(); err != nil {
				return "", err
			}
			return resolved, nil
		}
		parent := filepath.Dir(current)
		if parent == current {
			break
		}
		current = parent
	}
	return "", errors.New("path is outside the reports directory")
}

func rejectManagedReportSymlinks(root *pinnedReportDirectory, path string) error {
	return inspectReportSymlinkResolution(root, path, 0)
}

func inspectReportSymlinkResolution(root *pinnedReportDirectory, path string, depth int) error {
	if depth > 255 {
		return errors.New("report path has too many symbolic links")
	}
	path, err := filepath.Abs(filepath.Clean(path))
	if err != nil {
		return err
	}
	volume := filepath.VolumeName(path)
	remaining := strings.TrimPrefix(path, volume)
	remaining = strings.TrimPrefix(remaining, string(filepath.Separator))
	parts := strings.Split(remaining, string(filepath.Separator))
	current := volume + string(filepath.Separator)
	for index, part := range parts {
		if part == "" {
			continue
		}
		current = filepath.Join(current, part)
		info, err := os.Lstat(current)
		if err != nil {
			return err
		}
		if info.Mode()&os.ModeSymlink == 0 {
			if index < len(parts)-1 && !info.IsDir() {
				return fmt.Errorf("report path parent is not a directory: %s", current)
			}
			continue
		}
		inside, err := directoryPhysicallyWithin(root, filepath.Dir(current))
		if err != nil {
			return err
		}
		if inside {
			return fmt.Errorf("report path contains symlink: %s", current)
		}
		target, err := os.Readlink(current)
		if err != nil {
			return err
		}
		if !filepath.IsAbs(target) {
			target = filepath.Join(filepath.Dir(current), target)
		}
		if index+1 < len(parts) {
			target = filepath.Join(append([]string{target}, parts[index+1:]...)...)
		}
		return inspectReportSymlinkResolution(root, target, depth+1)
	}
	return nil
}

func directoryPhysicallyWithin(root *pinnedReportDirectory, path string) (bool, error) {
	path, err := filepath.Abs(filepath.Clean(path))
	if err != nil {
		return false, err
	}
	for {
		info, err := os.Stat(path)
		if err != nil {
			return false, err
		}
		if !info.IsDir() {
			return false, fmt.Errorf("report path parent is not a directory: %s", path)
		}
		if os.SameFile(root.info, info) {
			return true, nil
		}
		parent := filepath.Dir(path)
		if parent == path {
			return false, nil
		}
		path = parent
	}
}

func validateArtifactMember(
	reportsDirectory, artifactDirectory *pinnedReportDirectory,
	path, name string,
) (string, error) {
	path, err := validateReportPath(reportsDirectory, path, false)
	if err != nil {
		return "", err
	}
	parent, err := openExistingReportDirectory(filepath.Dir(path))
	if err != nil {
		return "", fmt.Errorf("open %s parent: %w", name, err)
	}
	defer parent.close()
	if !os.SameFile(artifactDirectory.info, parent.info) {
		return "", fmt.Errorf("%s is outside its artifact directory", name)
	}
	if err := errors.Join(reportsDirectory.verify(), artifactDirectory.verify(), parent.verify()); err != nil {
		return "", err
	}
	return path, nil
}

func validateArtifactPaths(
	reportsDirectory *pinnedReportDirectory,
	artifact Artifact,
) (Artifact, *pinnedReportDirectory, error) {
	directory, err := validateReportPath(reportsDirectory, artifact.Directory, true)
	if err != nil {
		return artifact, nil, fmt.Errorf("report directory: %w", err)
	}
	artifactDirectory, err := openExistingReportDirectory(directory)
	if err != nil {
		return artifact, nil, fmt.Errorf("open report artifact directory: %w", err)
	}
	artifact.Directory = directory
	paths := []struct {
		name  string
		value string
		set   func(string)
	}{
		{"summary", artifact.SummaryPath, func(value string) { artifact.SummaryPath = value }},
		{"Markdown", artifact.MarkdownPath, func(value string) { artifact.MarkdownPath = value }},
		{"HTML", artifact.HTMLPath, func(value string) { artifact.HTMLPath = value }},
	}
	for _, item := range paths {
		path, validateErr := validateArtifactMember(reportsDirectory, artifactDirectory, item.value, item.name)
		if validateErr != nil {
			artifactDirectory.close()
			return artifact, nil, fmt.Errorf("report %s: %w", item.name, validateErr)
		}
		item.set(path)
	}
	return artifact, artifactDirectory, nil
}

func resolveHistoricalArtifactPaths(reportsRoot string, artifact Artifact) (Artifact, error) {
	if !filepath.IsAbs(artifact.Directory) {
		clean := filepath.Clean(artifact.Directory)
		name := filepath.Base(clean)
		if !cleanReportPathComponent(name) || filepath.Base(filepath.Dir(clean)) != reportsDirectoryName {
			return artifact, errors.New("relative historical report directory does not match the reports/<artifact> layout")
		}
		artifact.Directory = filepath.Join(reportsRoot, name)
	}
	artifactName := filepath.Base(filepath.Clean(artifact.Directory))
	paths := []struct {
		name  string
		value string
		set   func(string)
	}{
		{"summary", artifact.SummaryPath, func(value string) { artifact.SummaryPath = value }},
		{"Markdown", artifact.MarkdownPath, func(value string) { artifact.MarkdownPath = value }},
		{"HTML", artifact.HTMLPath, func(value string) { artifact.HTMLPath = value }},
	}
	for _, item := range paths {
		if filepath.IsAbs(item.value) {
			continue
		}
		clean := filepath.Clean(item.value)
		name := filepath.Base(clean)
		if !cleanReportPathComponent(name) || filepath.Base(filepath.Dir(clean)) != artifactName {
			return artifact, fmt.Errorf(
				"relative historical report %s does not match the artifact/<file> layout",
				item.name,
			)
		}
		item.set(filepath.Join(artifact.Directory, name))
	}
	return artifact, nil
}

func cleanArtifactPathSpellings(artifact Artifact) (Artifact, error) {
	paths := []*string{
		&artifact.Directory,
		&artifact.SummaryPath,
		&artifact.MarkdownPath,
		&artifact.HTMLPath,
	}
	for _, value := range paths {
		clean, err := filepath.Abs(filepath.Clean(*value))
		if err != nil {
			return artifact, err
		}
		*value = clean
	}
	return artifact, nil
}

func cleanReportPathComponent(name string) bool {
	return strings.TrimSpace(name) != "" && strings.IndexByte(name, 0) < 0 &&
		name != "." && name != ".." && filepath.Clean(name) == name && filepath.Base(name) == name
}

func validateReportSession(session model.Session, sessionDir string) error {
	if session.Schema != "" && session.Schema != version.SessionSchema {
		return fmt.Errorf("unsupported session schema %q", session.Schema)
	}
	if strings.TrimSpace(session.ID) == "" || strings.IndexByte(session.ID, 0) >= 0 ||
		session.ID == "." || session.ID == ".." ||
		filepath.IsAbs(session.ID) || filepath.VolumeName(session.ID) != "" ||
		filepath.Clean(session.ID) != session.ID || filepath.Base(session.ID) != session.ID {
		return errors.New("session metadata has an invalid ID")
	}
	current, err := os.Lstat(sessionDir)
	if err != nil {
		return err
	}
	identityPath := filepath.Join(filepath.Dir(sessionDir), session.ID)
	identity, err := os.Lstat(identityPath)
	if err != nil || current.Mode()&os.ModeSymlink != 0 || identity.Mode()&os.ModeSymlink != 0 ||
		!current.IsDir() || !identity.IsDir() || !os.SameFile(current, identity) {
		return fmt.Errorf("session metadata ID %q does not match the session directory identity", session.ID)
	}
	if session.StartedAt.IsZero() {
		return errors.New("session metadata has no start time")
	}
	if !session.EndedAt.IsZero() && session.EndedAt.Before(session.StartedAt) {
		return errors.New("session metadata end time precedes start time")
	}
	return nil
}

func validateArtifactMetadata(artifact Artifact, session model.Session) error {
	if artifact.Schema != version.ReportArtifactSchema {
		return fmt.Errorf("unsupported report artifact schema %q", artifact.Schema)
	}
	if artifact.GeneratedAt.IsZero() {
		return errors.New("report artifact has no generation time")
	}
	if artifact.DataThrough.IsZero() {
		return errors.New("report artifact has no data-through time")
	}
	if artifact.SessionID != session.ID {
		return fmt.Errorf("report artifact session %q does not match session %q", artifact.SessionID, session.ID)
	}
	if artifact.Summary.Schema != version.SummarySchema {
		return fmt.Errorf("unsupported report summary schema %q", artifact.Summary.Schema)
	}
	if err := validateEmbeddedSummarySession(artifact.Summary.Session, session); err != nil {
		return err
	}
	return nil
}

func validateEmbeddedSummarySession(summarySession, session model.Session) error {
	if summarySession.Schema != "" && summarySession.Schema != version.SessionSchema {
		return fmt.Errorf("unsupported report summary session schema %q", summarySession.Schema)
	}
	if summarySession.ID != session.ID {
		return fmt.Errorf("report summary session %q does not match session %q", summarySession.ID, session.ID)
	}
	if summarySession.StartedAt.IsZero() {
		return errors.New("report summary session has no start time")
	}
	if !summarySession.StartedAt.Equal(session.StartedAt) {
		return errors.New("report summary session start time does not match session metadata")
	}
	if !summarySession.EndedAt.IsZero() && summarySession.EndedAt.Before(summarySession.StartedAt) {
		return errors.New("report summary session end time precedes start time")
	}
	return nil
}

func sameRegularFile(left, right string) bool {
	leftInfo, leftErr := os.Lstat(left)
	rightInfo, rightErr := os.Lstat(right)
	return leftErr == nil && rightErr == nil && leftInfo.Mode().IsRegular() &&
		rightInfo.Mode().IsRegular() && os.SameFile(leftInfo, rightInfo)
}

func equalReportJSON(left, right any) (bool, error) {
	leftJSON, err := json.Marshal(left)
	if err != nil {
		return false, err
	}
	rightJSON, err := json.Marshal(right)
	if err != nil {
		return false, err
	}
	return bytes.Equal(leftJSON, rightJSON), nil
}

// Latest returns the newest published report artifact for a session.
func Latest(sessionDir string) (Artifact, error) {
	var artifact Artifact
	snapshot, err := store.SnapshotDir(sessionDir)
	if err != nil {
		return artifact, fmt.Errorf("validate report session: %w", err)
	}
	session, err := readSession(snapshot)
	if err != nil {
		return artifact, fmt.Errorf("read report session: %w", err)
	}
	if err := validateReportSession(session, snapshot.Dir); err != nil {
		return artifact, fmt.Errorf("validate report session metadata: %w", err)
	}
	reportsRoot := filepath.Join(snapshot.Dir, reportsDirectoryName)
	reportsDirectory, err := openExistingReportDirectory(reportsRoot)
	if err != nil {
		return artifact, err
	}
	defer reportsDirectory.close()
	raw, err := readPinnedRegularFile(filepath.Join(reportsRoot, "latest.json"), maxReportMetadata)
	if err != nil {
		return artifact, err
	}
	if err := json.Unmarshal(raw, &artifact); err != nil {
		return artifact, fmt.Errorf("decode latest report artifact: %w", err)
	}
	artifact, err = resolveHistoricalArtifactPaths(reportsRoot, artifact)
	if err != nil {
		return artifact, fmt.Errorf("resolve latest report paths: %w", err)
	}
	if err := validateArtifactMetadata(artifact, session); err != nil {
		return artifact, fmt.Errorf("validate latest report metadata: %w", err)
	}
	artifact, artifactDirectory, err := validateArtifactPaths(reportsDirectory, artifact)
	if err != nil {
		return artifact, fmt.Errorf("validate latest report paths: %w", err)
	}
	defer artifactDirectory.close()

	artifactPath, err := validateArtifactMember(
		reportsDirectory,
		artifactDirectory,
		filepath.Join(artifact.Directory, "artifact.json"),
		"artifact metadata",
	)
	if err != nil {
		return artifact, fmt.Errorf("validate persisted report artifact: %w", err)
	}
	persistedRaw, err := readPinnedRegularFile(artifactPath, maxReportMetadata)
	if err != nil {
		return artifact, fmt.Errorf("read persisted report artifact: %w", err)
	}
	var persisted Artifact
	if err := json.Unmarshal(persistedRaw, &persisted); err != nil {
		return artifact, fmt.Errorf("decode persisted report artifact: %w", err)
	}
	persisted, err = resolveHistoricalArtifactPaths(reportsRoot, persisted)
	if err != nil {
		return artifact, fmt.Errorf("resolve persisted report paths: %w", err)
	}
	// artifact.json is the canonical publication record. Preserve its path
	// spelling for callers after validating and comparing the physical objects
	// below; EvalSymlinks may otherwise rewrite equivalent ancestors such as
	// macOS /var and /private/var.
	publishedPaths, err := cleanArtifactPathSpellings(persisted)
	if err != nil {
		return artifact, fmt.Errorf("normalize persisted report path spellings: %w", err)
	}
	if err := validateArtifactMetadata(persisted, session); err != nil {
		return artifact, fmt.Errorf("validate persisted report metadata: %w", err)
	}
	persisted, persistedDirectory, err := validateArtifactPaths(reportsDirectory, persisted)
	if err != nil {
		return artifact, fmt.Errorf("validate persisted report paths: %w", err)
	}
	defer persistedDirectory.close()
	if !os.SameFile(artifactDirectory.info, persistedDirectory.info) ||
		!sameRegularFile(artifact.SummaryPath, persisted.SummaryPath) ||
		!sameRegularFile(artifact.MarkdownPath, persisted.MarkdownPath) ||
		!sameRegularFile(artifact.HTMLPath, persisted.HTMLPath) {
		return artifact, errors.New("latest report paths do not match persisted artifact paths")
	}
	// Equivalent case, Unicode, or ancestor aliases may spell the same pinned
	// objects differently. Compare metadata after normalizing those path fields.
	persisted.Directory = artifact.Directory
	persisted.SummaryPath = artifact.SummaryPath
	persisted.MarkdownPath = artifact.MarkdownPath
	persisted.HTMLPath = artifact.HTMLPath
	equal, err := equalReportJSON(artifact, persisted)
	if err != nil {
		return artifact, fmt.Errorf("compare latest and persisted report artifacts: %w", err)
	}
	if !equal {
		return artifact, errors.New("latest report metadata does not match persisted artifact metadata")
	}

	summaryRaw, err := readPinnedRegularFile(artifact.SummaryPath, maxReportMetadata)
	if err != nil {
		return artifact, fmt.Errorf("read persisted report summary: %w", err)
	}
	var persistedSummary model.SessionSummary
	if err := json.Unmarshal(summaryRaw, &persistedSummary); err != nil {
		return artifact, fmt.Errorf("decode persisted report summary: %w", err)
	}
	if persistedSummary.Schema != version.SummarySchema {
		return artifact, fmt.Errorf("unsupported persisted report summary schema %q", persistedSummary.Schema)
	}
	if err := validateEmbeddedSummarySession(persistedSummary.Session, session); err != nil {
		return artifact, fmt.Errorf("validate persisted report summary: %w", err)
	}
	equal, err = equalReportJSON(artifact.Summary, persistedSummary)
	if err != nil {
		return artifact, fmt.Errorf("compare inline and persisted report summaries: %w", err)
	}
	if !equal {
		return artifact, errors.New("inline report summary does not match persisted report summary")
	}
	if err := errors.Join(
		snapshot.Verify(),
		reportsDirectory.verify(),
		artifactDirectory.verify(),
		persistedDirectory.verify(),
	); err != nil {
		return artifact, fmt.Errorf("verify latest report paths: %w", err)
	}
	artifact.Directory = publishedPaths.Directory
	artifact.SummaryPath = publishedPaths.SummaryPath
	artifact.MarkdownPath = publishedPaths.MarkdownPath
	artifact.HTMLPath = publishedPaths.HTMLPath
	return artifact, nil
}

func readSession(snapshot store.SessionSnapshot) (model.Session, error) {
	var session model.Session
	raw, err := store.ReadSnapshotFile(snapshot, "session.json", maxReportMetadata)
	if err != nil {
		return session, err
	}
	if err := json.Unmarshal(raw, &session); err != nil {
		return session, fmt.Errorf("decode session metadata: %w", err)
	}
	return session, nil
}

func (a *sampleAccumulator) observe(sample model.PowerSample) {
	if a.first.IsZero() {
		a.first = sample.Timestamp
	}
	a.last = sample.Timestamp
	a.sumLoad += sample.PrimaryLoadW
	a.sumDraw += math.Max(0, -sample.Battery.NetWatts)

	if a.previous != nil {
		delta := sample.Timestamp.Sub(a.previous.Timestamp)
		batteryGap := sample.CollectorStatus[model.BatteryContinuityStatusKey] ==
			model.BatteryContinuityGapBeforeSampleStatus
		if delta > 0 && batteryGap {
			a.batteryGaps++
		} else if delta > 0 && delta <= maxIntegrationGap {
			seconds := delta.Seconds()
			a.integratedSeconds += seconds
			a.loadWattSeconds += a.previous.PrimaryLoadW * seconds
			draw := math.Max(0, -a.previous.Battery.NetWatts)
			charge := math.Max(0, a.previous.Battery.NetWatts)
			a.drawWattSeconds += draw * seconds
			a.dischargedWh += draw * delta.Hours()
			a.chargedWh += charge * delta.Hours()
		} else if delta > maxIntegrationGap {
			a.skippedGaps++
		}
	}
	copyValue := sample
	a.previous = &copyValue
}

func (a sampleAccumulator) durationSeconds() float64 {
	if a.first.IsZero() || a.last.Before(a.first) {
		return 0
	}
	return a.last.Sub(a.first).Seconds()
}

func (a sampleAccumulator) averageLoad(count int64) float64 {
	if a.integratedSeconds > 0 {
		return a.loadWattSeconds / a.integratedSeconds
	}
	if count == 1 {
		return a.sumLoad / float64(count)
	}
	return 0
}

func (a sampleAccumulator) averageDraw(count int64) float64 {
	if a.integratedSeconds > 0 {
		return a.drawWattSeconds / a.integratedSeconds
	}
	if count == 1 {
		return a.sumDraw / float64(count)
	}
	return 0
}

func readTopApps(snapshot store.SessionSnapshot, limit int) ([]model.AppPower, error) {
	latest := make(map[string]model.AppPower)
	if err := readSnapshotJSONL[model.AppPower](snapshot, "apps.jsonl", func(app model.AppPower) error {
		if app.Schema != "" && app.Schema != version.AppPowerSchema {
			return fmt.Errorf("unsupported application attribution schema %q", app.Schema)
		}
		if err := validateRetainedReportRecord("application attribution record", app); err != nil {
			return err
		}
		if err := reserveReportKey(latest, app.Key, "application attribution", maxReportUniqueApps); err != nil {
			return err
		}
		old, exists := latest[app.Key]
		if !exists || app.EstimatedEnergyWh > old.EstimatedEnergyWh || app.Timestamp.After(old.Timestamp) {
			latest[app.Key] = app
		}
		return nil
	}); err != nil {
		return nil, err
	}
	apps := make([]model.AppPower, 0, len(latest))
	for _, app := range latest {
		apps = append(apps, app)
	}
	sort.SliceStable(apps, func(i, j int) bool {
		if apps[i].EstimatedEnergyWh == apps[j].EstimatedEnergyWh {
			return apps[i].Name < apps[j].Name
		}
		return apps[i].EstimatedEnergyWh > apps[j].EstimatedEnergyWh
	})
	if limit > 0 && len(apps) > limit {
		apps = apps[:limit]
	}
	return apps, nil
}

func readFinalTestRuns(snapshot store.SessionSnapshot, sessionID string) ([]model.TestRun, error) {
	byID := make(map[string]model.TestRun)
	if err := readSnapshotJSONL[model.TestRun](snapshot, "test_runs.jsonl", func(run model.TestRun) error {
		if run.Schema != "" && run.Schema != version.TestRunSchema {
			return fmt.Errorf("unsupported benchmark run schema %q", run.Schema)
		}
		if run.SessionID != "" && run.SessionID != sessionID {
			return fmt.Errorf("benchmark run session %q does not match session %q", run.SessionID, sessionID)
		}
		if err := validateRetainedReportRecord("benchmark run record", run); err != nil {
			return err
		}
		if err := reserveReportKey(byID, run.ID, "benchmark run", maxReportTestRuns); err != nil {
			return err
		}
		old, exists := byID[run.ID]
		if !exists || testRunNewer(run, old) {
			byID[run.ID] = run
		}
		return nil
	}); err != nil {
		return nil, err
	}
	runs := make([]model.TestRun, 0, len(byID))
	for _, run := range byID {
		runs = append(runs, run)
	}
	sort.SliceStable(runs, func(i, j int) bool {
		if runs[i].StartedAt.Equal(runs[j].StartedAt) {
			return runs[i].ID < runs[j].ID
		}
		return runs[i].StartedAt.Before(runs[j].StartedAt)
	})
	return runs, nil
}

func testRunNewer(candidate, current model.TestRun) bool {
	if current.Status == "running" && candidate.Status != "running" {
		return true
	}
	if candidate.EndedAt.After(current.EndedAt) {
		return true
	}
	return candidate.ActualSeconds > current.ActualSeconds
}

func maxTemperature(summary model.SessionSummary, unit string) string {
	if !summary.HasMaxBatteryTempC() {
		return "n/a"
	}
	return fmt.Sprintf("%.2f%s", summary.MaxBatteryTempC, unit)
}

func writeMarkdown(path string, document reportDocument) error {
	summary := document.SessionSummary
	var builder strings.Builder
	fmt.Fprintf(
		&builder,
		"# MacPowerLab Session Report\n\n"+
			"- Generated: `%s`\n- Data through: `%s`\n"+
			"- Session: `%s`\n- Version: `%s`\n- OS: `%s` build `%s`\n"+
			"- Duration: %.1f minutes\n- Samples: %d\n\n## Power\n\n"+
			"- Peak primary load: %.2f W\n- Time-weighted average primary load: %.2f W\n"+
			"- Peak battery draw: %.2f W\n- Time-weighted average battery draw: %.2f W\n"+
			"- Peak charge: %.2f W\n- Energy discharged: %.2f Wh\n"+
			"- Energy charged: %.2f Wh\n- Max battery temperature: %s\n\n"+
			"## Top applications\n\n| App | Dynamic W | Energy Wh | Impact | Confidence |\n"+
			"|---|---:|---:|---:|---|\n",
		document.GeneratedAt.Format(time.RFC3339),
		document.DataThrough.Format(time.RFC3339),
		summary.Session.ID,
		summary.Session.Version,
		summary.Session.OSVersion,
		summary.Session.OSBuild,
		summary.DurationSeconds/60,
		summary.SampleCount,
		summary.PeakPrimaryLoadW,
		summary.AveragePrimaryLoadW,
		summary.PeakBatteryDrawW,
		summary.AverageBatteryDrawW,
		summary.PeakChargeW,
		summary.EnergyDischargedWh,
		summary.EnergyChargedWh,
		maxTemperature(summary, " °C"),
	)
	for _, app := range summary.TopApps {
		fmt.Fprintf(
			&builder,
			"| %s | %.2f | %.4f | %.2f | %s |\n",
			markdownCell(app.Name),
			app.EstimatedDynamicW,
			app.EstimatedEnergyWh,
			app.EnergyImpact,
			markdownCell(app.Confidence),
		)
	}
	builder.WriteString(
		"\n## Benchmark runs\n\n" +
			"| Name | Status | Requested | Actual | Backend nice | Workload nice |\n" +
			"|---|---|---:|---:|---:|---|\n",
	)
	for _, run := range summary.TestRuns {
		fmt.Fprintf(
			&builder,
			"| %s | %s | %.0fs | %.1fs | %s | %s |\n",
			markdownCell(run.Name),
			markdownCell(run.Status),
			run.RequestedSeconds,
			run.ActualSeconds,
			markdownCell(benchmarkBackendNice(run)),
			markdownCell(benchmarkWorkloadNice(run)),
		)
	}
	if len(summary.Warnings) > 0 {
		builder.WriteString("\n## Warnings\n\n")
		for _, warning := range summary.Warnings {
			fmt.Fprintf(&builder, "- %s\n", strings.ReplaceAll(warning, "\n", " "))
		}
	}
	return atomicWrite(path, []byte(builder.String()), 0o600)
}

func benchmarkBackendNice(run model.TestRun) string {
	if run.Priority == nil {
		return "n/a"
	}
	if !run.Priority.Supported {
		return "unsupported"
	}
	return signedNice(run.Priority.ObservedBackendNice)
}

func benchmarkWorkloadNice(run model.TestRun) string {
	if run.Priority == nil {
		return "n/a"
	}
	if !run.Priority.Supported {
		return "unsupported"
	}
	if len(run.Priority.Workloads) == 0 {
		if len(run.Priority.Errors) > 0 {
			return "capture failed"
		}
		return "none"
	}
	parts := make([]string, 0, len(run.Priority.Workloads))
	for _, workload := range run.Priority.Workloads {
		parts = append(parts, workload.Label+"="+signedNice(workload.Nice))
	}
	return strings.Join(parts, ", ")
}

func signedNice(value int) string {
	if value > 0 {
		return "+" + strconv.Itoa(value)
	}
	return strconv.Itoa(value)
}

func markdownCell(value string) string {
	value = strings.ReplaceAll(value, "|", "\\|")
	return strings.ReplaceAll(value, "\n", " ")
}

var htmlTemplate = template.Must(template.New("report").Funcs(template.FuncMap{
	"f":              func(value float64) string { return fmt.Sprintf("%.2f", value) },
	"mins":           func(value float64) string { return fmt.Sprintf("%.1f", value/60) },
	"date":           func(value time.Time) string { return value.Format(time.RFC3339) },
	"maxTemperature": maxTemperature,
	"backendNice":    benchmarkBackendNice,
	"workloadNice":   benchmarkWorkloadNice,
}).Parse(`<!doctype html><html><head><meta charset="utf-8"><title>MacPowerLab Report</title><style>body{font-family:-apple-system,BlinkMacSystemFont,sans-serif;background:#0b1016;color:#e6edf3;margin:0}main,header{max-width:1200px;margin:auto;padding:24px}header{background:#111b26}h2{color:#65e5ff;border-bottom:1px solid #263443;padding-bottom:8px}.grid{display:grid;grid-template-columns:repeat(auto-fit,minmax(190px,1fr));gap:12px}.card{background:#111820;border:1px solid #253545;border-radius:12px;padding:15px}.value{font-size:24px;font-weight:700}table{width:100%;border-collapse:collapse;background:#111820}th,td{padding:9px;border-bottom:1px solid #263443;text-align:left}</style></head><body><header><h1>MacPowerLab v{{.Session.Version}}</h1><p>Session {{.Session.ID}} · {{.Session.OSVersion}} {{.Session.OSBuild}}</p><p>Generated {{date .GeneratedAt}} · Data through {{date .DataThrough}}</p></header><main><h2>Summary</h2><div class="grid"><div class="card">Peak load<div class="value">{{f .PeakPrimaryLoadW}} W</div></div><div class="card">Average load<div class="value">{{f .AveragePrimaryLoadW}} W</div></div><div class="card">Peak battery draw<div class="value">{{f .PeakBatteryDrawW}} W</div></div><div class="card">Discharged<div class="value">{{f .EnergyDischargedWh}} Wh</div></div><div class="card">Max battery temp<div class="value">{{maxTemperature .SessionSummary " °C"}}</div></div><div class="card">Duration<div class="value">{{mins .DurationSeconds}} min</div></div></div><h2>Top applications</h2><table><tr><th>App</th><th>Dynamic W</th><th>Energy Wh</th><th>Impact</th><th>Confidence</th></tr>{{range .TopApps}}<tr><td>{{.Name}}</td><td>{{f .EstimatedDynamicW}}</td><td>{{f .EstimatedEnergyWh}}</td><td>{{f .EnergyImpact}}</td><td>{{.Confidence}}</td></tr>{{end}}</table><h2>Benchmark runs</h2><table><tr><th>Name</th><th>Status</th><th>Requested</th><th>Actual</th><th>Backend nice</th><th>Workload nice</th></tr>{{range .TestRuns}}<tr><td>{{.Name}}</td><td>{{.Status}}</td><td>{{f .RequestedSeconds}}s</td><td>{{f .ActualSeconds}}s</td><td>{{backendNice .}}</td><td>{{workloadNice .}}</td></tr>{{end}}</table></main></body></html>`))

func writeHTML(path string, document reportDocument) error {
	var buffer bytes.Buffer
	if err := htmlTemplate.Execute(&buffer, document); err != nil {
		return err
	}
	return atomicWrite(path, buffer.Bytes(), 0o600)
}

func marshalBoundedReportJSON(value any, max int64) ([]byte, error) {
	if max < 1 {
		return nil, errors.New("report JSON size limit must be positive")
	}
	data, err := json.MarshalIndent(value, "", "  ")
	if err != nil {
		return nil, err
	}
	if int64(len(data)) > max {
		return nil, fmt.Errorf("report JSON exceeds %d bytes: %d", max, len(data))
	}
	return data, nil
}

func atomicWrite(path string, data []byte, mode os.FileMode) error {
	tmp, err := os.CreateTemp(filepath.Dir(path), "."+filepath.Base(path)+"-*.tmp")
	if err != nil {
		return err
	}
	tmpPath := tmp.Name()
	tmpInfo, err := tmp.Stat()
	if err != nil {
		_ = tmp.Close()
		return err
	}
	defer func() {
		removeReportFileIfSame(tmpPath, tmpInfo)
		_ = tmp.Close()
	}()
	if err := tmp.Chmod(mode); err != nil {
		return err
	}
	if _, err := tmp.Write(data); err != nil {
		return err
	}
	if err := tmp.Sync(); err != nil {
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	return os.Rename(tmpPath, path)
}

func removeReportFileIfSame(path string, expected os.FileInfo) {
	current, err := os.Lstat(path)
	if err != nil || expected == nil || !current.Mode().IsRegular() || !os.SameFile(expected, current) {
		return
	}
	_ = os.Remove(path)
}

func removeAllReportDirectoryIfSame(path string, expected os.FileInfo) {
	current, err := os.Lstat(path)
	if err != nil || expected == nil || !current.IsDir() || current.Mode()&os.ModeSymlink != 0 || !os.SameFile(expected, current) {
		return
	}
	_ = os.RemoveAll(path)
}

type comparisonItem struct {
	summary  model.SessionSummary
	path     string
	modified time.Time
}

// CompareLatest writes a Markdown comparison of the two most recent summaries.
func CompareLatest(base string) (string, error) {
	items := make([]comparisonItem, 0, 2)
	err := store.VisitSessionDirs(base, func(sessionDir string) error {
		item, readErr := readComparisonItem(sessionDir)
		if readErr != nil {
			return nil
		}
		items = append(items, item)
		sort.Slice(items, func(i, j int) bool {
			if items[i].modified.Equal(items[j].modified) {
				return items[i].path < items[j].path
			}
			return items[i].modified.After(items[j].modified)
		})
		if len(items) > 2 {
			items = items[:2]
		}
		return nil
	})
	if err != nil {
		return "", err
	}
	if len(items) < 2 {
		return "", errors.New("at least two session summaries are required")
	}
	previous := items[1].summary
	latest := items[0].summary
	delta := "n/a"
	if previous.HasMaxBatteryTempC() && latest.HasMaxBatteryTempC() {
		delta = fmt.Sprintf("%+.2f", latest.MaxBatteryTempC-previous.MaxBatteryTempC)
	}
	output := filepath.Join(base, "comparison_"+time.Now().Format("20060102_150405")+".md")
	content := fmt.Sprintf(
		"# MacPowerLab Comparison\n\n| Metric | Previous | Latest | Delta |\n|---|---:|---:|---:|\n"+
			"| Peak load W | %.2f | %.2f | %+.2f |\n"+
			"| Average load W | %.2f | %.2f | %+.2f |\n"+
			"| Peak battery draw W | %.2f | %.2f | %+.2f |\n"+
			"| Energy discharged Wh | %.2f | %.2f | %+.2f |\n"+
			"| Max temperature C | %s | %s | %s |\n",
		previous.PeakPrimaryLoadW, latest.PeakPrimaryLoadW, latest.PeakPrimaryLoadW-previous.PeakPrimaryLoadW,
		previous.AveragePrimaryLoadW, latest.AveragePrimaryLoadW, latest.AveragePrimaryLoadW-previous.AveragePrimaryLoadW,
		previous.PeakBatteryDrawW, latest.PeakBatteryDrawW, latest.PeakBatteryDrawW-previous.PeakBatteryDrawW,
		previous.EnergyDischargedWh, latest.EnergyDischargedWh, latest.EnergyDischargedWh-previous.EnergyDischargedWh,
		maxTemperature(previous, ""), maxTemperature(latest, ""), delta,
	)
	return output, atomicWrite(output, []byte(content), 0o600)
}

func readComparisonItem(sessionDir string) (comparisonItem, error) {
	if artifact, err := Latest(sessionDir); err == nil && artifact.SummaryPath != "" {
		info, statErr := os.Lstat(artifact.SummaryPath)
		if statErr == nil && info.Mode().IsRegular() {
			return comparisonItem{
				summary:  artifact.Summary,
				path:     artifact.SummaryPath,
				modified: info.ModTime(),
			}, nil
		}
	}

	// Backward compatibility for sessions reported before timestamped artifacts
	// were introduced.
	snapshot, err := store.SnapshotDir(sessionDir)
	if err != nil {
		return comparisonItem{}, os.ErrNotExist
	}
	session, err := readSession(snapshot)
	if err != nil {
		return comparisonItem{}, err
	}
	if err := validateReportSession(session, snapshot.Dir); err != nil {
		return comparisonItem{}, err
	}
	legacy, err := filepath.Abs(filepath.Join(snapshot.Dir, "summary.json"))
	if err != nil {
		return comparisonItem{}, err
	}
	raw, info, err := readPinnedRegularFileWithInfo(legacy, maxReportMetadata)
	if err != nil {
		return comparisonItem{}, os.ErrNotExist
	}
	var summary model.SessionSummary
	if err := json.Unmarshal(raw, &summary); err != nil {
		return comparisonItem{}, err
	}
	if summary.Schema != "" && summary.Schema != version.SummarySchema {
		return comparisonItem{}, fmt.Errorf("unsupported legacy report summary schema %q", summary.Schema)
	}
	if err := validateEmbeddedSummarySession(summary.Session, session); err != nil {
		return comparisonItem{}, fmt.Errorf("validate legacy report summary: %w", err)
	}
	if err := snapshot.Verify(); err != nil {
		return comparisonItem{}, fmt.Errorf("verify legacy report session: %w", err)
	}
	return comparisonItem{summary: summary, path: legacy, modified: info.ModTime()}, nil
}
