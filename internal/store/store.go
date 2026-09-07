// Package store provides streaming JSONL and optional SQLite persistence.
package store

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/Sil3ntVip3r/Mac-Power-Lab/internal/execx"
	"github.com/Sil3ntVip3r/Mac-Power-Lab/internal/model"
	"github.com/Sil3ntVip3r/Mac-Power-Lab/internal/version"
)

const (
	jsonlBufferSize            = 256 << 10
	scannerMaxRecord           = 16 << 20
	sessionMetadataMax         = 1 << 20
	sessionDirectoryReadBatch  = 256
	maxSessionDirectoryEntries = 100_000
	sqliteCloseGrace           = 5 * time.Second
)

// SessionStore owns all files for one monitoring session.
//
// All public methods are safe for concurrent use. JSONL is the canonical data
// source; SQLite is an optional mirror and its errors are surfaced rather than
// silently discarded.
type SessionStore struct {
	mu               sync.Mutex
	Dir              string
	Session          model.Session
	samples          *jsonlWriter
	apps             *jsonlWriter
	events           *jsonlWriter
	tests            *jsonlWriter
	sqlite           sqliteMirror
	sampleLogging    bool
	pendingSample    *model.PowerSample
	lastSampleLogged time.Time
	closed           bool
}

// SessionOptions configures optional mirrors and durable sample availability.
// The collector manager owns the durable cadence; the store only keeps one
// latest pending sample between explicit durable writes.
type SessionOptions struct {
	SQLite        bool
	SampleLogging bool
}

// SessionSnapshot is an immutable view of one session at a precise capture
// time. Small metadata is captured in memory; JSONL identities and byte limits
// ensure readers never follow replacement paths or consume later records.
type SessionSnapshot struct {
	Dir        string
	CapturedAt time.Time
	Limits     map[string]int64
	directory  os.FileInfo
	files      map[string]snapshotSource
}

type snapshotSource struct {
	info         os.FileInfo
	limit        int64
	capturedData []byte
	dataCaptured bool
}

// Limit returns the captured byte length for a canonical session file.
func (snapshot SessionSnapshot) Limit(name string) (int64, bool) {
	limit, ok := snapshot.Limits[name]
	return limit, ok
}

// Verify confirms that a captured session directory still names the same real
// directory. Snapshot readers perform this check again while opening each file.
func (snapshot SessionSnapshot) Verify() error {
	if snapshot.directory == nil {
		return errors.New("session snapshot has no pinned directory identity")
	}
	directory, current, err := openRealDirectory(snapshot.Dir)
	if err != nil {
		return err
	}
	closeErr := directory.Close()
	if !os.SameFile(snapshot.directory, current) {
		return errors.Join(errors.New("session snapshot directory changed identity"), closeErr)
	}
	return closeErr
}

type jsonlWriter struct {
	file *os.File
	buf  *bufio.Writer
	enc  *json.Encoder
}

type sqliteMirror interface {
	write(string, time.Time, any) error
	flush() error
	close() error
}

// Directory pinning supplies identity checkpoints around path-based operations.
// It does not make those operations an atomic openat/no-follow transaction.
type pinnedStoreDirectory struct {
	path string
	name string
	file *os.File
	info os.FileInfo
}

// MirrorDegradedError reports that canonical JSONL persistence succeeded but
// the optional SQLite mirror was disabled after a runtime failure. Callers may
// surface this once without treating the monitoring session as lost.
type MirrorDegradedError struct {
	Operation string
	Err       error
}

func (e *MirrorDegradedError) Error() string {
	return fmt.Sprintf("SQLite mirror disabled during %s: %v", e.Operation, e.Err)
}

func (e *MirrorDegradedError) Unwrap() error { return e.Err }

func pinPrivateStoreDirectory(path, name string, create bool) (*pinnedStoreDirectory, error) {
	if create {
		if err := os.MkdirAll(path, 0o700); err != nil {
			return nil, fmt.Errorf("create %s: %w", name, err)
		}
	}
	expected, err := os.Lstat(path)
	if err != nil {
		return nil, fmt.Errorf("inspect %s: %w", name, err)
	}
	if expected.Mode()&os.ModeSymlink != 0 || !expected.IsDir() {
		return nil, fmt.Errorf("%s must be a real directory, not a symlink or other file", name)
	}
	directory, err := os.Open(path)
	if err != nil {
		return nil, fmt.Errorf("open %s: %w", name, err)
	}
	actual, err := directory.Stat()
	if err != nil {
		_ = directory.Close()
		return nil, fmt.Errorf("stat %s: %w", name, err)
	}
	if !actual.IsDir() || !os.SameFile(expected, actual) {
		_ = directory.Close()
		return nil, fmt.Errorf("%s changed while opening", name)
	}
	if err := directory.Chmod(0o700); err != nil {
		_ = directory.Close()
		return nil, fmt.Errorf("set %s permissions: %w", name, err)
	}
	actual, err = directory.Stat()
	if err != nil {
		_ = directory.Close()
		return nil, fmt.Errorf("verify %s permissions: %w", name, err)
	}
	if actual.Mode().Perm() != 0o700 {
		_ = directory.Close()
		return nil, fmt.Errorf("%s must be private (0700), got %04o", name, actual.Mode().Perm())
	}
	result := &pinnedStoreDirectory{path: path, name: name, file: directory, info: actual}
	if err := result.verify(); err != nil {
		_ = directory.Close()
		return nil, err
	}
	return result, nil
}

func (directory *pinnedStoreDirectory) verify() error {
	if directory == nil || directory.file == nil || directory.info == nil {
		return errors.New("store directory is not pinned")
	}
	current, err := os.Lstat(directory.path)
	if err != nil {
		return fmt.Errorf("reinspect %s: %w", directory.name, err)
	}
	if current.Mode()&os.ModeSymlink != 0 || !current.IsDir() ||
		!os.SameFile(directory.info, current) || current.Mode().Perm() != 0o700 {
		return fmt.Errorf("%s changed identity, type, or private permissions", directory.name)
	}
	opened, err := directory.file.Stat()
	if err != nil {
		return fmt.Errorf("restat %s: %w", directory.name, err)
	}
	if !opened.IsDir() || !os.SameFile(directory.info, opened) || opened.Mode().Perm() != 0o700 {
		return fmt.Errorf("opened %s changed identity, type, or private permissions", directory.name)
	}
	return nil
}

func (directory *pinnedStoreDirectory) close() {
	if directory != nil && directory.file != nil {
		_ = directory.file.Close()
	}
}

func validateSessionID(id string) error {
	if strings.TrimSpace(id) == "" {
		return errors.New("session ID is required")
	}
	if strings.IndexByte(id, 0) >= 0 || id == "." || id == ".." || filepath.IsAbs(id) || filepath.VolumeName(id) != "" ||
		filepath.Clean(id) != id || filepath.Base(id) != id {
		return errors.New("session ID must be exactly one clean filename component")
	}
	return nil
}

func newJSONL(path string) (*jsonlWriter, error) {
	f, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		return nil, err
	}
	buffer := bufio.NewWriterSize(f, jsonlBufferSize)
	return &jsonlWriter{file: f, buf: buffer, enc: json.NewEncoder(buffer)}, nil
}

func (w *jsonlWriter) write(v any) error {
	if w == nil || w.file == nil || w.buf == nil || w.enc == nil {
		return errors.New("JSONL writer is not initialized")
	}
	return w.enc.Encode(v)
}

func (w *jsonlWriter) flush() error {
	if w == nil || w.buf == nil {
		return nil
	}
	return w.buf.Flush()
}

func (w *jsonlWriter) close() error {
	if w == nil {
		return nil
	}
	var errs []error
	if w.buf != nil {
		errs = append(errs, w.buf.Flush())
	}
	if w.file != nil {
		errs = append(errs, w.file.Sync(), w.file.Close())
	}
	return errors.Join(errs...)
}

// NewSession creates an isolated session directory with private permissions.
// Existing session IDs are rejected so two sessions can never append into the
// same JSONL files.
func NewSession(base string, session model.Session, withSQLite bool) (_ *SessionStore, retErr error) {
	return NewSessionWithOptions(base, session, SessionOptions{
		SQLite:        withSQLite,
		SampleLogging: true,
	})
}

// NewSessionWithOptions creates a session with explicit durable-sample
// behavior. Live-only sessions still retain private session/event/test files,
// but their sample and app JSONL files remain empty.
func NewSessionWithOptions(
	base string,
	session model.Session,
	options SessionOptions,
) (_ *SessionStore, retErr error) {
	if strings.TrimSpace(base) == "" {
		return nil, errors.New("session base directory is required")
	}
	if err := validateSessionID(session.ID); err != nil {
		return nil, err
	}
	base = filepath.Clean(base)
	baseDirectory, err := pinPrivateStoreDirectory(base, "session base directory", true)
	if err != nil {
		return nil, err
	}
	defer baseDirectory.close()

	sessionsDir := filepath.Join(base, "sessions")
	sessionsDirectory, err := pinPrivateStoreDirectory(sessionsDir, "sessions directory", true)
	if err != nil {
		return nil, err
	}
	defer sessionsDirectory.close()
	if err := errors.Join(baseDirectory.verify(), sessionsDirectory.verify()); err != nil {
		return nil, fmt.Errorf("verify session container: %w", err)
	}

	dir := filepath.Join(sessionsDir, session.ID)
	if err := os.Mkdir(dir, 0o700); err != nil {
		return nil, fmt.Errorf("create unique session directory: %w", err)
	}
	dirInfo, statErr := os.Lstat(dir)
	if statErr != nil {
		return nil, fmt.Errorf("inspect unique session directory: %w", statErr)
	}
	cleanupDir := true
	defer func() {
		if retErr != nil && cleanupDir {
			removeAllDirectoryIfSame(dir, dirInfo)
		}
	}()
	sessionDirectory, err := pinPrivateStoreDirectory(dir, "session directory", false)
	if err != nil {
		return nil, err
	}
	defer sessionDirectory.close()
	verifyDirectories := func() error {
		return errors.Join(
			baseDirectory.verify(),
			sessionsDirectory.verify(),
			sessionDirectory.verify(),
		)
	}
	if err := verifyDirectories(); err != nil {
		return nil, fmt.Errorf("verify session directories: %w", err)
	}

	session.DataDirectory = dir
	if err := validateSessionMetadataSize(session); err != nil {
		return nil, err
	}
	s := &SessionStore{
		Dir:           dir,
		Session:       session,
		sampleLogging: options.SampleLogging,
	}
	cleanupWriters := func() {
		_ = errors.Join(
			s.samples.close(),
			s.apps.close(),
			s.events.close(),
			s.tests.close(),
		)
		if s.sqlite != nil {
			_ = s.sqlite.close()
		}
	}

	if s.samples, err = newJSONL(filepath.Join(dir, "samples.jsonl")); err != nil {
		cleanupWriters()
		return nil, fmt.Errorf("create samples log: %w", err)
	}
	if s.apps, err = newJSONL(filepath.Join(dir, "apps.jsonl")); err != nil {
		cleanupWriters()
		return nil, fmt.Errorf("create apps log: %w", err)
	}
	if s.events, err = newJSONL(filepath.Join(dir, "events.jsonl")); err != nil {
		cleanupWriters()
		return nil, fmt.Errorf("create events log: %w", err)
	}
	if s.tests, err = newJSONL(filepath.Join(dir, "test_runs.jsonl")); err != nil {
		cleanupWriters()
		return nil, fmt.Errorf("create test-runs log: %w", err)
	}

	if options.SQLite {
		s.sqlite, err = newSQLite(filepath.Join(dir, "session.sqlite3"))
		if err != nil {
			var missing *exec.Error
			if !errors.As(err, &missing) {
				cleanupWriters()
				return nil, fmt.Errorf("initialize SQLite mirror: %w", err)
			}
			// sqlite3 is an optional capability. Absence is not session failure.
			s.sqlite = nil
		}
	}
	if err := verifyDirectories(); err != nil {
		cleanupWriters()
		return nil, fmt.Errorf("verify session directories before metadata publication: %w", err)
	}
	if err := s.writeSession(); err != nil {
		cleanupWriters()
		return nil, fmt.Errorf("write session metadata: %w", err)
	}
	if err := verifyDirectories(); err != nil {
		cleanupWriters()
		return nil, fmt.Errorf("verify session directories after metadata publication: %w", err)
	}
	cleanupDir = false
	return s, nil
}

func (s *SessionStore) WriteSample(v model.PowerSample) error {
	_, err := s.WriteSampleWithResult(v)
	return err
}

// WriteSampleWithResult writes a cadence-due sample and reports whether the
// canonical JSONL record was written, even if a later app-row or mirror write
// returned an error.
func (s *SessionStore) WriteSampleWithResult(v model.PowerSample) (bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return false, errors.New("store closed")
	}
	if !s.sampleLogging {
		return false, nil
	}
	copyValue := clonePowerSample(v)
	if err := normalizeRecordSchema(&copyValue.Schema, version.PowerSampleSchema, "power sample"); err != nil {
		return false, err
	}
	if err := normalizeRecordSessionID(&copyValue.SessionID, s.Session.ID, "power sample"); err != nil {
		return false, err
	}
	if err := normalizeAppPowerSchemas(copyValue.Attribution.Apps); err != nil {
		return false, err
	}
	if err := s.validateSampleTimestampLocked(copyValue.Timestamp); err != nil {
		return false, err
	}
	err := s.writeSampleLocked(copyValue)
	written := s.lastSampleLogged.Equal(copyValue.Timestamp)
	if written {
		s.pendingSample = nil
	}
	return written, err
}

// OfferSample replaces the one in-memory pending sample without performing a
// durable write. The collector manager is the single owner of the log clock.
func (s *SessionStore) OfferSample(v model.PowerSample) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return errors.New("store closed")
	}
	if !s.sampleLogging {
		return nil
	}
	copyValue := clonePowerSample(v)
	if err := normalizeRecordSchema(&copyValue.Schema, version.PowerSampleSchema, "power sample"); err != nil {
		return err
	}
	if err := normalizeRecordSessionID(&copyValue.SessionID, s.Session.ID, "power sample"); err != nil {
		return err
	}
	if err := normalizeAppPowerSchemas(copyValue.Attribution.Apps); err != nil {
		return err
	}
	if err := s.validateSampleTimestampLocked(copyValue.Timestamp); err != nil {
		return err
	}
	if s.pendingSample != nil && !copyValue.Timestamp.After(s.pendingSample.Timestamp) {
		return fmt.Errorf(
			"pending sample timestamp must advance beyond %s: %s",
			s.pendingSample.Timestamp.Format(time.RFC3339Nano),
			copyValue.Timestamp.Format(time.RFC3339Nano),
		)
	}
	s.pendingSample = &copyValue
	return nil
}

func normalizeAppPowerSchemas(apps []model.AppPower) error {
	for index := range apps {
		if err := normalizeRecordSchema(&apps[index].Schema, version.AppPowerSchema, "application attribution"); err != nil {
			return err
		}
	}
	return nil
}

func normalizeRecordSchema(schema *string, current, name string) error {
	if *schema == "" {
		*schema = current
		return nil
	}
	if *schema != current {
		return fmt.Errorf("unsupported %s schema %q", name, *schema)
	}
	return nil
}

func normalizeRecordSessionID(sessionID *string, current, name string) error {
	if *sessionID == "" {
		*sessionID = current
		return nil
	}
	if *sessionID != current {
		return fmt.Errorf("%s session %q does not match session %q", name, *sessionID, current)
	}
	return nil
}

func (s *SessionStore) validateSampleTimestampLocked(timestamp time.Time) error {
	if timestamp.IsZero() {
		return errors.New("sample timestamp is required")
	}
	if !s.lastSampleLogged.IsZero() && !timestamp.After(s.lastSampleLogged) {
		return fmt.Errorf(
			"sample timestamp must advance beyond %s: %s",
			s.lastSampleLogged.Format(time.RFC3339Nano),
			timestamp.Format(time.RFC3339Nano),
		)
	}
	return nil
}

func (s *SessionStore) writeSampleLocked(v model.PowerSample) error {
	if err := s.samples.write(v); err != nil {
		return fmt.Errorf("write sample JSONL: %w", err)
	}
	// samples.jsonl is the canonical sample stream. Advance its durable gate
	// immediately so a later app-row or optional-mirror failure cannot cause a
	// duplicate canonical sample on the next offer.
	s.lastSampleLogged = v.Timestamp
	for _, app := range v.Attribution.Apps {
		if err := s.apps.write(app); err != nil {
			return fmt.Errorf("write app JSONL: %w", err)
		}
	}
	if s.sqlite != nil {
		if err := s.sqlite.write("samples", v.Timestamp, v); err != nil {
			return s.disableSQLiteLocked("sample write", err)
		}
		for _, app := range v.Attribution.Apps {
			if err := s.sqlite.write("apps", v.Timestamp, app); err != nil {
				return s.disableSQLiteLocked("app write", err)
			}
		}
	}
	return nil
}

// FlushPendingSample durably writes the latest pending live sample regardless
// of cadence. It is reserved for semantic boundaries, not periodic buffer
// flushing, so a slow log cadence cannot accidentally become a two-second one.
func (s *SessionStore) FlushPendingSample() error {
	_, err := s.FlushPendingSampleWithResult()
	return err
}

// FlushPendingSampleWithResult reports whether a pending canonical sample was
// written. This lets lifecycle owners acknowledge additive sample markers at
// semantic boundaries without inspecting store internals.
func (s *SessionStore) FlushPendingSampleWithResult() (bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return false, nil
	}
	return s.flushPendingSampleLockedWithResult()
}

func (s *SessionStore) flushPendingSampleLocked() error {
	_, err := s.flushPendingSampleLockedWithResult()
	return err
}

func (s *SessionStore) flushPendingSampleLockedWithResult() (bool, error) {
	if s.pendingSample == nil {
		return false, nil
	}
	pending := clonePowerSample(*s.pendingSample)
	err := s.writeSampleLocked(pending)
	written := s.lastSampleLogged.Equal(pending.Timestamp)
	if written {
		s.pendingSample = nil
	}
	return written, err
}

func (s *SessionStore) WriteEvent(v model.Event) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return errors.New("store closed")
	}
	if err := normalizeRecordSchema(&v.Schema, version.EventSchema, "event"); err != nil {
		return err
	}
	if err := normalizeRecordSessionID(&v.SessionID, s.Session.ID, "event"); err != nil {
		return err
	}
	if err := s.events.write(v); err != nil {
		return fmt.Errorf("write event JSONL: %w", err)
	}
	if s.sqlite != nil {
		if err := s.sqlite.write("events", v.Timestamp, v); err != nil {
			return s.disableSQLiteLocked("event write", err)
		}
	}
	return nil
}

func (s *SessionStore) WriteTestRun(v model.TestRun) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return errors.New("store closed")
	}
	if err := normalizeRecordSchema(&v.Schema, version.TestRunSchema, "benchmark run"); err != nil {
		return err
	}
	if err := normalizeRecordSessionID(&v.SessionID, s.Session.ID, "benchmark run"); err != nil {
		return err
	}
	if err := s.tests.write(v); err != nil {
		return fmt.Errorf("write test-run JSONL: %w", err)
	}
	if s.sqlite != nil {
		if err := s.sqlite.write("test_runs", v.StartedAt, v); err != nil {
			return s.disableSQLiteLocked("test-run write", err)
		}
	}
	return nil
}

func (s *SessionStore) disableSQLiteLocked(operation string, cause error) error {
	if s.sqlite == nil {
		return nil
	}
	sink := s.sqlite
	s.sqlite = nil
	closeErr := sink.close()
	return &MirrorDegradedError{
		Operation: operation,
		Err:       errors.Join(cause, closeErr),
	}
}

// Snapshot flushes canonical JSONL writers and captures byte boundaries while
// holding the store mutex. The monitor may resume writing immediately afterward;
// report readers remain pinned to these limits and therefore see a consistent,
// cumulative view through CapturedAt without pausing collection for the full
// report-generation duration.
func (s *SessionStore) Snapshot() (SessionSnapshot, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	if !s.closed {
		if err := s.flushPendingSampleLocked(); err != nil {
			return SessionSnapshot{}, fmt.Errorf("flush pending session sample: %w", err)
		}
		if err := errors.Join(
			s.samples.flush(),
			s.apps.flush(),
			s.events.flush(),
			s.tests.flush(),
		); err != nil {
			return SessionSnapshot{}, fmt.Errorf("flush session snapshot: %w", err)
		}
	}
	return snapshotDir(s.Dir, time.Now())
}

// SnapshotDir captures an already-closed or externally selected session.
func SnapshotDir(dir string) (SessionSnapshot, error) {
	return snapshotDir(dir, time.Now())
}

func snapshotDir(dir string, capturedAt time.Time) (SessionSnapshot, error) {
	dir = filepath.Clean(strings.TrimSpace(dir))
	if dir == "." || dir == "" {
		return SessionSnapshot{}, errors.New("session snapshot directory is required")
	}
	var err error
	dir, err = filepath.Abs(dir)
	if err != nil {
		return SessionSnapshot{}, fmt.Errorf("resolve session snapshot directory: %w", err)
	}
	directory, directoryInfo, err := openRealDirectory(dir)
	if err != nil {
		return SessionSnapshot{}, err
	}
	if err := directory.Close(); err != nil {
		return SessionSnapshot{}, fmt.Errorf("close session snapshot directory: %w", err)
	}

	limits := make(map[string]int64, 4)
	files := make(map[string]snapshotSource, 5)
	for _, name := range []string{"session.json", "samples.jsonl", "apps.jsonl", "events.jsonl", "test_runs.jsonl"} {
		path := filepath.Join(dir, name)
		expected, statErr := os.Lstat(path)
		switch {
		case statErr == nil:
			if !expected.Mode().IsRegular() {
				return SessionSnapshot{}, fmt.Errorf("snapshot source is not a regular file: %s", name)
			}
			file, actual, openErr := openExpectedRegular(path, expected)
			if openErr != nil {
				return SessionSnapshot{}, fmt.Errorf("open snapshot source %s: %w", name, openErr)
			}
			source := snapshotSource{info: actual, limit: actual.Size()}
			if name == "session.json" {
				if actual.Size() > sessionMetadataMax {
					_ = file.Close()
					return SessionSnapshot{}, fmt.Errorf("snapshot source %s exceeds %d bytes", name, sessionMetadataMax)
				}
				data, readErr := io.ReadAll(io.LimitReader(file, actual.Size()))
				if readErr != nil {
					_ = file.Close()
					return SessionSnapshot{}, fmt.Errorf("read snapshot source %s: %w", name, readErr)
				}
				if int64(len(data)) != actual.Size() {
					_ = file.Close()
					return SessionSnapshot{}, fmt.Errorf("snapshot source %s changed size while reading", name)
				}
				source.capturedData = data
				source.dataCaptured = true
			}
			if closeErr := file.Close(); closeErr != nil {
				return SessionSnapshot{}, fmt.Errorf("close snapshot source %s: %w", name, closeErr)
			}
			files[name] = source
			if name != "session.json" {
				limits[name] = actual.Size()
			}
		case errors.Is(statErr, os.ErrNotExist):
			if name == "session.json" {
				return SessionSnapshot{}, errors.New("session snapshot is missing session.json")
			}
			continue
		default:
			return SessionSnapshot{}, fmt.Errorf("stat snapshot source %s: %w", name, statErr)
		}
	}
	snapshot := SessionSnapshot{
		Dir:        dir,
		CapturedAt: capturedAt,
		Limits:     limits,
		directory:  directoryInfo,
		files:      files,
	}
	if err := snapshot.Verify(); err != nil {
		return SessionSnapshot{}, err
	}
	return snapshot, nil
}

func openRealDirectory(path string) (*os.File, os.FileInfo, error) {
	expected, err := os.Lstat(path)
	if err != nil {
		return nil, nil, fmt.Errorf("inspect directory %s: %w", path, err)
	}
	if expected.Mode()&os.ModeSymlink != 0 || !expected.IsDir() {
		return nil, nil, fmt.Errorf("path must be a real directory, not a symlink or other file: %s", path)
	}
	directory, err := os.Open(path)
	if err != nil {
		return nil, nil, fmt.Errorf("open directory %s: %w", path, err)
	}
	actual, err := directory.Stat()
	if err != nil {
		_ = directory.Close()
		return nil, nil, fmt.Errorf("stat opened directory %s: %w", path, err)
	}
	if !actual.IsDir() || !os.SameFile(expected, actual) {
		_ = directory.Close()
		return nil, nil, fmt.Errorf("directory changed while opening: %s", path)
	}
	return directory, actual, nil
}

func openExpectedRegular(path string, expected os.FileInfo) (*os.File, os.FileInfo, error) {
	current, err := os.Lstat(path)
	if err != nil {
		return nil, nil, err
	}
	if expected == nil || !current.Mode().IsRegular() || !os.SameFile(expected, current) {
		return nil, nil, fmt.Errorf("regular file changed identity before open: %s", path)
	}
	file, err := os.Open(path)
	if err != nil {
		return nil, nil, err
	}
	actual, err := file.Stat()
	if err != nil {
		_ = file.Close()
		return nil, nil, err
	}
	if !actual.Mode().IsRegular() || !os.SameFile(expected, actual) {
		_ = file.Close()
		return nil, nil, fmt.Errorf("regular file changed identity while opening: %s", path)
	}
	return file, actual, nil
}

func (snapshot SessionSnapshot) openSource(name string) (*os.File, int64, error) {
	if err := snapshot.Verify(); err != nil {
		return nil, 0, err
	}
	source, ok := snapshot.files[name]
	if !ok || source.info == nil {
		return nil, 0, os.ErrNotExist
	}
	file, actual, err := openExpectedRegular(filepath.Join(snapshot.Dir, name), source.info)
	if err != nil {
		return nil, 0, err
	}
	if actual.Size() < source.limit {
		_ = file.Close()
		return nil, 0, fmt.Errorf("snapshot source %s was truncated after capture", name)
	}
	return file, source.limit, nil
}

// ReadSnapshotFile returns the captured bytes for small snapshot metadata. For
// other regular files it reads the pinned byte range and rejects replacement.
func ReadSnapshotFile(snapshot SessionSnapshot, name string, max int64) ([]byte, error) {
	if max < 1 {
		return nil, errors.New("snapshot file size limit must be positive")
	}
	source, ok := snapshot.files[name]
	if !ok || source.info == nil {
		return nil, os.ErrNotExist
	}
	if source.dataCaptured {
		if err := snapshot.Verify(); err != nil {
			return nil, err
		}
		if int64(len(source.capturedData)) > max {
			return nil, fmt.Errorf("snapshot source %s exceeds %d bytes", name, max)
		}
		return bytes.Clone(source.capturedData), nil
	}
	file, limit, err := snapshot.openSource(name)
	if err != nil {
		return nil, err
	}
	defer file.Close()
	if limit > max {
		return nil, fmt.Errorf("snapshot source %s exceeds %d bytes", name, max)
	}
	data, err := io.ReadAll(io.LimitReader(file, limit))
	if err != nil {
		return nil, err
	}
	if int64(len(data)) != limit {
		return nil, fmt.Errorf("snapshot source %s was truncated while reading", name)
	}
	return data, nil
}

func readSnapshotSession(snapshot SessionSnapshot) (model.Session, error) {
	var session model.Session
	data, err := ReadSnapshotFile(snapshot, "session.json", sessionMetadataMax)
	if err != nil {
		return session, fmt.Errorf("read session metadata: %w", err)
	}
	decoder := json.NewDecoder(bytes.NewReader(data))
	if err := decoder.Decode(&session); err != nil {
		return session, fmt.Errorf("decode session metadata: %w", err)
	}
	if err := decoder.Decode(&struct{}{}); err != io.EOF {
		return session, errors.New("session metadata must contain exactly one JSON value")
	}
	return session, nil
}

func validateSessionMetadata(session model.Session, dir string) error {
	if session.Schema != "" && session.Schema != version.SessionSchema {
		return fmt.Errorf("unsupported session schema %q", session.Schema)
	}
	wantID := filepath.Base(dir)
	if strings.TrimSpace(session.ID) == "" || session.ID != wantID {
		return fmt.Errorf("session metadata ID %q does not match directory %q", session.ID, wantID)
	}
	if session.StartedAt.IsZero() {
		return errors.New("session metadata has no start time")
	}
	if !session.EndedAt.IsZero() && session.EndedAt.Before(session.StartedAt) {
		return errors.New("session metadata end time precedes start time")
	}
	return nil
}

// Flush persists all buffered data without closing the session.
func (s *SessionStore) Flush() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return nil
	}
	var errs []error
	errs = append(errs,
		s.samples.flush(),
		s.apps.flush(),
		s.events.flush(),
		s.tests.flush(),
	)
	if s.sqlite != nil {
		if err := s.sqlite.flush(); err != nil {
			errs = append(errs, s.disableSQLiteLocked("flush", err))
		}
	}
	return errors.Join(errs...)
}

func (s *SessionStore) Close() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return nil
	}
	pendingErr := s.flushPendingSampleLocked()
	s.closed = true
	s.Session.EndedAt = time.Now()

	var errs []error
	errs = append(errs, pendingErr)
	errs = append(errs, s.writeSession())
	errs = append(errs,
		s.samples.close(),
		s.apps.close(),
		s.events.close(),
		s.tests.close(),
	)
	if s.sqlite != nil {
		errs = append(errs, s.sqlite.close())
	}
	return errors.Join(errs...)
}

func clonePowerSample(value model.PowerSample) model.PowerSample {
	value.Components.Clusters = append([]model.ClusterSample(nil), value.Components.Clusters...)
	value.Attribution.Apps = append([]model.AppPower(nil), value.Attribution.Apps...)
	if value.CollectorStatus != nil {
		statuses := make(map[string]string, len(value.CollectorStatus))
		for key, item := range value.CollectorStatus {
			statuses[key] = item
		}
		value.CollectorStatus = statuses
	}
	value.Warnings = append([]string(nil), value.Warnings...)
	return value
}

func (s *SessionStore) writeSession() error {
	return atomicJSON(filepath.Join(s.Dir, "session.json"), s.Session, sessionMetadataMax)
}

func validateSessionMetadataSize(session model.Session) error {
	if _, err := marshalBoundedJSON(session, sessionMetadataMax); err != nil {
		return fmt.Errorf("session metadata: %w", err)
	}
	// Close always republishes EndedAt, even if a caller supplied one at startup.
	// Reserve the longest RFC3339Nano representation so every accepted session
	// remains writable at that lifecycle boundary without exceeding the reader's
	// fixed limit.
	closed := session
	closed.EndedAt = time.Date(
		9999, time.December, 31, 23, 59, 59, 999_999_999,
		time.FixedZone("", 23*60*60+59*60),
	)
	if _, err := marshalBoundedJSON(closed, sessionMetadataMax); err != nil {
		return fmt.Errorf("session metadata leaves no bounded space for the end time: %w", err)
	}
	return nil
}

func marshalBoundedJSON(v any, max int64) ([]byte, error) {
	if max < 1 {
		return nil, errors.New("JSON size limit must be positive")
	}
	b, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return nil, err
	}
	if int64(len(b)) > max {
		return nil, fmt.Errorf("JSON exceeds %d bytes: %d", max, len(b))
	}
	return b, nil
}

func atomicJSON(path string, v any, max int64) error {
	b, err := marshalBoundedJSON(v, max)
	if err != nil {
		return err
	}
	dir := filepath.Dir(path)
	tmp, err := os.CreateTemp(dir, "."+filepath.Base(path)+"-*.tmp")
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
		removeRegularIfSame(tmpPath, tmpInfo)
		_ = tmp.Close()
	}()
	if err := tmp.Chmod(0o600); err != nil {
		return err
	}
	if _, err := tmp.Write(b); err != nil {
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

// ReadJSONL streams a complete JSONL file one object at a time without
// unbounded memory.
func ReadJSONL[T any](path string, fn func(T) error) error {
	return ReadJSONLPrefix(path, -1, fn)
}

// ReadJSONLPrefix reads at most limit bytes. A non-negative limit should come
// from SessionSnapshot and is guaranteed to end at a flushed record boundary.
// Passing -1 reads the complete file.
func ReadJSONLPrefix[T any](path string, limit int64, fn func(T) error) error {
	if fn == nil {
		return errors.New("JSONL callback is required")
	}
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	defer f.Close()

	var reader io.Reader = f
	if limit >= 0 {
		reader = io.LimitReader(f, limit)
	}
	return readJSONL(path, reader, fn)
}

// ReadSnapshotJSONL streams the byte range and filesystem identity captured by
// SessionSnapshot. A replaced path, symlink, or truncated file is rejected.
func ReadSnapshotJSONL[T any](snapshot SessionSnapshot, name string, fn func(T) error) error {
	if fn == nil {
		return errors.New("JSONL callback is required")
	}
	file, limit, err := snapshot.openSource(name)
	if err != nil {
		return err
	}
	defer file.Close()
	publicLimit, ok := snapshot.Limit(name)
	if !ok || publicLimit != limit {
		return fmt.Errorf("snapshot limit for %s changed after capture", name)
	}
	return readJSONL(filepath.Join(snapshot.Dir, name), io.LimitReader(file, limit), fn)
}

func readJSONL[T any](path string, reader io.Reader, fn func(T) error) error {
	scanner := bufio.NewScanner(reader)
	scanner.Buffer(make([]byte, 64<<10), scannerMaxRecord)
	line := 0
	for scanner.Scan() {
		line++
		var value T
		if err := json.Unmarshal(scanner.Bytes(), &value); err != nil {
			return fmt.Errorf("%s line %d: %w", path, line, err)
		}
		if err := fn(value); err != nil {
			return err
		}
	}
	return scanner.Err()
}

type sqliteSink struct {
	cmd    *exec.Cmd
	in     *bufio.Writer
	stdin  io.WriteCloser
	stderr *execx.LimitedBuffer
	mu     sync.Mutex
	closed bool
}

func newSQLite(path string) (_ *sqliteSink, retErr error) {
	bin, err := exec.LookPath("sqlite3")
	if err != nil {
		return nil, err
	}
	database, expected, err := precreateSQLiteFile(path)
	if err != nil {
		return nil, err
	}
	cleanupDatabase := true
	defer func() {
		if retErr != nil && cleanupDatabase {
			removeRegularIfSame(path, expected)
		}
		_ = database.Close()
	}()
	cmd := exec.Command(bin, path)
	pipe, err := cmd.StdinPipe()
	if err != nil {
		return nil, err
	}
	stderr := execx.NewLimitedBuffer(1 << 20)
	cmd.Stderr = stderr
	if err := cmd.Start(); err != nil {
		_ = pipe.Close()
		return nil, err
	}
	sink := &sqliteSink{
		cmd:    cmd,
		in:     bufio.NewWriterSize(pipe, 128<<10),
		stdin:  pipe,
		stderr: stderr,
	}
	const schema = "PRAGMA journal_mode=WAL; PRAGMA synchronous=NORMAL; " +
		"CREATE TABLE IF NOT EXISTS records(" +
		"kind TEXT NOT NULL, timestamp TEXT NOT NULL, json TEXT NOT NULL); " +
		"CREATE INDEX IF NOT EXISTS records_kind_time ON records(kind,timestamp);\n"
	if _, err := sink.in.WriteString(schema); err != nil {
		_ = sink.close()
		return nil, err
	}
	if err := sink.in.Flush(); err != nil {
		_ = sink.close()
		return nil, err
	}
	current, err := os.Lstat(path)
	if err != nil {
		_ = sink.close()
		return nil, fmt.Errorf("verify SQLite database: %w", err)
	}
	if !current.Mode().IsRegular() || !os.SameFile(expected, current) || current.Mode().Perm() != 0o600 {
		_ = sink.close()
		return nil, errors.New("SQLite database changed identity, type, or private permissions during startup")
	}
	cleanupDatabase = false
	return sink, nil
}

func precreateSQLiteFile(path string) (_ *os.File, _ os.FileInfo, retErr error) {
	file, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		return nil, nil, fmt.Errorf("precreate SQLite database: %w", err)
	}
	created, err := file.Stat()
	if err != nil {
		_ = file.Close()
		return nil, nil, fmt.Errorf("stat precreated SQLite database: %w", err)
	}
	cleanup := true
	defer func() {
		if retErr != nil && cleanup {
			removeRegularIfSame(path, created)
			_ = file.Close()
		}
	}()
	if err := file.Chmod(0o600); err != nil {
		return nil, nil, fmt.Errorf("set SQLite database permissions: %w", err)
	}
	opened, err := file.Stat()
	if err != nil {
		return nil, nil, fmt.Errorf("stat SQLite database: %w", err)
	}
	if !opened.Mode().IsRegular() || opened.Mode().Perm() != 0o600 {
		return nil, nil, fmt.Errorf("SQLite database must be a private regular file (0600), got %v", opened.Mode())
	}
	current, err := os.Lstat(path)
	if err != nil {
		return nil, nil, fmt.Errorf("reinspect SQLite database: %w", err)
	}
	if !current.Mode().IsRegular() || !os.SameFile(opened, current) || current.Mode().Perm() != 0o600 {
		return nil, nil, errors.New("SQLite database changed identity, type, or private permissions after creation")
	}
	cleanup = false
	return file, current, nil
}

func removeRegularIfSame(path string, expected os.FileInfo) {
	current, err := os.Lstat(path)
	if err != nil || expected == nil || !current.Mode().IsRegular() || !os.SameFile(expected, current) {
		return
	}
	_ = os.Remove(path)
}

func removeAllDirectoryIfSame(path string, expected os.FileInfo) {
	current, err := os.Lstat(path)
	if err != nil || expected == nil || !current.IsDir() || current.Mode()&os.ModeSymlink != 0 || !os.SameFile(expected, current) {
		return
	}
	_ = os.RemoveAll(path)
}

func (s *sqliteSink) write(kind string, ts time.Time, v any) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return errors.New("SQLite sink closed")
	}
	b, err := json.Marshal(v)
	if err != nil {
		return err
	}
	kind = strings.ReplaceAll(kind, "'", "''")
	payload := strings.ReplaceAll(string(b), "'", "''")
	_, err = fmt.Fprintf(
		s.in,
		"INSERT INTO records(kind,timestamp,json) VALUES('%s','%s','%s');\n",
		kind,
		ts.Format(time.RFC3339Nano),
		payload,
	)
	return err
}

func (s *sqliteSink) flush() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return nil
	}
	return s.in.Flush()
}

func (s *sqliteSink) close() error {
	if s == nil {
		return nil
	}
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return nil
	}
	s.closed = true
	var writeErr error
	if s.in != nil {
		if _, err := s.in.WriteString("PRAGMA wal_checkpoint(TRUNCATE);\n.quit\n"); err != nil {
			writeErr = errors.Join(writeErr, err)
		}
		if err := s.in.Flush(); err != nil {
			writeErr = errors.Join(writeErr, err)
		}
	}
	if s.stdin != nil {
		if err := s.stdin.Close(); err != nil {
			writeErr = errors.Join(writeErr, err)
		}
	}
	s.mu.Unlock()

	done := make(chan error, 1)
	go func() { done <- s.cmd.Wait() }()
	var waitErr error
	select {
	case waitErr = <-done:
	case <-time.After(sqliteCloseGrace):
		_ = s.cmd.Process.Kill()
		waitErr = <-done
		waitErr = errors.Join(errors.New("sqlite3 close timed out"), waitErr)
	}
	if waitErr != nil {
		waitErr = fmt.Errorf("sqlite3 failed: %w: %s", waitErr, strings.TrimSpace(string(s.stderr.Bytes())))
	}
	return errors.Join(writeErr, waitErr)
}

// VisitSessionDirs visits real directory entries in the private sessions
// container in bounded batches. The base and sessions directory identities are
// checked around every callback so automatic discovery never follows a static
// symlinked container.
func VisitSessionDirs(base string, visit func(string) error) error {
	return visitSessionDirs(base, maxSessionDirectoryEntries, visit)
}

func visitSessionDirs(base string, maxEntries int, visit func(string) error) error {
	if visit == nil {
		return errors.New("session directory visitor is required")
	}
	if maxEntries < 1 {
		return errors.New("session directory entry limit must be positive")
	}
	base = filepath.Clean(strings.TrimSpace(base))
	if base == "." || base == "" {
		return errors.New("session base directory is required")
	}
	var err error
	base, err = filepath.Abs(base)
	if err != nil {
		return fmt.Errorf("resolve session base directory: %w", err)
	}
	baseDirectory, err := pinPrivateStoreDirectory(base, "session base directory", false)
	if err != nil {
		return err
	}
	defer baseDirectory.close()
	sessionsPath := filepath.Join(base, "sessions")
	sessionsDirectory, err := pinPrivateStoreDirectory(sessionsPath, "sessions directory", false)
	if err != nil {
		return err
	}
	defer sessionsDirectory.close()
	verifyContainer := func() error {
		return errors.Join(baseDirectory.verify(), sessionsDirectory.verify())
	}
	if err := verifyContainer(); err != nil {
		return fmt.Errorf("verify session container: %w", err)
	}

	entryCount := 0
	for {
		entries, readErr := sessionsDirectory.file.ReadDir(sessionDirectoryReadBatch)
		for _, entry := range entries {
			entryCount++
			if entryCount > maxEntries {
				return fmt.Errorf("session directory entry count exceeds %d", maxEntries)
			}
			if !entry.IsDir() {
				continue
			}
			if err := verifyContainer(); err != nil {
				return fmt.Errorf("verify session container before visiting %q: %w", entry.Name(), err)
			}
			if err := visit(filepath.Join(sessionsPath, entry.Name())); err != nil {
				return err
			}
			if err := verifyContainer(); err != nil {
				return fmt.Errorf("verify session container after visiting %q: %w", entry.Name(), err)
			}
		}
		switch {
		case errors.Is(readErr, io.EOF):
			return verifyContainer()
		case readErr != nil:
			return fmt.Errorf("read sessions directory: %w", readErr)
		}
	}
}

// LatestSessionDir returns the valid session with the newest metadata start
// time. Directory mtimes and unrelated directories are not session identity.
func LatestSessionDir(base string) (string, error) {
	var latest string
	var latestTime time.Time
	err := VisitSessionDirs(base, func(dir string) error {
		snapshot, snapshotErr := snapshotDir(dir, time.Now())
		if snapshotErr != nil {
			return nil
		}
		session, sessionErr := readSnapshotSession(snapshot)
		if sessionErr != nil {
			return nil
		}
		if validateErr := validateSessionMetadata(session, snapshot.Dir); validateErr != nil {
			return nil
		}
		if session.StartedAt.After(latestTime) ||
			(session.StartedAt.Equal(latestTime) && (latest == "" || dir > latest)) {
			latestTime = session.StartedAt
			latest = dir
		}
		return nil
	})
	if err != nil {
		return "", err
	}
	if latest == "" {
		return "", errors.New("no sessions found")
	}
	return latest, nil
}

// ContextFlush periodically flushes buffers for crash resilience. Errors are
// reported through onError when provided.
func (s *SessionStore) ContextFlush(
	ctx context.Context,
	interval time.Duration,
	onError func(error),
) {
	if interval <= 0 {
		interval = 2 * time.Second
	}
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			if err := s.Flush(); err != nil && onError != nil {
				onError(fmt.Errorf("flush session store: %w", err))
			}
		}
	}
}
