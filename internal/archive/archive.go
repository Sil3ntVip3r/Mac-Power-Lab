// Package archive creates maximum-compression log bundles with deterministic member metadata.
package archive

import (
	"archive/tar"
	"compress/gzip"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"
)

var reproducibleTime = time.Unix(0, 0).UTC()

const (
	maxArchiveFiles         = 20_000
	maxArchiveExcludedFiles = 4_096
	maxArchiveEntries       = 100_000
	maxArchiveDirectories   = 20_000
	maxArchivePathBytes     = 1 << 10
	maxArchiveFileBytes     = int64(4 << 30)
	maxArchiveTotalBytes    = int64(8 << 30)
	maxArchiveManifestBytes = int64(16 << 20)
	archiveDirectoryBatch   = 256
)

type archiveCollectionLimits struct {
	files         int
	excludedFiles int
	entries       int
	directories   int
	pathBytes     int
	fileBytes     int64
	totalBytes    int64
}

type archiveSource struct {
	path       string
	memberPath string
}

func defaultArchiveCollectionLimits() archiveCollectionLimits {
	return archiveCollectionLimits{
		files:         maxArchiveFiles,
		excludedFiles: maxArchiveExcludedFiles,
		entries:       maxArchiveEntries,
		directories:   maxArchiveDirectories,
		pathBytes:     maxArchivePathBytes,
		fileBytes:     maxArchiveFileBytes,
		totalBytes:    maxArchiveTotalBytes,
	}
}

type Entry struct {
	Path   string `json:"path"`
	Size   int64  `json:"size"`
	SHA256 string `json:"sha256"`
}

type ExcludedEntry struct {
	Path   string `json:"path"`
	Reason string `json:"reason"`
}

type Manifest struct {
	CreatedAt time.Time       `json:"created_at"`
	Root      string          `json:"root"`
	Files     []Entry         `json:"files"`
	Excluded  []ExcludedEntry `json:"excluded,omitempty"`
}

// Create writes a tar.gz with BestCompression, deterministic member metadata,
// and a SHA-256 manifest that records the actual bundle creation time. Symlinks
// are rejected rather than followed so a session cannot accidentally archive
// files outside its root.
func Create(root, out string) error {
	return create(root, out, time.Now().UTC())
}

func create(root, out string, createdAt time.Time) (retErr error) {
	if strings.TrimSpace(root) == "" || strings.TrimSpace(out) == "" {
		return errors.New("archive root and output path are required")
	}
	root, err := filepath.Abs(filepath.Clean(root))
	if err != nil {
		return fmt.Errorf("resolve archive root: %w", err)
	}
	info, err := os.Lstat(root)
	if err != nil {
		return fmt.Errorf("stat archive root: %w", err)
	}
	if !info.IsDir() {
		return errors.New("archive root must be a directory")
	}
	rootDirectory, err := pinArchiveDirectory(root, "archive root")
	if err != nil {
		return err
	}
	defer rootDirectory.close()
	physicalRoot, err := filepath.EvalSymlinks(root)
	if err != nil {
		return fmt.Errorf("resolve physical archive root: %w", err)
	}
	physicalRoot, err = filepath.Abs(physicalRoot)
	if err != nil {
		return fmt.Errorf("resolve absolute physical archive root: %w", err)
	}

	out, err = filepath.Abs(filepath.Clean(out))
	if err != nil {
		return fmt.Errorf("resolve output path: %w", err)
	}
	if within(root, out) {
		return errors.New("archive output must be outside the archived root")
	}
	actualOut, outputDirectory, err := prepareArchiveOutput(rootDirectory.info, physicalRoot, out)
	if err != nil {
		return err
	}
	defer outputDirectory.close()

	paths, excluded, err := regularFiles(root)
	if err != nil {
		return err
	}
	if err := rootDirectory.verify(); err != nil {
		return err
	}
	manifest := Manifest{
		CreatedAt: createdAt.UTC(),
		Root:      filepath.Base(root),
		Files:     make([]Entry, 0, len(paths)),
		Excluded:  excluded,
	}
	if err := preflightManifest(manifest, paths); err != nil {
		return err
	}

	tmp, err := os.CreateTemp(outputDirectory.path, "."+filepath.Base(actualOut)+"-*.tmp")
	if err != nil {
		return fmt.Errorf("create archive temp file: %w", err)
	}
	tmpPath := tmp.Name()
	tmpInfo, err := tmp.Stat()
	if err != nil {
		_ = tmp.Close()
		return fmt.Errorf("stat archive temp file: %w", err)
	}
	defer func() {
		if retErr != nil {
			removeArchiveFileIfSame(tmpPath, tmpInfo)
		}
		_ = tmp.Close()
	}()
	if err := tmp.Chmod(0o600); err != nil {
		return err
	}

	gzipWriter, err := gzip.NewWriterLevel(tmp, gzip.BestCompression)
	if err != nil {
		return fmt.Errorf("create gzip writer: %w", err)
	}
	gzipWriter.Name = filepath.Base(root) + ".tar"
	gzipWriter.ModTime = reproducibleTime
	tarWriter := tar.NewWriter(gzipWriter)

	closeWriters := func() error {
		return errors.Join(tarWriter.Close(), gzipWriter.Close(), tmp.Sync(), tmp.Close())
	}

	var archivedBytes int64
	for _, path := range paths {
		entry, err := writeRegularFile(tarWriter, path, maxArchiveTotalBytes-archivedBytes)
		if err != nil {
			_ = closeWriters()
			return err
		}
		manifest.Files = append(manifest.Files, entry)
		archivedBytes += entry.Size
	}

	manifestJSON, err := marshalBoundedManifest(manifest, maxArchiveManifestBytes)
	if err != nil {
		_ = closeWriters()
		return err
	}
	manifestHeader := &tar.Header{
		Name:     "MANIFEST_macpowerlab.json",
		Mode:     0o600,
		Size:     int64(len(manifestJSON)),
		ModTime:  reproducibleTime,
		Typeflag: tar.TypeReg,
		Format:   tar.FormatPAX,
	}
	if err := tarWriter.WriteHeader(manifestHeader); err != nil {
		_ = closeWriters()
		return fmt.Errorf("write manifest header: %w", err)
	}
	if _, err := tarWriter.Write(manifestJSON); err != nil {
		_ = closeWriters()
		return fmt.Errorf("write manifest: %w", err)
	}
	if err := closeWriters(); err != nil {
		return fmt.Errorf("finalize archive: %w", err)
	}
	if err := errors.Join(rootDirectory.verify(), outputDirectory.verify()); err != nil {
		return fmt.Errorf("verify archive paths before publish: %w", err)
	}
	if err := os.Rename(tmpPath, actualOut); err != nil {
		return fmt.Errorf("publish archive: %w", err)
	}
	return nil
}

func removeArchiveFileIfSame(path string, expected os.FileInfo) {
	current, err := os.Lstat(path)
	if err != nil || expected == nil || !current.Mode().IsRegular() || !os.SameFile(expected, current) {
		return
	}
	_ = os.Remove(path)
}

type pinnedArchiveDirectory struct {
	path string
	file *os.File
	info os.FileInfo
	name string
}

func pinArchiveDirectory(path, name string) (*pinnedArchiveDirectory, error) {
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
	return &pinnedArchiveDirectory{path: path, file: directory, info: actual, name: name}, nil
}

func (directory *pinnedArchiveDirectory) verify() error {
	if directory == nil || directory.file == nil || directory.info == nil {
		return errors.New("archive directory is not pinned")
	}
	current, err := os.Lstat(directory.path)
	if err != nil {
		return fmt.Errorf("reinspect %s: %w", directory.name, err)
	}
	if current.Mode()&os.ModeSymlink != 0 || !current.IsDir() || !os.SameFile(directory.info, current) {
		return fmt.Errorf("%s changed identity", directory.name)
	}
	opened, err := directory.file.Stat()
	if err != nil {
		return fmt.Errorf("restat %s: %w", directory.name, err)
	}
	if !opened.IsDir() || !os.SameFile(directory.info, opened) {
		return fmt.Errorf("opened %s changed identity", directory.name)
	}
	return nil
}

func (directory *pinnedArchiveDirectory) close() {
	if directory != nil && directory.file != nil {
		_ = directory.file.Close()
	}
}

func prepareArchiveOutput(rootInfo os.FileInfo, physicalRoot, out string) (string, *pinnedArchiveDirectory, error) {
	logicalParent := filepath.Dir(out)
	existingAncestor, err := nearestExistingDirectory(logicalParent)
	if err != nil {
		return "", nil, err
	}
	physicalAncestor, err := filepath.EvalSymlinks(existingAncestor)
	if err != nil {
		return "", nil, fmt.Errorf("resolve archive output ancestor: %w", err)
	}
	physicalAncestor, err = filepath.Abs(physicalAncestor)
	if err != nil {
		return "", nil, err
	}
	insideRoot, err := directoryWithin(rootInfo, physicalAncestor)
	if err != nil {
		return "", nil, fmt.Errorf("verify archive output ancestor ownership: %w", err)
	}
	if within(physicalRoot, physicalAncestor) || insideRoot {
		return "", nil, errors.New("archive output directory resolves inside the archived root")
	}
	if err := os.MkdirAll(logicalParent, 0o700); err != nil {
		return "", nil, fmt.Errorf("create archive output directory: %w", err)
	}
	physicalParent, err := filepath.EvalSymlinks(logicalParent)
	if err != nil {
		return "", nil, fmt.Errorf("resolve archive output directory: %w", err)
	}
	physicalParent, err = filepath.Abs(physicalParent)
	if err != nil {
		return "", nil, err
	}
	insideRoot, err = directoryWithin(rootInfo, physicalParent)
	if err != nil {
		return "", nil, fmt.Errorf("verify archive output directory ownership: %w", err)
	}
	if within(physicalRoot, physicalParent) || insideRoot {
		return "", nil, errors.New("archive output directory resolves inside the archived root")
	}
	directory, err := pinArchiveDirectory(physicalParent, "archive output directory")
	if err != nil {
		return "", nil, err
	}
	actualOut := filepath.Join(physicalParent, filepath.Base(out))
	if within(physicalRoot, actualOut) {
		directory.close()
		return "", nil, errors.New("archive output resolves inside the archived root")
	}
	if info, statErr := os.Lstat(actualOut); statErr == nil {
		if info.Mode()&os.ModeSymlink != 0 || !info.Mode().IsRegular() {
			directory.close()
			return "", nil, errors.New("existing archive output must be a regular file, not a symlink or other file")
		}
	} else if !errors.Is(statErr, os.ErrNotExist) {
		directory.close()
		return "", nil, fmt.Errorf("inspect archive output: %w", statErr)
	}
	return actualOut, directory, nil
}

func directoryWithin(root os.FileInfo, path string) (bool, error) {
	for {
		info, err := os.Stat(path)
		if err != nil {
			return false, err
		}
		if !info.IsDir() {
			return false, fmt.Errorf("archive output ancestor is not a directory: %s", path)
		}
		if os.SameFile(root, info) {
			return true, nil
		}
		parent := filepath.Dir(path)
		if parent == path {
			return false, nil
		}
		path = parent
	}
}

func nearestExistingDirectory(path string) (string, error) {
	for {
		info, err := os.Stat(path)
		switch {
		case err == nil:
			if !info.IsDir() {
				return "", fmt.Errorf("archive output ancestor is not a directory: %s", path)
			}
			return path, nil
		case errors.Is(err, os.ErrNotExist):
			parent := filepath.Dir(path)
			if parent == path {
				return "", fmt.Errorf("archive output has no existing directory ancestor: %s", path)
			}
			path = parent
		default:
			return "", err
		}
	}
}

func regularFiles(root string) ([]archiveSource, []ExcludedEntry, error) {
	return regularFilesWithLimits(root, defaultArchiveCollectionLimits())
}

func regularFilesWithLimits(
	root string,
	limits archiveCollectionLimits,
) ([]archiveSource, []ExcludedEntry, error) {
	if limits.files < 1 || limits.excludedFiles < 1 || limits.entries < 1 || limits.directories < 1 ||
		limits.pathBytes < 1 ||
		limits.fileBytes < 1 || limits.totalBytes < 1 {
		return nil, nil, errors.New("archive collection limits must be positive")
	}
	paths := make([]archiveSource, 0, min(limits.files, 64))
	excluded := make([]ExcludedEntry, 0, 8)
	var totalBytes int64
	rootInfo, err := os.Lstat(root)
	if err != nil {
		return nil, nil, err
	}
	if rootInfo.Mode()&os.ModeSymlink != 0 || !rootInfo.IsDir() {
		return nil, nil, errors.New("archive root must be a real directory")
	}
	type directoryWork struct {
		path string
		info os.FileInfo
	}
	directories := []directoryWork{{path: root, info: rootInfo}}
	entryCount := 0
	directoryCount := 0
directoryLoop:
	for len(directories) > 0 {
		index := len(directories) - 1
		work := directories[index]
		directories = directories[:index]
		directory, openErr := openArchiveCollectionDirectory(work.path, work.info)
		if openErr != nil {
			return nil, nil, openErr
		}
		for {
			entries, readErr := directory.ReadDir(archiveDirectoryBatch)
			for _, entry := range entries {
				entryCount++
				if entryCount > limits.entries {
					_ = directory.Close()
					return nil, nil, fmt.Errorf("archive entry count exceeds %d", limits.entries)
				}
				path := filepath.Join(work.path, entry.Name())
				relative, relativeErr := filepath.Rel(root, path)
				if relativeErr != nil {
					_ = directory.Close()
					return nil, nil, relativeErr
				}
				relative = filepath.ToSlash(relative)
				if len(relative) > limits.pathBytes {
					_ = directory.Close()
					return nil, nil, fmt.Errorf("archive entry path exceeds %d bytes: %s", limits.pathBytes, relative)
				}
				if entry.Type()&os.ModeSymlink != 0 {
					_ = directory.Close()
					return nil, nil, fmt.Errorf("refusing symlink in archive root: %s", path)
				}
				info, infoErr := entry.Info()
				if infoErr != nil {
					_ = directory.Close()
					return nil, nil, infoErr
				}
				if info.Mode()&os.ModeSymlink != 0 {
					_ = directory.Close()
					return nil, nil, fmt.Errorf("refusing symlink in archive root: %s", path)
				}
				if info.IsDir() {
					directoryCount++
					if directoryCount > limits.directories {
						_ = directory.Close()
						return nil, nil, fmt.Errorf("archive directory count exceeds %d", limits.directories)
					}
					directories = append(directories, directoryWork{path: path, info: info})
					continue
				}
				if !info.Mode().IsRegular() {
					_ = directory.Close()
					return nil, nil, fmt.Errorf("refusing non-regular archive entry: %s", path)
				}
				if reason := archiveExclusionReason(relative); reason != "" {
					if len(excluded) >= limits.excludedFiles {
						_ = directory.Close()
						return nil, nil, fmt.Errorf("archive excluded-file count exceeds %d", limits.excludedFiles)
					}
					excluded = append(excluded, ExcludedEntry{
						Path:   relative,
						Reason: reason,
					})
					continue
				}
				if len(paths) >= limits.files {
					_ = directory.Close()
					return nil, nil, fmt.Errorf("archive file count exceeds %d", limits.files)
				}
				if info.Size() < 0 || info.Size() > limits.fileBytes {
					_ = directory.Close()
					return nil, nil, fmt.Errorf("archive entry exceeds %d bytes: %s", limits.fileBytes, relative)
				}
				if totalBytes > limits.totalBytes-info.Size() {
					_ = directory.Close()
					return nil, nil, fmt.Errorf("archive input exceeds %d total bytes", limits.totalBytes)
				}
				totalBytes += info.Size()
				memberPath, memberErr := filepath.Rel(filepath.Dir(root), path)
				if memberErr != nil {
					_ = directory.Close()
					return nil, nil, memberErr
				}
				memberPath = filepath.ToSlash(memberPath)
				if filepath.IsAbs(memberPath) || memberPath == ".." || strings.HasPrefix(memberPath, "../") {
					_ = directory.Close()
					return nil, nil, fmt.Errorf("archive entry escaped member root: %s", relative)
				}
				if len(memberPath) > limits.pathBytes {
					_ = directory.Close()
					return nil, nil, fmt.Errorf("archive member path exceeds %d bytes: %s", limits.pathBytes, memberPath)
				}
				paths = append(paths, archiveSource{
					path:       path,
					memberPath: memberPath,
				})
			}
			switch {
			case errors.Is(readErr, io.EOF):
				if closeErr := directory.Close(); closeErr != nil {
					return nil, nil, closeErr
				}
				continue directoryLoop
			case readErr != nil:
				_ = directory.Close()
				return nil, nil, readErr
			}
		}
	}
	sort.Slice(paths, func(i, j int) bool {
		return paths[i].path < paths[j].path
	})
	sort.Slice(excluded, func(i, j int) bool {
		return excluded[i].Path < excluded[j].Path
	})
	return paths, excluded, nil
}

func openArchiveCollectionDirectory(path string, expected os.FileInfo) (*os.File, error) {
	current, err := os.Lstat(path)
	if err != nil {
		return nil, err
	}
	if expected == nil || current.Mode()&os.ModeSymlink != 0 || !current.IsDir() || !os.SameFile(expected, current) {
		return nil, fmt.Errorf("archive directory changed identity before open: %s", path)
	}
	directory, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	opened, err := directory.Stat()
	if err != nil {
		_ = directory.Close()
		return nil, err
	}
	if !opened.IsDir() || !os.SameFile(expected, opened) {
		_ = directory.Close()
		return nil, fmt.Errorf("archive directory changed identity while opening: %s", path)
	}
	return directory, nil
}

func preflightManifest(manifest Manifest, paths []archiveSource) error {
	placeholder := strings.Repeat("0", sha256.Size*2)
	manifest.Files = make([]Entry, 0, len(paths))
	for _, path := range paths {
		manifest.Files = append(manifest.Files, Entry{
			Path:   path.memberPath,
			Size:   maxArchiveFileBytes,
			SHA256: placeholder,
		})
	}
	_, err := marshalBoundedManifest(manifest, maxArchiveManifestBytes)
	return err
}

func marshalBoundedManifest(manifest Manifest, max int64) ([]byte, error) {
	if max < 1 {
		return nil, errors.New("archive manifest size limit must be positive")
	}
	data, err := json.MarshalIndent(manifest, "", "  ")
	if err != nil {
		return nil, fmt.Errorf("marshal archive manifest: %w", err)
	}
	if int64(len(data)) > max {
		return nil, fmt.Errorf("archive manifest exceeds %d bytes", max)
	}
	return data, nil
}

func archiveExclusionReason(relative string) string {
	base := strings.ToLower(filepath.Base(relative))
	switch {
	case base == "api.token", base == "api.token.address":
		return "local API credential"
	case strings.Contains(base, "token"):
		return "potential credential"
	case base == "launch macpowerlab backend.command":
		return "local launcher may contain private paths or credentials"
	case base == ".ds_store":
		return "Finder metadata"
	case strings.HasSuffix(base, ".sqlite3-wal"), strings.HasSuffix(base, ".sqlite3-shm"):
		return "transient SQLite sidecar"
	case strings.HasSuffix(base, ".pem"), strings.HasSuffix(base, ".key"), strings.HasSuffix(base, ".p12"):
		return "private key material"
	default:
		return ""
	}
}

func writeRegularFile(writer *tar.Writer, source archiveSource, remainingBytes int64) (Entry, error) {
	expected, err := os.Lstat(source.path)
	if err != nil {
		return Entry{}, err
	}
	if !expected.Mode().IsRegular() {
		return Entry{}, fmt.Errorf("archive entry changed type during collection: %s", source.path)
	}

	file, opened, err := openExpectedRegular(source.path, expected)
	if err != nil {
		return Entry{}, err
	}
	defer file.Close()
	if opened.Size() < 0 || opened.Size() > maxArchiveFileBytes {
		return Entry{}, fmt.Errorf("archive entry exceeds %d bytes: %s", maxArchiveFileBytes, source.memberPath)
	}
	if remainingBytes < 0 || opened.Size() > remainingBytes {
		return Entry{}, fmt.Errorf("archive input exceeds %d total bytes", maxArchiveTotalBytes)
	}
	header := &tar.Header{
		Name:     source.memberPath,
		Mode:     int64(opened.Mode().Perm()),
		Size:     opened.Size(),
		ModTime:  reproducibleTime,
		Typeflag: tar.TypeReg,
		Format:   tar.FormatPAX,
	}
	if err := writer.WriteHeader(header); err != nil {
		return Entry{}, err
	}

	hash := sha256.New()
	// Capture exactly the size observed after opening. Active JSONL and log files
	// may continue growing while a support bundle is created; later bytes belong
	// to a future bundle and must not make this snapshot fail or become unbounded.
	written, copyErr := io.CopyN(io.MultiWriter(writer, hash), file, opened.Size())
	if copyErr != nil {
		return Entry{}, copyErr
	}
	if written != opened.Size() {
		return Entry{}, fmt.Errorf("archive entry changed size while reading: %s", source.path)
	}
	return Entry{
		Path:   header.Name,
		Size:   written,
		SHA256: hex.EncodeToString(hash.Sum(nil)),
	}, nil
}

func openExpectedRegular(path string, expected os.FileInfo) (*os.File, os.FileInfo, error) {
	source, err := os.Open(path)
	if err != nil {
		return nil, nil, err
	}
	opened, statErr := source.Stat()
	if statErr != nil {
		_ = source.Close()
		return nil, nil, statErr
	}
	if !opened.Mode().IsRegular() || !os.SameFile(expected, opened) {
		_ = source.Close()
		return nil, nil, fmt.Errorf("archive entry changed identity before open: %s", path)
	}
	return source, opened, nil
}

func within(root, path string) bool {
	relative, err := filepath.Rel(root, path)
	if err != nil {
		return false
	}
	return relative == "." || (relative != ".." && !strings.HasPrefix(relative, ".."+string(filepath.Separator)))
}

// DefaultName produces a timestamped archive name.
func DefaultName(prefix string) string {
	prefix = strings.TrimSpace(prefix)
	if prefix == "" {
		prefix = "macpowerlab_logs"
	}
	return fmt.Sprintf("%s_%s.tar.gz", prefix, time.Now().Format("20060102_150405"))
}
