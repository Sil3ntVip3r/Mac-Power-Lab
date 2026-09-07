package archive

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestCreate(t *testing.T) {
	root := filepath.Join(t.TempDir(), "session")
	if err := os.MkdirAll(root, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "a.txt"), []byte("a"), 0o600); err != nil {
		t.Fatal(err)
	}
	out := filepath.Join(t.TempDir(), "out.tar.gz")
	if err := Create(root, out); err != nil {
		t.Fatal(err)
	}
	if info, err := os.Stat(out); err != nil || info.Size() == 0 {
		t.Fatalf("archive err=%v info=%v", err, info)
	}
}

func TestCreateExcludesCredentialsAndTransientFiles(t *testing.T) {
	root := filepath.Join(t.TempDir(), "MacPowerLab")
	if err := os.MkdirAll(root, 0o700); err != nil {
		t.Fatal(err)
	}
	for name, contents := range map[string]string{
		"session.json":                       "safe",
		"api.token":                          "secret",
		"api.token.address":                  "127.0.0.1",
		"Launch MacPowerLab Backend.command": "private path",
		"session.sqlite3-wal":                "transient",
		"private.pem":                        "key",
	} {
		if err := os.WriteFile(filepath.Join(root, name), []byte(contents), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	out := filepath.Join(t.TempDir(), "support.tar.gz")
	if err := Create(root, out); err != nil {
		t.Fatal(err)
	}

	file, err := os.Open(out)
	if err != nil {
		t.Fatal(err)
	}
	defer file.Close()
	gzipReader, err := gzip.NewReader(file)
	if err != nil {
		t.Fatal(err)
	}
	defer gzipReader.Close()
	tarReader := tar.NewReader(gzipReader)
	var manifest Manifest
	seen := make(map[string]bool)
	for {
		header, err := tarReader.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			t.Fatal(err)
		}
		seen[header.Name] = true
		if header.Name == "MANIFEST_macpowerlab.json" {
			if err := json.NewDecoder(tarReader).Decode(&manifest); err != nil {
				t.Fatal(err)
			}
		}
	}
	if !seen["MacPowerLab/session.json"] {
		t.Fatalf("safe file missing: %v", seen)
	}
	for name := range seen {
		lower := strings.ToLower(name)
		if strings.Contains(lower, "token") || strings.HasSuffix(lower, ".pem") ||
			strings.HasSuffix(lower, ".sqlite3-wal") || strings.Contains(lower, "launch macpowerlab") {
			t.Fatalf("sensitive file was archived: %s", name)
		}
	}
	if len(manifest.Excluded) != 5 {
		t.Fatalf("excluded=%+v", manifest.Excluded)
	}
}

func TestCreateIsReproducible(t *testing.T) {
	root := filepath.Join(t.TempDir(), "session")
	if err := os.MkdirAll(root, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "a.txt"), []byte("same"), 0o600); err != nil {
		t.Fatal(err)
	}
	first := filepath.Join(t.TempDir(), "first.tar.gz")
	second := filepath.Join(t.TempDir(), "second.tar.gz")
	createdAt := time.Date(2026, time.July, 16, 22, 0, 0, 0, time.UTC)
	if err := create(root, first, createdAt); err != nil {
		t.Fatal(err)
	}
	if err := create(root, second, createdAt); err != nil {
		t.Fatal(err)
	}
	left, _ := os.ReadFile(first)
	right, _ := os.ReadFile(second)
	if !bytes.Equal(left, right) {
		t.Fatal("archives differ for identical input")
	}
}

func TestCreateRecordsActualManifestCreationTime(t *testing.T) {
	root := filepath.Join(t.TempDir(), "session")
	if err := os.MkdirAll(root, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "a.txt"), []byte("a"), 0o600); err != nil {
		t.Fatal(err)
	}
	out := filepath.Join(t.TempDir(), "out.tar.gz")
	before := time.Now().UTC()
	if err := Create(root, out); err != nil {
		t.Fatal(err)
	}
	after := time.Now().UTC()

	file, err := os.Open(out)
	if err != nil {
		t.Fatal(err)
	}
	defer file.Close()
	gzipReader, err := gzip.NewReader(file)
	if err != nil {
		t.Fatal(err)
	}
	defer gzipReader.Close()
	tarReader := tar.NewReader(gzipReader)
	var manifest Manifest
	foundManifest := false
	for {
		header, err := tarReader.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			t.Fatal(err)
		}
		if !header.ModTime.Equal(reproducibleTime) {
			t.Fatalf("archive header %q time=%s want=%s", header.Name, header.ModTime, reproducibleTime)
		}
		if header.Name != "MANIFEST_macpowerlab.json" {
			continue
		}
		foundManifest = true
		if err := json.NewDecoder(tarReader).Decode(&manifest); err != nil {
			t.Fatal(err)
		}
	}
	if !foundManifest {
		t.Fatal("archive manifest is missing")
	}
	if manifest.CreatedAt.IsZero() {
		t.Fatal("manifest creation time is zero")
	}
	if manifest.CreatedAt.Before(before) || manifest.CreatedAt.After(after) {
		t.Fatalf("manifest created_at=%s outside [%s, %s]", manifest.CreatedAt, before, after)
	}
}

func TestArchiveCollectionBoundsAreExact(t *testing.T) {
	limits := archiveCollectionLimits{
		files:         2,
		excludedFiles: 1,
		entries:       10,
		directories:   10,
		pathBytes:     64,
		fileBytes:     4,
		totalBytes:    6,
	}

	t.Run("file count", func(t *testing.T) {
		root := t.TempDir()
		for name, contents := range map[string]string{"a": "aa", "b": "bbbb"} {
			if err := os.WriteFile(filepath.Join(root, name), []byte(contents), 0o600); err != nil {
				t.Fatal(err)
			}
		}
		files, _, err := regularFilesWithLimits(root, limits)
		if err != nil {
			t.Fatalf("exact file count and total bytes: %v", err)
		}
		if len(files) != limits.files {
			t.Fatalf("files=%d want=%d", len(files), limits.files)
		}
		if err := os.WriteFile(filepath.Join(root, "c"), nil, 0o600); err != nil {
			t.Fatal(err)
		}
		if _, _, err := regularFilesWithLimits(root, limits); err == nil ||
			!strings.Contains(err.Error(), "file count exceeds 2") {
			t.Fatalf("over-limit file count error=%v", err)
		}
	})

	t.Run("per-file bytes", func(t *testing.T) {
		root := t.TempDir()
		if err := os.WriteFile(filepath.Join(root, "large"), []byte("12345"), 0o600); err != nil {
			t.Fatal(err)
		}
		if _, _, err := regularFilesWithLimits(root, limits); err == nil ||
			!strings.Contains(err.Error(), "entry exceeds 4 bytes") {
			t.Fatalf("over-limit file bytes error=%v", err)
		}
	})

	t.Run("total bytes", func(t *testing.T) {
		root := t.TempDir()
		for name, contents := range map[string]string{"a": "aaa", "b": "bbbb"} {
			if err := os.WriteFile(filepath.Join(root, name), []byte(contents), 0o600); err != nil {
				t.Fatal(err)
			}
		}
		if _, _, err := regularFilesWithLimits(root, limits); err == nil ||
			!strings.Contains(err.Error(), "exceeds 6 total bytes") {
			t.Fatalf("over-limit total bytes error=%v", err)
		}
	})

	t.Run("excluded count", func(t *testing.T) {
		root := t.TempDir()
		if err := os.WriteFile(filepath.Join(root, "first.token"), nil, 0o600); err != nil {
			t.Fatal(err)
		}
		files, excluded, err := regularFilesWithLimits(root, limits)
		if err != nil {
			t.Fatalf("exact excluded count: %v", err)
		}
		if len(files) != 0 || len(excluded) != limits.excludedFiles {
			t.Fatalf("files=%d excluded=%d", len(files), len(excluded))
		}
		if err := os.WriteFile(filepath.Join(root, "second.token"), nil, 0o600); err != nil {
			t.Fatal(err)
		}
		if _, _, err := regularFilesWithLimits(root, limits); err == nil ||
			!strings.Contains(err.Error(), "excluded-file count exceeds 1") {
			t.Fatalf("over-limit excluded count error=%v", err)
		}
	})

	t.Run("path bytes", func(t *testing.T) {
		root := t.TempDir()
		if err := os.WriteFile(filepath.Join(root, "long"), nil, 0o600); err != nil {
			t.Fatal(err)
		}
		shortPath := limits
		shortPath.pathBytes = 3
		if _, _, err := regularFilesWithLimits(root, shortPath); err == nil ||
			!strings.Contains(err.Error(), "path exceeds 3 bytes") {
			t.Fatalf("over-limit path error=%v", err)
		}
	})

	t.Run("total entries", func(t *testing.T) {
		root := t.TempDir()
		entryLimit := limits
		entryLimit.entries = 2
		for _, name := range []string{"a", "b"} {
			if err := os.Mkdir(filepath.Join(root, name), 0o700); err != nil {
				t.Fatal(err)
			}
		}
		if _, _, err := regularFilesWithLimits(root, entryLimit); err != nil {
			t.Fatalf("exact archive entry count: %v", err)
		}
		if err := os.Mkdir(filepath.Join(root, "c"), 0o700); err != nil {
			t.Fatal(err)
		}
		if _, _, err := regularFilesWithLimits(root, entryLimit); err == nil ||
			!strings.Contains(err.Error(), "entry count exceeds 2") {
			t.Fatalf("over-limit archive entry count error=%v", err)
		}
	})

	t.Run("directories", func(t *testing.T) {
		root := t.TempDir()
		directoryLimit := limits
		directoryLimit.directories = 2
		for _, name := range []string{"a", "b"} {
			if err := os.Mkdir(filepath.Join(root, name), 0o700); err != nil {
				t.Fatal(err)
			}
		}
		if _, _, err := regularFilesWithLimits(root, directoryLimit); err != nil {
			t.Fatalf("exact archive directory count: %v", err)
		}
		if err := os.Mkdir(filepath.Join(root, "c"), 0o700); err != nil {
			t.Fatal(err)
		}
		if _, _, err := regularFilesWithLimits(root, directoryLimit); err == nil ||
			!strings.Contains(err.Error(), "directory count exceeds 2") {
			t.Fatalf("over-limit archive directory count error=%v", err)
		}
	})

	t.Run("multiple read batches", func(t *testing.T) {
		root := t.TempDir()
		batchLimits := limits
		batchLimits.entries = archiveDirectoryBatch + 1
		batchLimits.directories = archiveDirectoryBatch + 1
		for index := 0; index <= archiveDirectoryBatch; index++ {
			if err := os.Mkdir(filepath.Join(root, fmt.Sprintf("dir-%03d", index)), 0o700); err != nil {
				t.Fatal(err)
			}
		}
		files, excluded, err := regularFilesWithLimits(root, batchLimits)
		if err != nil {
			t.Fatalf("archive traversal across read batches: %v", err)
		}
		if len(files) != 0 || len(excluded) != 0 {
			t.Fatalf("empty directory fan-out produced files=%d excluded=%d", len(files), len(excluded))
		}
	})
}

func TestArchiveManifestBoundIsExact(t *testing.T) {
	manifest := Manifest{
		CreatedAt: time.Unix(1_700_000_000, 0).UTC(),
		Root:      "root",
		Files: []Entry{{
			Path:   "root/a",
			Size:   1,
			SHA256: strings.Repeat("0", sha256.Size*2),
		}},
	}
	encoded, err := json.MarshalIndent(manifest, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := marshalBoundedManifest(manifest, int64(len(encoded))); err != nil {
		t.Fatalf("exact manifest byte limit: %v", err)
	}
	if _, err := marshalBoundedManifest(manifest, int64(len(encoded)-1)); err == nil ||
		!strings.Contains(err.Error(), "manifest exceeds") {
		t.Fatalf("over-limit manifest error=%v", err)
	}
}

func TestCreateRejectsOversizedInputBeforeReplacingOutput(t *testing.T) {
	root := t.TempDir()
	large := filepath.Join(root, "large.jsonl")
	file, err := os.OpenFile(large, os.O_CREATE|os.O_WRONLY, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	if err := file.Truncate(maxArchiveFileBytes + 1); err != nil {
		_ = file.Close()
		t.Fatal(err)
	}
	if err := file.Close(); err != nil {
		t.Fatal(err)
	}
	outputDir := t.TempDir()
	out := filepath.Join(outputDir, "support.tar.gz")
	if err := os.WriteFile(out, []byte("existing"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := Create(root, out); err == nil || !strings.Contains(err.Error(), "entry exceeds") {
		t.Fatalf("oversized archive input error=%v", err)
	}
	data, err := os.ReadFile(out)
	if err != nil {
		t.Fatal(err)
	}
	if string(data) != "existing" {
		t.Fatalf("oversized input replaced existing output: %q", data)
	}
	temps, err := filepath.Glob(filepath.Join(outputDir, ".support.tar.gz-*.tmp"))
	if err != nil {
		t.Fatal(err)
	}
	if len(temps) != 0 {
		t.Fatalf("oversized input left temporary archives: %v", temps)
	}
}

func TestCreateRejectsSymlinkWithoutReplacingOutput(t *testing.T) {
	base := t.TempDir()
	root := filepath.Join(base, "session")
	if err := os.MkdirAll(root, 0o700); err != nil {
		t.Fatal(err)
	}
	outside := filepath.Join(base, "secret")
	if err := os.WriteFile(outside, []byte("secret"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(root, "link")); err != nil {
		t.Fatal(err)
	}
	out := filepath.Join(base, "out.tar.gz")
	if err := os.WriteFile(out, []byte("existing"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := Create(root, out); err == nil {
		t.Fatal("expected symlink rejection")
	}
	data, err := os.ReadFile(out)
	if err != nil {
		t.Fatal(err)
	}
	if string(data) != "existing" {
		t.Fatalf("existing output was replaced: %q", data)
	}
}

func TestCreateRejectsOutputParentAliasIntoArchiveRoot(t *testing.T) {
	base := t.TempDir()
	root := filepath.Join(base, "session")
	if err := os.Mkdir(root, 0o700); err != nil {
		t.Fatal(err)
	}
	sentinel := filepath.Join(root, "session.json")
	if err := os.WriteFile(sentinel, []byte("session-sentinel"), 0o600); err != nil {
		t.Fatal(err)
	}
	alias := filepath.Join(base, "session-alias")
	if err := os.Symlink(root, alias); err != nil {
		t.Fatal(err)
	}

	if err := Create(root, filepath.Join(alias, "session.json")); err == nil ||
		!strings.Contains(err.Error(), "resolves inside") {
		t.Fatalf("aliased output error=%v", err)
	}
	data, err := os.ReadFile(sentinel)
	if err != nil {
		t.Fatal(err)
	}
	if string(data) != "session-sentinel" {
		t.Fatalf("source sentinel was overwritten: %q", data)
	}

	nested := filepath.Join(root, "must-not-be-created")
	if err := Create(root, filepath.Join(alias, "must-not-be-created", "out.tar.gz")); err == nil {
		t.Fatal("nested aliased output was accepted")
	}
	if _, err := os.Lstat(nested); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("aliased output created a directory inside source: %v", err)
	}
}

func TestCreateRejectsCaseAliasIntoArchiveRoot(t *testing.T) {
	base := t.TempDir()
	root := filepath.Join(base, "Session")
	if err := os.Mkdir(root, 0o700); err != nil {
		t.Fatal(err)
	}
	alias := filepath.Join(base, "session")
	rootInfo, err := os.Stat(root)
	if err != nil {
		t.Fatal(err)
	}
	aliasInfo, err := os.Stat(alias)
	if err != nil || !os.SameFile(rootInfo, aliasInfo) {
		t.Skip("filesystem is case-sensitive")
	}
	sentinel := filepath.Join(root, "session.json")
	if err := os.WriteFile(sentinel, []byte("session-sentinel"), 0o600); err != nil {
		t.Fatal(err)
	}

	if err := Create(root, filepath.Join(alias, "session.json")); err == nil ||
		!strings.Contains(err.Error(), "resolves inside") {
		t.Fatalf("case-aliased output error=%v", err)
	}
	data, err := os.ReadFile(sentinel)
	if err != nil {
		t.Fatal(err)
	}
	if string(data) != "session-sentinel" {
		t.Fatalf("source sentinel was overwritten: %q", data)
	}
}

func TestCreateRejectsSymlinkOutputWithoutChangingTarget(t *testing.T) {
	root := filepath.Join(t.TempDir(), "session")
	if err := os.Mkdir(root, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "data"), []byte("archive-data"), 0o600); err != nil {
		t.Fatal(err)
	}
	target := filepath.Join(t.TempDir(), "target.tar.gz")
	if err := os.WriteFile(target, []byte("target-sentinel"), 0o600); err != nil {
		t.Fatal(err)
	}
	output := filepath.Join(t.TempDir(), "output.tar.gz")
	if err := os.Symlink(target, output); err != nil {
		t.Fatal(err)
	}
	if err := Create(root, output); err == nil || !strings.Contains(err.Error(), "existing archive output") {
		t.Fatalf("symlink output error=%v", err)
	}
	data, err := os.ReadFile(target)
	if err != nil {
		t.Fatal(err)
	}
	if string(data) != "target-sentinel" {
		t.Fatalf("symlink output target changed: %q", data)
	}
}

func TestOpenExpectedRegularRejectsPathReplacement(t *testing.T) {
	base := t.TempDir()
	path := filepath.Join(base, "entry")
	if err := os.WriteFile(path, []byte("original"), 0o600); err != nil {
		t.Fatal(err)
	}
	expected, err := os.Lstat(path)
	if err != nil {
		t.Fatal(err)
	}

	// Create the replacement while the original still exists. This guarantees
	// the two files have distinct filesystem identities. Deleting and then
	// recreating the same pathname can legally reuse the original inode on
	// Linux, which made this identity-check regression test nondeterministic.
	replacement := filepath.Join(base, "replacement")
	if err := os.WriteFile(replacement, []byte("replacement"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(replacement, path); err != nil {
		t.Fatal(err)
	}

	if file, _, err := openExpectedRegular(path, expected); err == nil {
		_ = file.Close()
		t.Fatal("expected identity mismatch")
	}
}
