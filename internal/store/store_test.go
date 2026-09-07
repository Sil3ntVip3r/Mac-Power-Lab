package store

import (
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Sil3ntVip3r/Mac-Power-Lab/internal/model"
	"github.com/Sil3ntVip3r/Mac-Power-Lab/internal/version"
)

func TestNewSessionRejectsDuplicateID(t *testing.T) {
	base := t.TempDir()
	session := model.Session{ID: "same", StartedAt: time.Now()}
	first, err := NewSession(base, session, false)
	if err != nil {
		t.Fatal(err)
	}
	defer first.Close()
	if _, err := NewSession(base, session, false); err == nil {
		t.Fatal("expected duplicate session ID to fail")
	}
}

func TestNewSessionRejectsNonLocalIDBeforeCreatingContainer(t *testing.T) {
	base := t.TempDir()
	for _, id := range []string{"../escaped", "nested/session", ".", "..", "bad\x00id"} {
		if _, err := NewSession(base, model.Session{ID: id, StartedAt: time.Now()}, false); err == nil ||
			!strings.Contains(err.Error(), "one clean filename component") {
			t.Fatalf("session ID %q error=%v", id, err)
		}
	}
	if _, err := os.Lstat(filepath.Join(base, "sessions")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("invalid session ID created a sessions container: %v", err)
	}
	if _, err := os.Lstat(filepath.Join(base, "escaped")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("invalid session ID wrote outside sessions: %v", err)
	}
}

func TestNewSessionRejectsSymlinkedSessionsContainerWithoutExternalWrite(t *testing.T) {
	base := t.TempDir()
	external := t.TempDir()
	if err := os.Symlink(external, filepath.Join(base, "sessions")); err != nil {
		t.Fatal(err)
	}
	if _, err := NewSession(base, model.Session{ID: "session", StartedAt: time.Now()}, false); err == nil ||
		!strings.Contains(err.Error(), "sessions directory must be a real directory") {
		t.Fatalf("symlinked sessions error=%v", err)
	}
	entries, err := os.ReadDir(external)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 0 {
		t.Fatalf("symlinked sessions container received external files: %v", entries)
	}
}

func TestNewSessionPinsPrivateBaseAndSessionsDirectories(t *testing.T) {
	base := filepath.Join(t.TempDir(), "base")
	if err := os.Mkdir(base, 0o755); err != nil {
		t.Fatal(err)
	}
	sessions := filepath.Join(base, "sessions")
	if err := os.Mkdir(sessions, 0o755); err != nil {
		t.Fatal(err)
	}
	st, err := NewSession(base, model.Session{ID: "private", StartedAt: time.Now()}, false)
	if err != nil {
		t.Fatal(err)
	}
	if err := st.Close(); err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{base, sessions, st.Dir} {
		info, err := os.Lstat(path)
		if err != nil {
			t.Fatal(err)
		}
		if !info.IsDir() || info.Mode()&os.ModeSymlink != 0 || info.Mode().Perm() != 0o700 {
			t.Fatalf("private directory %q mode=%v", path, info.Mode())
		}
	}
}

func TestNewSessionMetadataBoundMatchesSnapshotReader(t *testing.T) {
	started := time.Unix(1_700_000_000, 0).UTC()
	makeSession := func(t *testing.T, base, id string, size int64) model.Session {
		t.Helper()
		session := model.Session{
			ID:            id,
			StartedAt:     started,
			DataDirectory: filepath.Join(base, "sessions", id),
			Metadata:      map[string]string{"payload": ""},
		}
		closed := session
		closed.EndedAt = time.Date(
			9999, time.December, 31, 23, 59, 59, 999_999_999,
			time.FixedZone("", 23*60*60+59*60),
		)
		encoded, err := json.MarshalIndent(closed, "", "  ")
		if err != nil {
			t.Fatal(err)
		}
		remaining := size - int64(len(encoded))
		if remaining < 0 {
			t.Fatalf("session metadata fixture overhead=%d exceeds size=%d", len(encoded), size)
		}
		session.Metadata["payload"] = strings.Repeat("x", int(remaining))
		closed.Metadata = session.Metadata
		encoded, err = json.MarshalIndent(closed, "", "  ")
		if err != nil {
			t.Fatal(err)
		}
		if int64(len(encoded)) != size {
			t.Fatalf("closed metadata size=%d want=%d", len(encoded), size)
		}
		return session
	}

	atLimitBase := t.TempDir()
	atLimit := makeSession(t, atLimitBase, "at-limit", sessionMetadataMax)
	st, err := NewSession(atLimitBase, atLimit, false)
	if err != nil {
		t.Fatalf("metadata at reader limit: %v", err)
	}
	if _, err := st.Snapshot(); err != nil {
		t.Fatalf("snapshot metadata at reader limit: %v", err)
	}
	if err := st.Close(); err != nil {
		t.Fatalf("close metadata accepted at startup: %v", err)
	}
	if _, err := SnapshotDir(st.Dir); err != nil {
		t.Fatalf("closed metadata at reader limit: %v", err)
	}

	overLimitBase := t.TempDir()
	overLimit := makeSession(t, overLimitBase, "over-limit", sessionMetadataMax+1)
	if _, err := NewSession(overLimitBase, overLimit, false); err == nil ||
		!strings.Contains(err.Error(), "leaves no bounded space") {
		t.Fatalf("over-limit metadata error=%v", err)
	}
	if _, err := os.Lstat(filepath.Join(overLimitBase, "sessions", "over-limit")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("over-limit session was partially published: %v", err)
	}

	preEndedBase := t.TempDir()
	preEnded := model.Session{
		ID:            "pre-ended",
		StartedAt:     started,
		EndedAt:       started.Add(time.Second),
		DataDirectory: filepath.Join(preEndedBase, "sessions", "pre-ended"),
		Metadata:      map[string]string{"payload": ""},
	}
	encoded, err := json.MarshalIndent(preEnded, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	preEnded.Metadata["payload"] = strings.Repeat("x", int(sessionMetadataMax)-len(encoded))
	encoded, err = json.MarshalIndent(preEnded, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	if int64(len(encoded)) != sessionMetadataMax {
		t.Fatalf("pre-ended metadata size=%d want=%d", len(encoded), sessionMetadataMax)
	}
	if _, err := NewSession(preEndedBase, preEnded, false); err == nil ||
		!strings.Contains(err.Error(), "leaves no bounded space") {
		t.Fatalf("pre-ended metadata did not reserve Close space: %v", err)
	}
	if _, err := os.Lstat(filepath.Join(preEndedBase, "sessions", "pre-ended")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("pre-ended over-limit session was partially published: %v", err)
	}
}

func TestFlushMakesJSONLVisible(t *testing.T) {
	base := t.TempDir()
	store, err := NewSession(base, model.Session{ID: "session", StartedAt: time.Now()}, false)
	if err != nil {
		t.Fatal(err)
	}
	if err := store.WriteEvent(model.Event{Type: "test", Timestamp: time.Now()}); err != nil {
		t.Fatal(err)
	}
	if err := store.Flush(); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(filepath.Join(store.Dir, "events.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	if len(data) == 0 {
		t.Fatal("flush did not publish buffered event")
	}
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}
}

func TestAuxiliaryRecordsAreNormalizedAndValidatedBeforeWrite(t *testing.T) {
	base := t.TempDir()
	started := time.Unix(1_700_000_000, 0).UTC()
	st, err := NewSession(base, model.Session{ID: "records", StartedAt: started}, false)
	if err != nil {
		t.Fatal(err)
	}
	validSample := model.PowerSample{
		Timestamp: started,
		Sequence:  1,
		Attribution: model.AttributionResult{Apps: []model.AppPower{{
			Key:       "app",
			Name:      "App",
			Timestamp: started,
		}}},
	}
	if err := st.WriteSample(validSample); err != nil {
		t.Fatal(err)
	}
	if validSample.Schema != "" || validSample.SessionID != "" || validSample.Attribution.Apps[0].Schema != "" {
		t.Fatal("write mutated the caller's sample record")
	}
	if err := st.WriteEvent(model.Event{Timestamp: started, Type: "test"}); err != nil {
		t.Fatal(err)
	}
	if err := st.WriteTestRun(model.TestRun{ID: "run", StartedAt: started}); err != nil {
		t.Fatal(err)
	}

	badSample := model.PowerSample{
		Timestamp: started.Add(time.Second),
		SessionID: st.Session.ID,
		Attribution: model.AttributionResult{Apps: []model.AppPower{{
			Schema: "macpowerlab.app_power.v999",
			Key:    "bad",
		}}},
	}
	if err := st.WriteSample(badSample); err == nil || !strings.Contains(err.Error(), "unsupported application attribution schema") {
		t.Fatalf("unsupported app schema error=%v", err)
	}
	if err := st.WriteSample(model.PowerSample{
		Schema:    "macpowerlab.power_sample.v999",
		Timestamp: started.Add(time.Second),
	}); err == nil || !strings.Contains(err.Error(), "unsupported power sample schema") {
		t.Fatalf("unsupported sample schema error=%v", err)
	}
	if err := st.WriteSample(model.PowerSample{
		Timestamp: started.Add(time.Second),
		SessionID: "other",
	}); err == nil || !strings.Contains(err.Error(), "does not match session") {
		t.Fatalf("mismatched sample session error=%v", err)
	}
	offered := model.PowerSample{Timestamp: started.Add(time.Second), Sequence: 2}
	if err := st.OfferSample(offered); err != nil {
		t.Fatal(err)
	}
	if offered.Schema != "" || offered.SessionID != "" {
		t.Fatal("offer mutated the caller's sample record")
	}
	if err := st.OfferSample(model.PowerSample{
		Schema:    "macpowerlab.power_sample.v999",
		Timestamp: started.Add(2 * time.Second),
		Sequence:  999,
	}); err == nil || !strings.Contains(err.Error(), "unsupported power sample schema") {
		t.Fatalf("unsupported offered sample schema error=%v", err)
	}
	if err := st.OfferSample(model.PowerSample{
		Timestamp: started.Add(2 * time.Second),
		SessionID: "other",
		Sequence:  999,
	}); err == nil || !strings.Contains(err.Error(), "does not match session") {
		t.Fatalf("mismatched offered sample session error=%v", err)
	}
	if err := st.FlushPendingSample(); err != nil {
		t.Fatal(err)
	}
	if err := st.WriteEvent(model.Event{Schema: "macpowerlab.event.v999"}); err == nil ||
		!strings.Contains(err.Error(), "unsupported event schema") {
		t.Fatalf("unsupported event schema error=%v", err)
	}
	if err := st.WriteEvent(model.Event{SessionID: "other"}); err == nil ||
		!strings.Contains(err.Error(), "does not match session") {
		t.Fatalf("mismatched event session error=%v", err)
	}
	if err := st.WriteTestRun(model.TestRun{Schema: "macpowerlab.test_run.v999"}); err == nil ||
		!strings.Contains(err.Error(), "unsupported benchmark run schema") {
		t.Fatalf("unsupported benchmark schema error=%v", err)
	}
	if err := st.WriteTestRun(model.TestRun{SessionID: "other"}); err == nil ||
		!strings.Contains(err.Error(), "does not match session") {
		t.Fatalf("mismatched benchmark session error=%v", err)
	}
	if err := st.Close(); err != nil {
		t.Fatal(err)
	}

	var samples []model.PowerSample
	if err := ReadJSONL(filepath.Join(st.Dir, "samples.jsonl"), func(sample model.PowerSample) error {
		samples = append(samples, sample)
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if len(samples) != 2 || samples[0].Schema != version.PowerSampleSchema ||
		samples[0].SessionID != st.Session.ID || len(samples[0].Attribution.Apps) != 1 ||
		samples[0].Attribution.Apps[0].Schema != version.AppPowerSchema ||
		samples[1].Schema != version.PowerSampleSchema || samples[1].SessionID != st.Session.ID ||
		samples[1].Sequence != 2 {
		t.Fatalf("persisted samples=%+v", samples)
	}
	var apps []model.AppPower
	if err := ReadJSONL(filepath.Join(st.Dir, "apps.jsonl"), func(app model.AppPower) error {
		apps = append(apps, app)
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if len(apps) != 1 || apps[0].Schema != version.AppPowerSchema {
		t.Fatalf("persisted apps=%+v", apps)
	}
	var events []model.Event
	if err := ReadJSONL(filepath.Join(st.Dir, "events.jsonl"), func(event model.Event) error {
		events = append(events, event)
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if len(events) != 1 || events[0].Schema != version.EventSchema || events[0].SessionID != st.Session.ID {
		t.Fatalf("persisted events=%+v", events)
	}
	var runs []model.TestRun
	if err := ReadJSONL(filepath.Join(st.Dir, "test_runs.jsonl"), func(run model.TestRun) error {
		runs = append(runs, run)
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if len(runs) != 1 || runs[0].Schema != version.TestRunSchema || runs[0].SessionID != st.Session.ID {
		t.Fatalf("persisted benchmark runs=%+v", runs)
	}
}

func TestSampleTimestampsAreRequiredAndStrictlyIncreasing(t *testing.T) {
	st, err := NewSession(t.TempDir(), model.Session{ID: "timestamps", StartedAt: time.Now()}, false)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	if written, err := st.WriteSampleWithResult(model.PowerSample{}); err == nil ||
		!strings.Contains(err.Error(), "timestamp is required") || written {
		t.Fatalf("zero direct sample written=%t error=%v", written, err)
	}
	if err := st.OfferSample(model.PowerSample{}); err == nil || !strings.Contains(err.Error(), "timestamp is required") {
		t.Fatalf("zero offered sample error=%v", err)
	}
	if st.pendingSample != nil {
		t.Fatalf("zero sample became pending: %+v", st.pendingSample)
	}

	base := time.Unix(1_700_000_000, 0).UTC()
	if err := st.WriteSample(model.PowerSample{Timestamp: base}); err != nil {
		t.Fatal(err)
	}
	for name, timestamp := range map[string]time.Time{
		"equal":    base,
		"backward": base.Add(-time.Second),
	} {
		t.Run(name, func(t *testing.T) {
			if err := st.WriteSample(model.PowerSample{Timestamp: timestamp}); err == nil ||
				!strings.Contains(err.Error(), "must advance") {
				t.Fatalf("non-advancing sample error=%v", err)
			}
		})
	}
	if err := st.OfferSample(model.PowerSample{Timestamp: base.Add(time.Second), Sequence: 2}); err != nil {
		t.Fatal(err)
	}
	if err := st.OfferSample(model.PowerSample{Timestamp: base.Add(time.Second), Sequence: 3}); err == nil ||
		!strings.Contains(err.Error(), "pending sample timestamp must advance") {
		t.Fatalf("equal pending sample error=%v", err)
	}
	if _, err := st.Snapshot(); err != nil {
		t.Fatal(err)
	}
	if got := countSamples(t, st.Dir); got != 2 {
		t.Fatalf("canonical samples=%d want only valid records", got)
	}
}

func TestCloseReportsSessionMetadataFailure(t *testing.T) {
	base := t.TempDir()
	store, err := NewSession(base, model.Session{ID: "session", StartedAt: time.Now()}, false)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.RemoveAll(store.Dir); err != nil {
		t.Fatal(err)
	}
	if err := store.Close(); err == nil {
		t.Fatal("expected close to report session metadata failure")
	}
}

func TestReadJSONLRejectsNilCallback(t *testing.T) {
	err := ReadJSONL[model.Event](filepath.Join(t.TempDir(), "missing"), nil)
	if err == nil {
		t.Fatal("expected callback validation error")
	}
}

type failingMirror struct {
	writes int
	closed int
}

func (f *failingMirror) write(string, time.Time, any) error {
	f.writes++
	return os.ErrInvalid
}
func (f *failingMirror) flush() error { return os.ErrInvalid }
func (f *failingMirror) close() error {
	f.closed++
	return nil
}

func TestSQLiteMirrorDisablesAfterFirstRuntimeFailure(t *testing.T) {
	store, err := NewSession(t.TempDir(), model.Session{ID: "session", StartedAt: time.Now()}, false)
	if err != nil {
		t.Fatal(err)
	}
	mirror := &failingMirror{}
	store.sqlite = mirror

	err = store.WriteSample(model.PowerSample{Timestamp: time.Now()})
	var degraded *MirrorDegradedError
	if !errors.As(err, &degraded) {
		t.Fatalf("err=%v want MirrorDegradedError", err)
	}
	if mirror.writes != 1 || mirror.closed != 1 || store.sqlite != nil {
		t.Fatalf("mirror=%+v sqlite=%v", mirror, store.sqlite)
	}
	if err := store.WriteSample(model.PowerSample{Timestamp: time.Now()}); err != nil {
		t.Fatalf("canonical JSONL should continue after mirror disable: %v", err)
	}
	if mirror.writes != 1 {
		t.Fatalf("mirror retried after disable: %d", mirror.writes)
	}
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}
}

func TestSQLiteDatabaseIsPrecreatedAsPrivateRegularFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "session.sqlite3")
	file, info, err := precreateSQLiteFile(path)
	if err != nil {
		t.Fatal(err)
	}
	defer file.Close()
	if !info.Mode().IsRegular() || info.Mode().Perm() != 0o600 {
		t.Fatalf("SQLite file mode=%v want private regular 0600", info.Mode())
	}
	if _, _, err := precreateSQLiteFile(path); err == nil {
		t.Fatal("existing SQLite path was not rejected")
	}

	target := filepath.Join(t.TempDir(), "target")
	if err := os.WriteFile(target, []byte("sentinel"), 0o600); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(t.TempDir(), "session.sqlite3")
	if err := os.Symlink(target, link); err != nil {
		t.Fatal(err)
	}
	if _, _, err := precreateSQLiteFile(link); err == nil {
		t.Fatal("symlink SQLite path was not rejected")
	}
	data, err := os.ReadFile(target)
	if err != nil {
		t.Fatal(err)
	}
	if string(data) != "sentinel" {
		t.Fatalf("SQLite symlink target changed: %q", data)
	}
}

func TestIdentityAwareCleanupPreservesReplacement(t *testing.T) {
	path := filepath.Join(t.TempDir(), "database")
	createdFile, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_RDWR, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	defer createdFile.Close()
	created, err := createdFile.Stat()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(path, path+".moved"); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte("replacement"), 0o600); err != nil {
		t.Fatal(err)
	}

	removeRegularIfSame(path, created)
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if string(data) != "replacement" {
		t.Fatalf("replacement changed during cleanup: %q", data)
	}

	replacement, err := os.Lstat(path)
	if err != nil {
		t.Fatal(err)
	}
	removeRegularIfSame(path, replacement)
	if _, err := os.Lstat(path); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("owned cleanup path still exists: %v", err)
	}
}

func TestNewSessionSQLiteDatabaseMode(t *testing.T) {
	if _, err := exec.LookPath("sqlite3"); err != nil {
		t.Skip("sqlite3 is unavailable")
	}
	st, err := NewSession(t.TempDir(), model.Session{ID: "sqlite", StartedAt: time.Now()}, true)
	if err != nil {
		t.Fatal(err)
	}
	if err := st.Close(); err != nil {
		t.Fatal(err)
	}
	info, err := os.Lstat(filepath.Join(st.Dir, "session.sqlite3"))
	if err != nil {
		t.Fatal(err)
	}
	if !info.Mode().IsRegular() || info.Mode().Perm() != 0o600 {
		t.Fatalf("SQLite database mode=%v want private regular 0600", info.Mode())
	}
}

func TestLatestSessionDirUsesValidatedMetadataStartTime(t *testing.T) {
	base := t.TempDir()
	started := time.Unix(1_700_000_000, 0)
	create := func(id string, at time.Time) string {
		t.Helper()
		st, err := NewSession(base, model.Session{ID: id, StartedAt: at}, false)
		if err != nil {
			t.Fatal(err)
		}
		if err := st.Close(); err != nil {
			t.Fatal(err)
		}
		return st.Dir
	}
	older := create("older", started)
	newer := create("newer", started.Add(time.Hour))
	stray := filepath.Join(base, "sessions", "stray")
	if err := os.Mkdir(stray, 0o700); err != nil {
		t.Fatal(err)
	}
	futureMTime := started.Add(24 * time.Hour)
	for _, path := range []string{older, stray} {
		if err := os.Chtimes(path, futureMTime, futureMTime); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Chtimes(newer, started, started); err != nil {
		t.Fatal(err)
	}

	got, err := LatestSessionDir(base)
	if err != nil {
		t.Fatal(err)
	}
	want, err := filepath.Abs(newer)
	if err != nil {
		t.Fatal(err)
	}
	if got != want {
		t.Fatalf("latest session=%q want metadata-newest %q", got, want)
	}
}

func TestLatestSessionDirRejectsSymlinkedSessionsContainer(t *testing.T) {
	externalBase := t.TempDir()
	st, err := NewSession(externalBase, model.Session{ID: "external", StartedAt: time.Now()}, false)
	if err != nil {
		t.Fatal(err)
	}
	if err := st.Close(); err != nil {
		t.Fatal(err)
	}
	base := t.TempDir()
	if err := os.Symlink(filepath.Join(externalBase, "sessions"), filepath.Join(base, "sessions")); err != nil {
		t.Fatal(err)
	}
	if _, err := LatestSessionDir(base); err == nil || !strings.Contains(err.Error(), "sessions directory must be a real directory") {
		t.Fatalf("symlinked sessions discovery error=%v", err)
	}
}

func TestVisitSessionDirsHasExactEntryBound(t *testing.T) {
	base := t.TempDir()
	sessions := filepath.Join(base, "sessions")
	if err := os.Mkdir(sessions, 0o700); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"a", "b"} {
		if err := os.Mkdir(filepath.Join(sessions, name), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	visited := 0
	if err := visitSessionDirs(base, 2, func(string) error {
		visited++
		return nil
	}); err != nil {
		t.Fatalf("exact session entry limit: %v", err)
	}
	if visited != 2 {
		t.Fatalf("visited=%d want=2", visited)
	}
	if err := os.Mkdir(filepath.Join(sessions, "c"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := visitSessionDirs(base, 2, func(string) error { return nil }); err == nil ||
		!strings.Contains(err.Error(), "entry count exceeds 2") {
		t.Fatalf("over-limit session entries error=%v", err)
	}
}

func TestLatestSessionDirSkipsInvalidAndSymlinkedMetadata(t *testing.T) {
	base := t.TempDir()
	started := time.Unix(1_700_000_000, 0)
	valid, err := NewSession(base, model.Session{ID: "valid", StartedAt: started}, false)
	if err != nil {
		t.Fatal(err)
	}
	if err := valid.Close(); err != nil {
		t.Fatal(err)
	}
	sessionsDir := filepath.Join(base, "sessions")

	mismatched := filepath.Join(sessionsDir, "mismatched")
	if err := os.Mkdir(mismatched, 0o700); err != nil {
		t.Fatal(err)
	}
	writeSessionMetadata(t, filepath.Join(mismatched, "session.json"), model.Session{
		ID:        "another-id",
		StartedAt: started.Add(3 * time.Hour),
	})

	malformed := filepath.Join(sessionsDir, "malformed")
	if err := os.Mkdir(malformed, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(malformed, "session.json"), []byte("not-json"), 0o600); err != nil {
		t.Fatal(err)
	}

	external := t.TempDir()
	writeSessionMetadata(t, filepath.Join(external, "session.json"), model.Session{
		ID:        "linked",
		StartedAt: started.Add(4 * time.Hour),
	})
	if err := os.Symlink(external, filepath.Join(sessionsDir, "linked")); err != nil {
		t.Fatal(err)
	}

	symlinkMetadata := filepath.Join(sessionsDir, "symlink-metadata")
	if err := os.Mkdir(symlinkMetadata, 0o700); err != nil {
		t.Fatal(err)
	}
	externalMetadata := filepath.Join(t.TempDir(), "session.json")
	writeSessionMetadata(t, externalMetadata, model.Session{
		ID:        "symlink-metadata",
		StartedAt: started.Add(5 * time.Hour),
	})
	if err := os.Symlink(externalMetadata, filepath.Join(symlinkMetadata, "session.json")); err != nil {
		t.Fatal(err)
	}

	unsupported := filepath.Join(sessionsDir, "unsupported")
	if err := os.Mkdir(unsupported, 0o700); err != nil {
		t.Fatal(err)
	}
	writeSessionMetadata(t, filepath.Join(unsupported, "session.json"), model.Session{
		Schema:    "macpowerlab.session.v999",
		ID:        "unsupported",
		StartedAt: started.Add(6 * time.Hour),
	})

	got, err := LatestSessionDir(base)
	if err != nil {
		t.Fatal(err)
	}
	want, _ := filepath.Abs(valid.Dir)
	if got != want {
		t.Fatalf("latest valid session=%q want=%q", got, want)
	}
}

func TestSnapshotDirRejectsSessionAndSourceSymlinks(t *testing.T) {
	t.Run("session directory", func(t *testing.T) {
		base := t.TempDir()
		st, err := NewSession(base, model.Session{ID: "real", StartedAt: time.Now()}, false)
		if err != nil {
			t.Fatal(err)
		}
		if err := st.Close(); err != nil {
			t.Fatal(err)
		}
		alias := filepath.Join(base, "alias")
		if err := os.Symlink(st.Dir, alias); err != nil {
			t.Fatal(err)
		}
		if _, err := SnapshotDir(alias); err == nil || !strings.Contains(err.Error(), "real directory") {
			t.Fatalf("session symlink error=%v", err)
		}
	})

	t.Run("canonical source", func(t *testing.T) {
		base := t.TempDir()
		st, err := NewSession(base, model.Session{ID: "source", StartedAt: time.Now()}, false)
		if err != nil {
			t.Fatal(err)
		}
		if err := st.Close(); err != nil {
			t.Fatal(err)
		}
		external := filepath.Join(t.TempDir(), "samples.jsonl")
		if err := os.WriteFile(external, []byte("{}\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		samples := filepath.Join(st.Dir, "samples.jsonl")
		if err := os.Remove(samples); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(external, samples); err != nil {
			t.Fatal(err)
		}
		if _, err := SnapshotDir(st.Dir); err == nil || !strings.Contains(err.Error(), "not a regular file") {
			t.Fatalf("source symlink error=%v", err)
		}
	})
}

func TestSnapshotReaderRejectsSourceReplacementAfterCapture(t *testing.T) {
	base := t.TempDir()
	st, err := NewSession(base, model.Session{ID: "replacement", StartedAt: time.Now()}, false)
	if err != nil {
		t.Fatal(err)
	}
	if err := st.WriteSample(model.PowerSample{SessionID: "replacement", Timestamp: time.Now()}); err != nil {
		t.Fatal(err)
	}
	if err := st.Close(); err != nil {
		t.Fatal(err)
	}
	snapshot, err := SnapshotDir(st.Dir)
	if err != nil {
		t.Fatal(err)
	}
	external := filepath.Join(t.TempDir(), "samples.jsonl")
	if err := os.WriteFile(external, []byte("{}\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	samples := filepath.Join(st.Dir, "samples.jsonl")
	if err := os.Remove(samples); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(external, samples); err != nil {
		t.Fatal(err)
	}
	if err := ReadSnapshotJSONL[model.PowerSample](snapshot, "samples.jsonl", func(model.PowerSample) error {
		return nil
	}); err == nil || !strings.Contains(err.Error(), "changed identity") {
		t.Fatalf("replacement error=%v", err)
	}
}

func writeSessionMetadata(t *testing.T, path string, session model.Session) {
	t.Helper()
	data, err := json.Marshal(session)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, data, 0o600); err != nil {
		t.Fatal(err)
	}
}

func TestSessionSnapshotPinsJSONLByteBoundary(t *testing.T) {
	st, err := NewSession(t.TempDir(), model.Session{ID: "snapshot", StartedAt: time.Now()}, false)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	if err := st.WriteSample(model.PowerSample{SessionID: "snapshot", Sequence: 1, Timestamp: time.Now()}); err != nil {
		t.Fatal(err)
	}
	first, err := st.Snapshot()
	if err != nil {
		t.Fatal(err)
	}
	if err := st.WriteSample(model.PowerSample{SessionID: "snapshot", Sequence: 2, Timestamp: time.Now().Add(time.Second)}); err != nil {
		t.Fatal(err)
	}
	second, err := st.Snapshot()
	if err != nil {
		t.Fatal(err)
	}

	count := func(snapshot SessionSnapshot) int {
		t.Helper()
		limit, ok := snapshot.Limit("samples.jsonl")
		if !ok {
			t.Fatal("samples limit missing")
		}
		seen := 0
		if err := ReadJSONLPrefix[model.PowerSample](filepath.Join(snapshot.Dir, "samples.jsonl"), limit, func(model.PowerSample) error {
			seen++
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		return seen
	}
	if got := count(first); got != 1 {
		t.Fatalf("first snapshot records=%d want=1", got)
	}
	if got := count(second); got != 2 {
		t.Fatalf("second snapshot records=%d want=2", got)
	}
}

func TestLiveSampleGateRetainsOnlyLatestPendingSample(t *testing.T) {
	st, err := NewSessionWithOptions(
		t.TempDir(),
		model.Session{ID: "cadence", StartedAt: time.Now()},
		SessionOptions{SampleLogging: true},
	)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	base := time.Unix(1_700_000_000, 0)
	offer := func(sequence uint64, offset time.Duration) model.PowerSample {
		t.Helper()
		sample := model.PowerSample{
			SessionID: "cadence",
			Sequence:  sequence,
			Timestamp: base.Add(offset),
			Warnings:  []string{"original"},
		}
		if err := st.OfferSample(sample); err != nil {
			t.Fatal(err)
		}
		return sample
	}
	offer(1, 0)
	offer(2, time.Second)
	third := offer(3, 2*time.Second)
	third.Warnings[0] = "mutated-after-offer"

	// Buffer durability is independent from pending-sample publication.
	if err := st.Flush(); err != nil {
		t.Fatal(err)
	}
	if got := countSamples(t, st.Dir); got != 0 {
		t.Fatalf("samples after periodic flush=%d want=0", got)
	}
	if st.pendingSample == nil || st.pendingSample.Sequence != 3 || st.pendingSample.Warnings[0] != "original" {
		t.Fatalf("pending sample=%+v", st.pendingSample)
	}

	// The manager owns the durable clock and explicitly writes the cadence-due
	// frame. The superseded pending frame is intentionally discarded.
	if err := st.WriteSample(model.PowerSample{
		SessionID: "cadence",
		Sequence:  4,
		Timestamp: base.Add(5 * time.Second),
	}); err != nil {
		t.Fatal(err)
	}
	if err := st.Flush(); err != nil {
		t.Fatal(err)
	}
	if got := countSamples(t, st.Dir); got != 1 {
		t.Fatalf("samples at cadence boundary=%d want=1", got)
	}
	if st.pendingSample != nil {
		t.Fatalf("pending sample was not cleared: %+v", st.pendingSample)
	}
}

func TestPendingAndDirectSampleWritesReportCanonicalDurability(t *testing.T) {
	st, err := NewSessionWithOptions(
		t.TempDir(),
		model.Session{ID: "write-result", StartedAt: time.Now()},
		SessionOptions{SampleLogging: true},
	)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	base := time.Unix(1_700_000_000, 0)
	if written, err := st.FlushPendingSampleWithResult(); err != nil || written {
		t.Fatalf("empty flush written=%t err=%v", written, err)
	}
	if err := st.OfferSample(model.PowerSample{SessionID: "write-result", Timestamp: base}); err != nil {
		t.Fatal(err)
	}
	if written, err := st.FlushPendingSampleWithResult(); err != nil || !written {
		t.Fatalf("pending flush written=%t err=%v", written, err)
	}
	if written, err := st.WriteSampleWithResult(model.PowerSample{
		SessionID: "write-result",
		Timestamp: base.Add(time.Second),
	}); err != nil || !written {
		t.Fatalf("direct write written=%t err=%v", written, err)
	}
}

func TestSnapshotAndCloseFlushLatestPendingSample(t *testing.T) {
	st, err := NewSessionWithOptions(
		t.TempDir(),
		model.Session{ID: "boundaries", StartedAt: time.Now()},
		SessionOptions{SampleLogging: true},
	)
	if err != nil {
		t.Fatal(err)
	}
	base := time.Unix(1_700_000_000, 0)
	for sequence := uint64(1); sequence <= 3; sequence++ {
		if err := st.OfferSample(model.PowerSample{
			SessionID: "boundaries",
			Sequence:  sequence,
			Timestamp: base.Add(time.Duration(sequence) * time.Second),
		}); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := st.Snapshot(); err != nil {
		t.Fatal(err)
	}
	if got := countSamples(t, st.Dir); got != 1 {
		t.Fatalf("snapshot samples=%d want latest=1", got)
	}
	if err := st.OfferSample(model.PowerSample{
		SessionID: "boundaries",
		Sequence:  4,
		Timestamp: base.Add(4 * time.Second),
	}); err != nil {
		t.Fatal(err)
	}
	if err := st.Close(); err != nil {
		t.Fatal(err)
	}
	if got := countSamples(t, st.Dir); got != 2 {
		t.Fatalf("close samples=%d want=2", got)
	}
}

func TestLiveOnlyDropsDurableSamples(t *testing.T) {
	st, err := NewSessionWithOptions(
		t.TempDir(),
		model.Session{ID: "live-only", StartedAt: time.Now()},
		SessionOptions{SampleLogging: false},
	)
	if err != nil {
		t.Fatal(err)
	}
	if err := st.OfferSample(model.PowerSample{
		SessionID: "live-only",
		Sequence:  1,
		Timestamp: time.Now(),
		Attribution: model.AttributionResult{
			Apps: []model.AppPower{{Name: "App", Key: "app"}},
		},
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := st.Snapshot(); err != nil {
		t.Fatal(err)
	}
	if err := st.Close(); err != nil {
		t.Fatal(err)
	}
	if got := countSamples(t, st.Dir); got != 0 {
		t.Fatalf("live-only samples=%d want=0", got)
	}
	apps, err := os.ReadFile(filepath.Join(st.Dir, "apps.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	if len(apps) != 0 {
		t.Fatalf("live-only apps log is not empty: %q", apps)
	}
}

func TestAppLogFailureDoesNotDuplicateCanonicalSample(t *testing.T) {
	st, err := NewSessionWithOptions(
		t.TempDir(),
		model.Session{ID: "partial-write", StartedAt: time.Now()},
		SessionOptions{SampleLogging: true},
	)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	base := time.Unix(1_700_000_000, 0)
	appWriter := st.apps
	st.apps = nil
	written, err := st.WriteSampleWithResult(model.PowerSample{
		SessionID: "partial-write",
		Sequence:  1,
		Timestamp: base,
		Attribution: model.AttributionResult{
			Apps: []model.AppPower{{Key: "app", Name: "App"}},
		},
	})
	st.apps = appWriter
	if err == nil {
		t.Fatal("expected injected app writer failure")
	}
	if !written {
		t.Fatal("canonical sample write was not reported")
	}
	if st.pendingSample != nil {
		t.Fatalf("canonical sample was incorrectly retained for retry: %+v", st.pendingSample)
	}
	if err := st.OfferSample(model.PowerSample{
		SessionID: "partial-write",
		Sequence:  2,
		Timestamp: base.Add(time.Second),
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := st.Snapshot(); err != nil {
		t.Fatal(err)
	}
	if got := countSamples(t, st.Dir); got != 2 {
		t.Fatalf("canonical samples=%d want exactly first+latest", got)
	}
}

func countSamples(t *testing.T, dir string) int {
	t.Helper()
	count := 0
	if err := ReadJSONL[model.PowerSample](
		filepath.Join(dir, "samples.jsonl"),
		func(model.PowerSample) error {
			count++
			return nil
		},
	); err != nil {
		t.Fatal(err)
	}
	return count
}
