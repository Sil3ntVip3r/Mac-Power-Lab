package releasepack

import (
	"archive/tar"
	"archive/zip"
	"bytes"
	"compress/gzip"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/Sil3ntVip3r/Mac-Power-Lab/internal/nativebin"
	"github.com/Sil3ntVip3r/Mac-Power-Lab/internal/version"
)

const (
	SourceProfile Profile = "source"
	AppProfile    Profile = "app"

	releaseManifestName   = ".macpowerlab-release-files"
	releaseManifestHeader = "macpowerlab.release_files.v1\x00"
	maxManifestBytes      = 16 << 20
	maxStagedFiles        = 100_000
	maxStagedFile         = 1 << 30
	maxStagedBytes        = 4 << 30
)

type Profile string

type File struct {
	Path string
	Mode fs.FileMode
	Size int64
}

type ArchiveResult struct {
	Name         string
	TarPath      string
	ZipPath      string
	ChecksumPath string
}

type trackedEntry struct {
	path string
	mode string
}

type fileMapping struct {
	source string
	dest   string
}

type publicationFile struct {
	temporary string
	target    string
	newInfo   os.FileInfo
	oldInfo   os.FileInfo
	backup    string
	backedUp  bool
	published bool
}

var sourceBuildOutputs = []fileMapping{
	{source: "bin/linux-amd64/macpowerlab", dest: "bin/linux-amd64/macpowerlab"},
	{source: "bin/darwin-arm64/macpowerlab", dest: "bin/darwin-arm64/macpowerlab"},
	{source: "bin/darwin-amd64/macpowerlab", dest: "bin/darwin-amd64/macpowerlab"},
}

var appBuildOutputs = []fileMapping{
	{source: "bin/macpowerlab", dest: "macpowerlab"},
	{source: "bin/native/cpu_stress", dest: "bin/native/cpu_stress"},
	{source: "bin/native/memory_stress", dest: "bin/native/memory_stress"},
	{source: "bin/native/gpu_stress", dest: "bin/native/gpu_stress"},
}

func Version() string {
	return version.Version
}

func MinimumMacOS() string {
	return version.MinimumMacOS
}

func Stage(root, destination string, profile Profile, architecture string) (_ []File, retErr error) {
	if profile != SourceProfile && profile != AppProfile {
		return nil, fmt.Errorf("unsupported release profile %q", profile)
	}
	if profile == AppProfile && architecture != "arm64" && architecture != "amd64" {
		return nil, fmt.Errorf("unsupported app architecture %q", architecture)
	}
	if profile == SourceProfile && architecture != "" {
		return nil, errors.New("source staging does not accept an app architecture")
	}
	root, gitBacked, err := releaseRoot(root)
	if err != nil {
		return nil, err
	}
	destination, err = createFreshDirectory(destination)
	if err != nil {
		return nil, err
	}
	complete := false
	defer func() {
		if !complete {
			retErr = errors.Join(retErr, os.RemoveAll(destination))
		}
	}()

	entries, err := trackedFiles(root, gitBacked)
	if err != nil {
		return nil, err
	}
	files := make([]File, 0, len(entries))
	seen := make(map[string]struct{}, len(entries))
	var total int64
	for _, entry := range entries {
		if !includeTracked(profile, entry.path) {
			continue
		}
		if entry.mode != "100644" && entry.mode != "100755" {
			return nil, fmt.Errorf("tracked release path %q has unsupported git mode %s", entry.path, entry.mode)
		}
		file, exists, err := copyFile(root, destination, entry.path, entry.path, false)
		if err != nil {
			return nil, err
		}
		if exists {
			if err := addFile(&files, seen, &total, file); err != nil {
				return nil, err
			}
		}
	}
	for _, mapping := range buildOutputs(profile) {
		file, exists, err := copyFile(root, destination, mapping.source, mapping.dest, true)
		if err != nil {
			return nil, err
		}
		if !exists {
			return nil, fmt.Errorf("required build output %q is missing", mapping.source)
		}
		if profile == AppProfile {
			stagedPath := filepath.Join(destination, filepath.FromSlash(mapping.dest))
			if err := nativebin.ValidateMachOExecutable(stagedPath, architecture, version.MinimumMacOS); err != nil {
				return nil, fmt.Errorf("app build output %q is not a compatible macOS executable: %w", mapping.source, err)
			}
		}
		if err := addFile(&files, seen, &total, file); err != nil {
			return nil, err
		}
	}
	sort.Slice(files, func(i, j int) bool { return files[i].Path < files[j].Path })
	complete = true
	return files, nil
}

func CreateArchives(root, outputDirectory string) (_ ArchiveResult, retErr error) {
	if err := validateVersion(version.Version); err != nil {
		return ArchiveResult{}, err
	}
	outputDirectory, err := ensureOutputDirectory(outputDirectory)
	if err != nil {
		return ArchiveResult{}, err
	}
	name := "MacPowerLab_v" + version.Version
	stageParent, err := os.MkdirTemp("", "macpowerlab-release-")
	if err != nil {
		return ArchiveResult{}, err
	}
	defer func() { retErr = errors.Join(retErr, os.RemoveAll(stageParent)) }()
	stageRoot := filepath.Join(stageParent, name)
	files, err := Stage(root, stageRoot, SourceProfile, "")
	if err != nil {
		return ArchiveResult{}, err
	}
	manifest, err := writeReleaseManifest(stageRoot, files)
	if err != nil {
		return ArchiveResult{}, err
	}
	var stagedBytes int64
	for _, file := range files {
		stagedBytes += file.Size
	}
	if len(files) >= maxStagedFiles || stagedBytes > maxStagedBytes-manifest.Size {
		return ArchiveResult{}, errors.New("release manifest exceeds staging limits")
	}
	files = append(files, manifest)
	sort.Slice(files, func(i, j int) bool { return files[i].Path < files[j].Path })

	tarTemp, tarTempPath, err := temporaryOutput(outputDirectory, "."+name+"-*.tar.gz.tmp")
	if err != nil {
		return ArchiveResult{}, err
	}
	defer tarTemp.Close()
	defer os.Remove(tarTempPath)
	zipTemp, zipTempPath, err := temporaryOutput(outputDirectory, "."+name+"-*.zip.tmp")
	if err != nil {
		return ArchiveResult{}, err
	}
	defer zipTemp.Close()
	defer os.Remove(zipTempPath)
	if err := writeTarGzip(tarTemp, stageRoot, name, files); err != nil {
		return ArchiveResult{}, err
	}
	if err := writeZip(zipTemp, stageRoot, name, files); err != nil {
		return ArchiveResult{}, err
	}
	if err := errors.Join(tarTemp.Chmod(0o644), tarTemp.Close(), zipTemp.Chmod(0o644), zipTemp.Close()); err != nil {
		return ArchiveResult{}, err
	}
	tarDigest, err := fileDigest(tarTempPath)
	if err != nil {
		return ArchiveResult{}, err
	}
	zipDigest, err := fileDigest(zipTempPath)
	if err != nil {
		return ArchiveResult{}, err
	}

	tarPath := filepath.Join(outputDirectory, name+".tar.gz")
	zipPath := filepath.Join(outputDirectory, name+".zip")
	checksumPath := filepath.Join(outputDirectory, "SHA256SUMS.txt")
	checksum, checksumTempPath, err := temporaryOutput(outputDirectory, ".SHA256SUMS-*.tmp")
	if err != nil {
		return ArchiveResult{}, err
	}
	defer checksum.Close()
	defer os.Remove(checksumTempPath)
	checksumData := fmt.Sprintf("%x  %s.zip\n%x  %s.tar.gz\n", zipDigest, name, tarDigest, name)
	if _, err := io.WriteString(checksum, checksumData); err != nil {
		_ = checksum.Close()
		return ArchiveResult{}, err
	}
	if err := errors.Join(checksum.Chmod(0o644), checksum.Close()); err != nil {
		return ArchiveResult{}, err
	}
	publications := []publicationFile{
		{temporary: tarTempPath, target: tarPath},
		{temporary: zipTempPath, target: zipPath},
		{temporary: checksumTempPath, target: checksumPath},
	}
	if err := publishFiles(outputDirectory, publications, os.Rename); err != nil {
		return ArchiveResult{}, err
	}
	return ArchiveResult{Name: name, TarPath: tarPath, ZipPath: zipPath, ChecksumPath: checksumPath}, nil
}

func addFile(files *[]File, seen map[string]struct{}, total *int64, file File) error {
	if _, exists := seen[file.Path]; exists {
		return fmt.Errorf("duplicate staged release path %q", file.Path)
	}
	if len(*files) >= maxStagedFiles || file.Size < 0 || file.Size > maxStagedFile || *total > maxStagedBytes-file.Size {
		return errors.New("release exceeds staging limits")
	}
	seen[file.Path] = struct{}{}
	*total += file.Size
	*files = append(*files, file)
	return nil
}

func includeTracked(profile Profile, path string) bool {
	if profile == AppProfile {
		return strings.HasPrefix(path, "native/") || strings.HasPrefix(path, "contracts/") || strings.HasPrefix(path, "legacy/")
	}
	first := strings.SplitN(path, "/", 2)[0]
	return first != "bin" && first != "dist"
}

func buildOutputs(profile Profile) []fileMapping {
	if profile == AppProfile {
		return appBuildOutputs
	}
	return sourceBuildOutputs
}

func releaseRoot(root string) (string, bool, error) {
	root, err := physicalPath(root)
	if err != nil {
		return "", false, err
	}
	info, err := os.Lstat(root)
	if err != nil || !info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
		return "", false, errors.New("release source root must be a real directory")
	}
	gitMarker, err := os.Lstat(filepath.Join(root, ".git"))
	if errors.Is(err, os.ErrNotExist) {
		return root, false, nil
	}
	if err != nil || gitMarker.Mode()&os.ModeSymlink != 0 || (!gitMarker.IsDir() && !gitMarker.Mode().IsRegular()) {
		return "", false, errors.New("release source has an unsafe git marker")
	}
	output, err := boundedGit(root, "rev-parse", "--show-toplevel")
	if err != nil {
		return "", false, err
	}
	gitRoot, err := physicalPath(strings.TrimSpace(string(output)))
	if err != nil {
		return "", false, err
	}
	gitInfo, err := os.Stat(gitRoot)
	if err != nil || !os.SameFile(info, gitInfo) {
		return "", false, errors.New("release source must be the git worktree root")
	}
	return root, true, nil
}

func trackedFiles(root string, gitBacked bool) ([]trackedEntry, error) {
	if !gitBacked {
		return manifestFiles(root)
	}
	data, err := boundedGit(root, "ls-files", "--stage", "-z")
	if err != nil {
		return nil, err
	}
	records := bytes.Split(data, []byte{0})
	if len(records) == 0 || len(records[len(records)-1]) != 0 {
		return nil, errors.New("git returned an unterminated file list")
	}
	records = records[:len(records)-1]
	if len(records) > maxStagedFiles {
		return nil, errors.New("git file list exceeds release limits")
	}
	entries := make([]trackedEntry, 0, len(records))
	seen := make(map[string]struct{}, len(records))
	for _, record := range records {
		header, pathData, ok := bytes.Cut(record, []byte{'\t'})
		fields := bytes.Fields(header)
		if !ok || len(fields) != 3 || string(fields[2]) != "0" {
			return nil, errors.New("git returned an unsupported index entry")
		}
		path := string(pathData)
		if err := validateRelativePath(path); err != nil {
			return nil, err
		}
		if _, duplicate := seen[path]; duplicate {
			return nil, fmt.Errorf("duplicate tracked path %q", path)
		}
		seen[path] = struct{}{}
		entries = append(entries, trackedEntry{path: path, mode: string(fields[0])})
	}
	return entries, nil
}

func manifestFiles(root string) ([]trackedEntry, error) {
	file, info, exists, err := openRegularFile(root, releaseManifestName)
	if err != nil || !exists {
		return nil, errors.Join(err, errors.New("release source has no tracked-file manifest"))
	}
	if info.Size() > maxManifestBytes {
		_ = file.Close()
		return nil, errors.New("release file manifest exceeds limit")
	}
	data, readErr := io.ReadAll(io.LimitReader(file, maxManifestBytes+1))
	closeErr := file.Close()
	if err := errors.Join(readErr, closeErr); err != nil {
		return nil, err
	}
	if len(data) > maxManifestBytes || !bytes.HasPrefix(data, []byte(releaseManifestHeader)) {
		return nil, errors.New("release file manifest is invalid")
	}
	records := bytes.Split(data[len(releaseManifestHeader):], []byte{0})
	if len(records) == 0 || len(records[len(records)-1]) != 0 {
		return nil, errors.New("release file manifest is unterminated")
	}
	records = records[:len(records)-1]
	if len(records) > maxStagedFiles {
		return nil, errors.New("release file manifest exceeds entry limit")
	}
	entries := make([]trackedEntry, 0, len(records))
	seen := make(map[string]struct{}, len(records))
	for _, record := range records {
		mode, pathData, ok := bytes.Cut(record, []byte{'\t'})
		path := string(pathData)
		if !ok || (string(mode) != "100644" && string(mode) != "100755") || path == releaseManifestName {
			return nil, errors.New("release file manifest has an invalid entry")
		}
		if err := validateRelativePath(path); err != nil {
			return nil, err
		}
		if _, duplicate := seen[path]; duplicate {
			return nil, fmt.Errorf("duplicate release manifest path %q", path)
		}
		seen[path] = struct{}{}
		entries = append(entries, trackedEntry{path: path, mode: string(mode)})
	}
	return entries, nil
}

func writeReleaseManifest(root string, files []File) (File, error) {
	buffer := &limitedBuffer{limit: maxManifestBytes}
	if _, err := buffer.Write([]byte(releaseManifestHeader)); err != nil {
		return File{}, err
	}
	for _, file := range files {
		// Build outputs are supplied by the fixed profile mappings, not by the
		// tracked-source manifest used in an extracted custom archive.
		if !includeTracked(SourceProfile, file.Path) {
			continue
		}
		mode := "100644"
		if file.Mode.Perm()&0o111 != 0 {
			mode = "100755"
		}
		if _, err := fmt.Fprintf(buffer, "%s\t%s%c", mode, file.Path, byte(0)); err != nil {
			return File{}, err
		}
	}
	path := filepath.Join(root, releaseManifestName)
	output, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o644)
	if err != nil {
		return File{}, err
	}
	written, writeErr := output.Write(buffer.Bytes())
	closeErr := output.Close()
	if err := errors.Join(writeErr, closeErr); err != nil {
		return File{}, err
	}
	if written != buffer.Len() {
		return File{}, io.ErrShortWrite
	}
	return File{Path: releaseManifestName, Mode: 0o644, Size: int64(written)}, nil
}

func copyFile(root, destination, sourceRelative, destinationRelative string, executable bool) (File, bool, error) {
	if err := validateRelativePath(sourceRelative); err != nil {
		return File{}, false, err
	}
	if err := validateRelativePath(destinationRelative); err != nil {
		return File{}, false, err
	}
	source, info, exists, err := openRegularFile(root, sourceRelative)
	if err != nil || !exists {
		return File{}, exists, err
	}
	defer source.Close()
	if executable && info.Mode().Perm()&0o111 == 0 {
		return File{}, false, fmt.Errorf("required build output %q is not executable", sourceRelative)
	}
	if info.Size() > maxStagedFile {
		return File{}, false, fmt.Errorf("release file %q exceeds size limit", sourceRelative)
	}
	targetPath := filepath.Join(destination, filepath.FromSlash(destinationRelative))
	if err := os.MkdirAll(filepath.Dir(targetPath), 0o755); err != nil {
		return File{}, false, err
	}
	target, err := os.OpenFile(targetPath, os.O_WRONLY|os.O_CREATE|os.O_EXCL, info.Mode().Perm())
	if err != nil {
		return File{}, false, err
	}
	written, copyErr := io.Copy(target, io.LimitReader(source, info.Size()+1))
	closeErr := target.Close()
	if err := errors.Join(copyErr, closeErr); err != nil {
		return File{}, false, err
	}
	if written != info.Size() {
		return File{}, false, fmt.Errorf("release source %q changed while copied", sourceRelative)
	}
	current, err := os.Lstat(filepath.Join(root, filepath.FromSlash(sourceRelative)))
	if err != nil || !current.Mode().IsRegular() || !os.SameFile(info, current) {
		return File{}, false, fmt.Errorf("release source %q changed identity", sourceRelative)
	}
	return File{Path: filepath.ToSlash(destinationRelative), Mode: info.Mode().Perm(), Size: written}, true, nil
}

func openRegularFile(root, relative string) (*os.File, os.FileInfo, bool, error) {
	path := root
	parts := strings.Split(filepath.FromSlash(relative), string(filepath.Separator))
	var info os.FileInfo
	for index, part := range parts {
		path = filepath.Join(path, part)
		current, err := os.Lstat(path)
		if errors.Is(err, os.ErrNotExist) {
			return nil, nil, false, nil
		}
		if err != nil {
			return nil, nil, false, err
		}
		if current.Mode()&os.ModeSymlink != 0 || (index < len(parts)-1 && !current.IsDir()) {
			return nil, nil, false, fmt.Errorf("release source path %q is unsafe", relative)
		}
		info = current
	}
	if info == nil || !info.Mode().IsRegular() {
		return nil, nil, false, fmt.Errorf("release source %q is not a regular file", relative)
	}
	file, err := os.Open(path)
	if err != nil {
		return nil, nil, false, err
	}
	opened, err := file.Stat()
	if err != nil || !opened.Mode().IsRegular() || !os.SameFile(info, opened) {
		_ = file.Close()
		return nil, nil, false, fmt.Errorf("release source %q changed identity", relative)
	}
	return file, opened, true, nil
}

func validateRelativePath(path string) error {
	converted := filepath.FromSlash(path)
	if path == "" || !filepath.IsLocal(converted) || filepath.ToSlash(filepath.Clean(converted)) != path {
		return fmt.Errorf("unsafe release path %q", path)
	}
	return nil
}

func physicalPath(path string) (string, error) {
	absolute, err := filepath.Abs(path)
	if err != nil {
		return "", err
	}
	return filepath.EvalSymlinks(filepath.Clean(absolute))
}

func createFreshDirectory(path string) (string, error) {
	absolute, err := filepath.Abs(path)
	if err != nil {
		return "", err
	}
	parent, err := physicalPath(filepath.Dir(absolute))
	if err != nil {
		return "", err
	}
	destination := filepath.Join(parent, filepath.Base(absolute))
	if _, err := os.Lstat(destination); !errors.Is(err, os.ErrNotExist) {
		if err == nil {
			return "", fmt.Errorf("release destination %q already exists", destination)
		}
		return "", err
	}
	if err := os.Mkdir(destination, 0o755); err != nil {
		return "", err
	}
	return destination, nil
}

func ensureOutputDirectory(path string) (string, error) {
	absolute, err := filepath.Abs(path)
	if err != nil {
		return "", err
	}
	info, err := os.Lstat(absolute)
	if errors.Is(err, os.ErrNotExist) {
		parent, parentErr := physicalPath(filepath.Dir(absolute))
		if parentErr != nil {
			return "", parentErr
		}
		absolute = filepath.Join(parent, filepath.Base(absolute))
		if err := os.Mkdir(absolute, 0o755); err != nil {
			return "", err
		}
	} else if err != nil {
		return "", err
	} else if info.Mode()&os.ModeSymlink != 0 || !info.IsDir() {
		return "", errors.New("release output must be a real directory")
	}
	resolved, err := physicalPath(absolute)
	if err != nil {
		return "", err
	}
	info, err = os.Lstat(resolved)
	if err != nil || !info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
		return "", errors.New("release output must be a real directory")
	}
	return resolved, nil
}

func temporaryOutput(directory, pattern string) (*os.File, string, error) {
	file, err := os.CreateTemp(directory, pattern)
	if err != nil {
		return nil, "", err
	}
	return file, file.Name(), nil
}

func writeTarGzip(output *os.File, stageRoot, name string, files []File) error {
	gzipWriter := gzip.NewWriter(output)
	gzipWriter.Header.ModTime = time.Unix(0, 0)
	tarWriter := tar.NewWriter(gzipWriter)
	for _, file := range files {
		if err := tarWriter.WriteHeader(&tar.Header{Name: name + "/" + file.Path, Mode: int64(file.Mode.Perm()), Size: file.Size, ModTime: time.Unix(0, 0)}); err != nil {
			return err
		}
		if err := copyStaged(tarWriter, stageRoot, file); err != nil {
			return err
		}
	}
	return errors.Join(tarWriter.Close(), gzipWriter.Close())
}

func writeZip(output *os.File, stageRoot, name string, files []File) error {
	writer := zip.NewWriter(output)
	for _, file := range files {
		header := &zip.FileHeader{Name: name + "/" + file.Path, Method: zip.Deflate}
		header.SetMode(file.Mode.Perm())
		header.SetModTime(time.Date(1980, 1, 1, 0, 0, 0, 0, time.UTC))
		entry, err := writer.CreateHeader(header)
		if err != nil {
			return err
		}
		if err := copyStaged(entry, stageRoot, file); err != nil {
			return err
		}
	}
	return writer.Close()
}

func copyStaged(destination io.Writer, root string, staged File) error {
	file, info, exists, err := openRegularFile(root, staged.Path)
	if err != nil || !exists {
		return errors.Join(err, fmt.Errorf("staged release file %q is unavailable", staged.Path))
	}
	defer file.Close()
	if info.Size() != staged.Size {
		return fmt.Errorf("staged release file %q changed size", staged.Path)
	}
	written, err := io.Copy(destination, io.LimitReader(file, staged.Size+1))
	if err != nil || written != staged.Size {
		return errors.Join(err, fmt.Errorf("staged release file %q changed while archived", staged.Path))
	}
	return nil
}

func fileDigest(path string) ([]byte, error) {
	file, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	hash := sha256.New()
	_, copyErr := io.Copy(hash, file)
	closeErr := file.Close()
	return hash.Sum(nil), errors.Join(copyErr, closeErr)
}

func validateReplaceTarget(path string) error {
	info, err := os.Lstat(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	if !info.Mode().IsRegular() || info.Mode()&os.ModeSymlink != 0 {
		return fmt.Errorf("refusing to replace unsafe release output %q", path)
	}
	return nil
}

func publishFiles(directory string, files []publicationFile, rename func(string, string) error) (retErr error) {
	releaseLock, err := acquireOutputLock(directory)
	if err != nil {
		return err
	}
	defer func() { retErr = errors.Join(retErr, releaseLock()) }()
	for index := range files {
		if err := validateReplaceTarget(files[index].target); err != nil {
			return err
		}
		files[index].newInfo, err = os.Lstat(files[index].temporary)
		if err != nil || !files[index].newInfo.Mode().IsRegular() {
			return errors.Join(err, fmt.Errorf("temporary release output %q is unsafe", files[index].temporary))
		}
	}

	backupDirectory, err := os.MkdirTemp(directory, ".releasepack-backup-")
	if err != nil {
		return err
	}
	rollback := func(cause error) error {
		var rollbackErr error
		// Withdraw a published checksum before removing either archive.
		for index := len(files) - 1; index >= 0; index-- {
			file := &files[index]
			if !file.published {
				continue
			}
			current, statErr := os.Lstat(file.target)
			if statErr != nil || !current.Mode().IsRegular() || !os.SameFile(current, file.newInfo) {
				rollbackErr = errors.Join(rollbackErr, statErr, fmt.Errorf("cannot safely remove published output %q", file.target))
				continue
			}
			rollbackErr = errors.Join(rollbackErr, os.Remove(file.target))
		}
		// Restore the checksum last so it remains the commit marker.
		for index := range files {
			file := &files[index]
			if !file.backedUp {
				continue
			}
			if _, statErr := os.Lstat(file.target); !errors.Is(statErr, os.ErrNotExist) {
				rollbackErr = errors.Join(rollbackErr, statErr, fmt.Errorf("cannot safely restore release output %q", file.target))
				continue
			}
			rollbackErr = errors.Join(rollbackErr, rename(file.backup, file.target))
		}
		if rollbackErr == nil {
			rollbackErr = os.Remove(backupDirectory)
		} else {
			rollbackErr = errors.Join(rollbackErr, fmt.Errorf("release backups retained in %q", backupDirectory))
		}
		return errors.Join(cause, rollbackErr)
	}

	// Withdraw the checksum commit marker before changing either archive.
	backupOrder := make([]int, 0, len(files))
	if len(files) > 0 {
		backupOrder = append(backupOrder, len(files)-1)
	}
	for index := 0; index+1 < len(files); index++ {
		backupOrder = append(backupOrder, index)
	}
	for _, index := range backupOrder {
		file := &files[index]
		info, statErr := os.Lstat(file.target)
		if errors.Is(statErr, os.ErrNotExist) {
			continue
		}
		if statErr != nil || !info.Mode().IsRegular() {
			return rollback(errors.Join(statErr, fmt.Errorf("release output %q changed before publication", file.target)))
		}
		file.oldInfo = info
		file.backup = filepath.Join(backupDirectory, filepath.Base(file.target))
		if err := rename(file.target, file.backup); err != nil {
			return rollback(err)
		}
		file.backedUp = true
		moved, err := os.Lstat(file.backup)
		if err != nil || !moved.Mode().IsRegular() || !os.SameFile(moved, file.oldInfo) {
			return rollback(errors.Join(err, fmt.Errorf("release output %q changed while backed up", file.target)))
		}
	}
	for index := range files {
		file := &files[index]
		if err := rename(file.temporary, file.target); err != nil {
			return rollback(err)
		}
		file.published = true
		current, err := os.Lstat(file.target)
		if err != nil || !current.Mode().IsRegular() || !os.SameFile(current, file.newInfo) {
			return rollback(errors.Join(err, fmt.Errorf("release output %q changed during publication", file.target)))
		}
	}
	for index := range files {
		file := &files[index]
		if !file.backedUp {
			continue
		}
		current, err := os.Lstat(file.backup)
		if err != nil || !current.Mode().IsRegular() || !os.SameFile(current, file.oldInfo) {
			return errors.Join(err, fmt.Errorf("release backup %q changed identity", file.backup))
		}
		if err := os.Remove(file.backup); err != nil {
			return err
		}
	}
	if err := os.Remove(backupDirectory); err != nil {
		return err
	}
	return nil
}

func acquireOutputLock(directory string) (func() error, error) {
	path := filepath.Join(directory, ".releasepack.lock")
	file, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return nil, fmt.Errorf("acquire release output lock: %w", err)
	}
	info, err := file.Stat()
	if err != nil {
		_ = file.Close()
		_ = os.Remove(path)
		return nil, err
	}
	return func() error {
		closeErr := file.Close()
		current, statErr := os.Lstat(path)
		if statErr != nil || !current.Mode().IsRegular() || !os.SameFile(current, info) {
			return errors.Join(closeErr, statErr, errors.New("release output lock changed identity"))
		}
		return errors.Join(closeErr, os.Remove(path))
	}, nil
}

func validateVersion(value string) error {
	parts := strings.Split(value, ".")
	if len(parts) != 3 {
		return fmt.Errorf("unsupported release version %q", value)
	}
	for _, part := range parts {
		if part == "" {
			return fmt.Errorf("unsupported release version %q", value)
		}
		for _, character := range part {
			if character < '0' || character > '9' {
				return fmt.Errorf("unsupported release version %q", value)
			}
		}
	}
	return nil
}

type limitedBuffer struct {
	bytes.Buffer
	limit int
}

func (b *limitedBuffer) Write(data []byte) (int, error) {
	if len(data) > b.limit-b.Len() {
		return 0, errors.New("git output exceeds release limit")
	}
	return b.Buffer.Write(data)
}

func boundedGit(root string, arguments ...string) ([]byte, error) {
	arguments = append([]string{"-C", root}, arguments...)
	command := exec.Command("git", arguments...)
	stdout := &limitedBuffer{limit: maxManifestBytes}
	stderr := &limitedBuffer{limit: 64 << 10}
	command.Stdout = stdout
	command.Stderr = stderr
	if err := command.Run(); err != nil {
		message := strings.TrimSpace(stderr.String())
		if message != "" {
			return nil, fmt.Errorf("git failed: %s: %w", message, err)
		}
		return nil, fmt.Errorf("git failed: %w", err)
	}
	return stdout.Bytes(), nil
}
