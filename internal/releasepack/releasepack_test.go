package releasepack

import (
	"archive/tar"
	"archive/zip"
	"bytes"
	"compress/gzip"
	"crypto/sha256"
	"debug/macho"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"runtime"
	"sort"
	"strings"
	"testing"

	"github.com/Sil3ntVip3r/Mac-Power-Lab/internal/version"
)

const testAppArchitecture = "arm64"

func TestStageUsesOnlyTrackedFilesAndExpectedBuildOutputs(t *testing.T) {
	root := newReleaseFixture(t)

	sourceDestination := filepath.Join(t.TempDir(), "source")
	sourceFiles, err := Stage(root, sourceDestination, SourceProfile, "")
	if err != nil {
		t.Fatal(err)
	}
	wantSource := []string{
		".gitignore",
		"README.md",
		"bin/darwin-amd64/macpowerlab",
		"bin/darwin-arm64/macpowerlab",
		"bin/linux-amd64/macpowerlab",
		"contracts/v1/schema.json",
		"legacy/tool.py",
		"native/cpu_stress.c",
	}
	assertPaths(t, sourceDestination, sourceFiles, wantSource)
	assertFileContents(t, filepath.Join(sourceDestination, "README.md"), "working-tree contents\n")

	appDestination := filepath.Join(t.TempDir(), "app")
	appFiles, err := Stage(root, appDestination, AppProfile, testAppArchitecture)
	if err != nil {
		t.Fatal(err)
	}
	wantApp := []string{
		"bin/native/cpu_stress",
		"bin/native/gpu_stress",
		"bin/native/memory_stress",
		"contracts/v1/schema.json",
		"legacy/tool.py",
		"macpowerlab",
		"native/cpu_stress.c",
	}
	assertPaths(t, appDestination, appFiles, wantApp)

	for _, destination := range []string{sourceDestination, appDestination} {
		for _, forbidden := range []string{
			".git/private-local",
			"api.token",
			"bin/macpowerlab",
			"bin/native/unexpected",
			"contracts/private.json",
			"deleted.txt",
			"legacy/__pycache__/tool.cpython.pyc",
			"legacy/api.token",
			"legacy/logs/private.csv",
			"legacy/untracked.py",
			"native/untracked.c",
		} {
			if _, err := os.Lstat(filepath.Join(destination, filepath.FromSlash(forbidden))); !os.IsNotExist(err) {
				t.Fatalf("forbidden path %q was staged in %s", forbidden, destination)
			}
		}
	}
}

func TestStageRejectsUnknownProfileAndSymlinkedInputs(t *testing.T) {
	t.Run("unknown profile", func(t *testing.T) {
		destination := filepath.Join(t.TempDir(), "destination")
		if _, err := Stage(t.TempDir(), destination, Profile("unexpected"), ""); err == nil {
			t.Fatal("Stage succeeded with an unsupported profile")
		}
		if _, err := os.Lstat(destination); !os.IsNotExist(err) {
			t.Fatalf("unsupported profile created destination: %v", err)
		}
	})

	if runtime.GOOS == "windows" {
		t.Skip("symlink semantics differ on Windows")
	}
	t.Run("tracked regular file replaced by symlink", func(t *testing.T) {
		root := newReleaseFixture(t)
		external := filepath.Join(t.TempDir(), "private.txt")
		writeFixtureFile(t, external, "private\n", 0o600)
		path := filepath.Join(root, "legacy", "tool.py")
		if err := os.Remove(path); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(external, path); err != nil {
			t.Fatal(err)
		}
		destination := filepath.Join(t.TempDir(), "destination")
		if _, err := Stage(root, destination, AppProfile, testAppArchitecture); err == nil {
			t.Fatal("Stage followed a symlink that replaced a tracked regular file")
		}
		if _, err := os.Lstat(destination); !os.IsNotExist(err) {
			t.Fatalf("failed staging destination was published: %v", err)
		}
	})

	t.Run("tracked symlink", func(t *testing.T) {
		root := newReleaseFixture(t)
		external := filepath.Join(t.TempDir(), "private.txt")
		writeFixtureFile(t, external, "private\n", 0o600)
		path := filepath.Join(root, "legacy", "tracked-link")
		if err := os.Symlink(external, path); err != nil {
			t.Fatal(err)
		}
		runGit(t, root, "add", "legacy/tracked-link")
		destination := filepath.Join(t.TempDir(), "destination")
		if _, err := Stage(root, destination, AppProfile, testAppArchitecture); err == nil {
			t.Fatal("Stage accepted a tracked symlink")
		}
		if _, err := os.Lstat(destination); !os.IsNotExist(err) {
			t.Fatalf("failed staging destination was published: %v", err)
		}
	})
}

func TestStageRejectsIncompatibleAppExecutable(t *testing.T) {
	root := newReleaseFixture(t)
	writeFixtureFile(t, filepath.Join(root, "bin", "native", "cpu_stress"), "not a Mach-O executable\n", 0o755)
	destination := filepath.Join(t.TempDir(), "destination")
	if _, err := Stage(root, destination, AppProfile, testAppArchitecture); err == nil {
		t.Fatal("Stage accepted an incompatible native app workload")
	}
	if _, err := os.Lstat(destination); !os.IsNotExist(err) {
		t.Fatalf("failed app staging destination was published: %v", err)
	}
}

func TestStageUsesExplicitAppArchitecture(t *testing.T) {
	root := newReleaseFixture(t)
	if _, err := Stage(root, filepath.Join(t.TempDir(), "arm64"), AppProfile, "arm64"); err != nil {
		t.Fatalf("stage explicit arm64 app: %v", err)
	}
	destination := filepath.Join(t.TempDir(), "amd64")
	if _, err := Stage(root, destination, AppProfile, "amd64"); err == nil {
		t.Fatal("Stage ignored the explicit app architecture")
	}
	if _, err := os.Lstat(destination); !os.IsNotExist(err) {
		t.Fatalf("failed staging destination was published: %v", err)
	}
	if _, err := Stage(root, filepath.Join(t.TempDir(), "unsupported"), AppProfile, "x86_64"); err == nil {
		t.Fatal("Stage accepted an unnormalized app architecture")
	}
}

func TestStageRejectsTooNewAppDeploymentTarget(t *testing.T) {
	root := newReleaseFixture(t)
	writeFixtureBytes(
		t,
		filepath.Join(root, "bin", "native", "cpu_stress"),
		fixtureMachOFor(t, testAppArchitecture, 27<<16),
		0o755,
	)
	destination := filepath.Join(t.TempDir(), "destination")
	if _, err := Stage(root, destination, AppProfile, testAppArchitecture); err == nil {
		t.Fatal("Stage accepted an app workload requiring a newer macOS release")
	}
	if _, err := os.Lstat(destination); !os.IsNotExist(err) {
		t.Fatalf("failed app staging destination was published: %v", err)
	}
}

func TestStagePinsSymlinkedDestinationAncestors(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("symlink semantics differ on Windows")
	}
	root := newReleaseFixture(t)
	physicalParent := t.TempDir()
	aliasRoot := t.TempDir()
	alias := filepath.Join(aliasRoot, "alias")
	if err := os.Symlink(physicalParent, alias); err != nil {
		t.Fatal(err)
	}
	requested := filepath.Join(alias, "staged")
	if _, err := Stage(root, requested, AppProfile, testAppArchitecture); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(physicalParent, "staged", "macpowerlab")); err != nil {
		t.Fatalf("staging did not use the resolved physical parent: %v", err)
	}
}

func TestStageDoesNotUseManifestWhenGitMetadataExists(t *testing.T) {
	root := filepath.Join(t.TempDir(), "invalid-git-worktree")
	if err := os.Mkdir(root, 0o755); err != nil {
		t.Fatal(err)
	}
	writeFixtureFile(t, filepath.Join(root, releaseManifestName), releaseManifestHeader, 0o644)
	writeFixtureFile(t, filepath.Join(root, ".git"), "not a gitdir file\n", 0o644)
	for _, path := range []string{
		"bin/macpowerlab",
		"bin/native/cpu_stress",
		"bin/native/memory_stress",
		"bin/native/gpu_stress",
	} {
		writeFixtureFile(t, filepath.Join(root, filepath.FromSlash(path)), path+"\n", 0o755)
	}
	destination := filepath.Join(t.TempDir(), "destination")
	if _, err := Stage(root, destination, AppProfile, testAppArchitecture); err == nil {
		t.Fatal("Stage used the archive manifest after finding invalid Git metadata")
	}
	if _, err := os.Lstat(destination); !os.IsNotExist(err) {
		t.Fatalf("failed staging destination was published: %v", err)
	}
}

func TestCreateArchivesUsesVersionedAllowlistedTree(t *testing.T) {
	root := newReleaseFixture(t)
	output := filepath.Join(t.TempDir(), "release")
	result, err := CreateArchives(root, output)
	if err != nil {
		t.Fatal(err)
	}
	if Version() != version.Version {
		t.Fatalf("release version %q does not match authoritative version %q", Version(), version.Version)
	}
	if MinimumMacOS() != version.MinimumMacOS {
		t.Fatalf("minimum macOS %q does not match authoritative minimum %q", MinimumMacOS(), version.MinimumMacOS)
	}
	wantName := "MacPowerLab_v" + version.Version
	if result.Name != wantName || filepath.Base(result.TarPath) != wantName+".tar.gz" || filepath.Base(result.ZipPath) != wantName+".zip" {
		t.Fatalf("archive names = %#v; want prefix %q", result, wantName)
	}

	wantRelative := []string{
		".gitignore",
		releaseManifestName,
		"README.md",
		"bin/darwin-amd64/macpowerlab",
		"bin/darwin-arm64/macpowerlab",
		"bin/linux-amd64/macpowerlab",
		"contracts/v1/schema.json",
		"legacy/tool.py",
		"native/cpu_stress.c",
	}
	wantArchive := make([]string, len(wantRelative))
	for index, path := range wantRelative {
		wantArchive[index] = wantName + "/" + path
	}

	zipFiles := readZip(t, result.ZipPath)
	tarFiles := readTarGzip(t, result.TarPath)
	assertArchivePaths(t, "zip", zipFiles, wantArchive)
	assertArchivePaths(t, "tar.gz", tarFiles, wantArchive)
	if got := string(zipFiles[wantName+"/README.md"]); got != "working-tree contents\n" {
		t.Fatalf("zip README contents = %q", got)
	}
	if got := string(tarFiles[wantName+"/README.md"]); got != "working-tree contents\n" {
		t.Fatalf("tar README contents = %q", got)
	}
	for path := range zipFiles {
		for _, forbidden := range []string{".git/", "__pycache__", "api.token", "legacy/logs/", "private.json", "untracked"} {
			if strings.Contains(path, forbidden) {
				t.Fatalf("zip contains forbidden path %q", path)
			}
		}
	}

	checksumData, err := os.ReadFile(result.ChecksumPath)
	if err != nil {
		t.Fatal(err)
	}
	zipDigest := sha256.Sum256(mustReadFile(t, result.ZipPath))
	tarDigest := sha256.Sum256(mustReadFile(t, result.TarPath))
	wantChecksums := fmt.Sprintf("%x  %s.zip\n%x  %s.tar.gz\n", zipDigest, wantName, tarDigest, wantName)
	if string(checksumData) != wantChecksums {
		t.Fatalf("checksums = %q; want %q", checksumData, wantChecksums)
	}
	if _, err := CreateArchives(root, output); err != nil {
		t.Fatalf("repeat archive publication failed: %v", err)
	}

	extracted := filepath.Join(t.TempDir(), wantName)
	if err := os.Mkdir(extracted, 0o755); err != nil {
		t.Fatal(err)
	}
	for archivePath, data := range zipFiles {
		relative := strings.TrimPrefix(archivePath, wantName+"/")
		if relative == archivePath {
			t.Fatalf("archive path %q has the wrong prefix", archivePath)
		}
		mode := fs.FileMode(0o644)
		if strings.HasPrefix(relative, "bin/") {
			mode = 0o755
		}
		writeFixtureFile(t, filepath.Join(extracted, filepath.FromSlash(relative)), string(data), mode)
	}
	writeFixtureFile(t, filepath.Join(extracted, "legacy", "logs", "private.csv"), "private log\n", 0o600)
	writeFixtureFile(t, filepath.Join(extracted, "legacy", "__pycache__", "private.pyc"), "private cache\n", 0o600)
	writeFixtureFile(t, filepath.Join(extracted, "legacy", "api.token"), "private token\n", 0o600)

	repacked, err := CreateArchives(extracted, filepath.Join(t.TempDir(), "repacked"))
	if err != nil {
		t.Fatalf("repack extracted custom archive: %v", err)
	}
	assertArchivePaths(t, "repacked zip", readZip(t, repacked.ZipPath), wantArchive)

	for _, path := range []string{
		"bin/macpowerlab",
		"bin/native/cpu_stress",
		"bin/native/memory_stress",
		"bin/native/gpu_stress",
	} {
		writeFixtureBytes(t, filepath.Join(extracted, filepath.FromSlash(path)), fixtureMachO(t), 0o755)
	}
	appDestination := filepath.Join(t.TempDir(), "app-from-extracted-archive")
	appFiles, err := Stage(extracted, appDestination, AppProfile, testAppArchitecture)
	if err != nil {
		t.Fatalf("stage app from extracted custom archive: %v", err)
	}
	assertPaths(t, appDestination, appFiles, []string{
		"bin/native/cpu_stress",
		"bin/native/gpu_stress",
		"bin/native/memory_stress",
		"contracts/v1/schema.json",
		"legacy/tool.py",
		"macpowerlab",
		"native/cpu_stress.c",
	})
}

func TestCreateArchivesRejectsSymlinkOutputDirectory(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("symlink semantics differ on Windows")
	}
	root := newReleaseFixture(t)
	external := t.TempDir()
	sentinel := filepath.Join(external, "SHA256SUMS.txt")
	writeFixtureFile(t, sentinel, "do not replace\n", 0o600)
	alias := filepath.Join(t.TempDir(), "release")
	if err := os.Symlink(external, alias); err != nil {
		t.Fatal(err)
	}
	if _, err := CreateArchives(root, alias); err == nil {
		t.Fatal("CreateArchives accepted a symlink as its output directory")
	}
	assertFileContents(t, sentinel, "do not replace\n")
	if got := walkFiles(t, external); !reflect.DeepEqual(got, []string{"SHA256SUMS.txt"}) {
		t.Fatalf("external directory changed through output symlink: %q", got)
	}
}

func TestPublishFilesIsLockedAndRollsBackFailure(t *testing.T) {
	directory := t.TempDir()
	files := make([]publicationFile, 3)
	for index, name := range []string{"release.tar.gz", "release.zip", "SHA256SUMS.txt"} {
		files[index] = publicationFile{
			temporary: filepath.Join(directory, "new-"+name),
			target:    filepath.Join(directory, name),
		}
		writeFixtureFile(t, files[index].temporary, "new "+name+"\n", 0o600)
		writeFixtureFile(t, files[index].target, "old "+name+"\n", 0o600)
	}

	releaseLock, err := acquireOutputLock(directory)
	if err != nil {
		t.Fatal(err)
	}
	if err := publishFiles(directory, append([]publicationFile(nil), files...), os.Rename); err == nil {
		t.Fatal("publishFiles ignored an active publisher lock")
	}
	if err := releaseLock(); err != nil {
		t.Fatal(err)
	}

	renameCalls := 0
	injectedRename := func(oldPath, newPath string) error {
		renameCalls++
		if renameCalls > 1 {
			if _, err := os.Lstat(files[2].target); !os.IsNotExist(err) {
				t.Fatalf("checksum commit marker remained visible during publication: %v", err)
			}
		}
		if renameCalls == 5 {
			return errors.New("injected ZIP publication failure")
		}
		return os.Rename(oldPath, newPath)
	}
	if err := publishFiles(directory, files, injectedRename); err == nil {
		t.Fatal("publishFiles succeeded after an injected rename failure")
	}
	for index, name := range []string{"release.tar.gz", "release.zip", "SHA256SUMS.txt"} {
		assertFileContents(t, files[index].target, "old "+name+"\n")
	}
	if _, err := os.Lstat(filepath.Join(directory, ".releasepack.lock")); !os.IsNotExist(err) {
		t.Fatalf("publisher lock was not removed: %v", err)
	}
	for _, path := range walkFiles(t, directory) {
		if strings.Contains(path, ".releasepack-backup-") {
			t.Fatalf("successful rollback retained backup path %q", path)
		}
	}
}

func TestScriptsUseReleasePackAllowlist(t *testing.T) {
	root := filepath.Clean(filepath.Join("..", ".."))
	packageScript := string(mustReadFile(t, filepath.Join(root, "scripts", "package_release.sh")))
	if !strings.Contains(packageScript, "go run ./cmd/releasepack archive") {
		t.Fatal("package_release.sh does not use the allowlisted archive builder")
	}
	for _, forbidden := range []string{"rglob(", "MacPowerLab_v1.0.0", `tar --no-xattrs -czf`} {
		if strings.Contains(packageScript, forbidden) {
			t.Fatalf("package_release.sh retains recursive or hard-coded packaging fragment %q", forbidden)
		}
	}

	appScript := string(mustReadFile(t, filepath.Join(root, "scripts", "build_swiftui_app.sh")))
	if !strings.Contains(appScript, "go run ./cmd/releasepack stage --profile app") {
		t.Fatal("build_swiftui_app.sh does not use the allowlisted app-resource stager")
	}
	if !strings.Contains(appScript, `--architecture "$APP_ARCHITECTURE"`) {
		t.Fatal("build_swiftui_app.sh does not pass its normalized app architecture to staging")
	}
	if strings.Contains(appScript, "cp -R") {
		t.Fatal("build_swiftui_app.sh still recursively copies resource trees")
	}
}

func newReleaseFixture(t *testing.T) string {
	t.Helper()
	root := filepath.Join(t.TempDir(), "checkout-with-an-arbitrary-name")
	if err := os.Mkdir(root, 0o755); err != nil {
		t.Fatal(err)
	}
	runGit(t, root, "init", "-q")
	tracked := map[string]string{
		".gitignore":               "legacy/__pycache__/\nlegacy/logs/\n*.token\n",
		"README.md":                "indexed contents\n",
		"contracts/v1/schema.json": "{}\n",
		"deleted.txt":              "deleted after indexing\n",
		"legacy/tool.py":           "print('tracked')\n",
		"native/cpu_stress.c":      "int main(void) { return 0; }\n",
	}
	for path, contents := range tracked {
		writeFixtureFile(t, filepath.Join(root, filepath.FromSlash(path)), contents, 0o644)
	}
	runGit(t, root, "add", ".")
	writeFixtureFile(t, filepath.Join(root, "README.md"), "working-tree contents\n", 0o644)
	if err := os.Remove(filepath.Join(root, "deleted.txt")); err != nil {
		t.Fatal(err)
	}

	decoys := map[string]string{
		"api.token":                            "root secret\n",
		"bin/native/unexpected":                "unexpected binary\n",
		"contracts/private.json":               "private contract\n",
		"legacy/__pycache__/tool.cpython.pyc":  "bytecode secret\n",
		"legacy/api.token":                     "legacy token\n",
		"legacy/logs/private.csv":              "private log\n",
		"legacy/untracked.py":                  "untracked source\n",
		"native/untracked.c":                   "untracked native source\n",
		filepath.Join(".git", "private-local"): "git private state\n",
	}
	for path, contents := range decoys {
		writeFixtureFile(t, filepath.Join(root, filepath.FromSlash(path)), contents, 0o600)
	}
	for _, path := range []string{
		"bin/linux-amd64/macpowerlab",
		"bin/darwin-arm64/macpowerlab",
		"bin/darwin-amd64/macpowerlab",
	} {
		writeFixtureFile(t, filepath.Join(root, filepath.FromSlash(path)), path+"\n", 0o755)
	}
	for _, path := range []string{
		"bin/macpowerlab",
		"bin/native/cpu_stress",
		"bin/native/memory_stress",
		"bin/native/gpu_stress",
	} {
		writeFixtureBytes(t, filepath.Join(root, filepath.FromSlash(path)), fixtureMachO(t), 0o755)
	}
	return root
}

func runGit(t *testing.T, root string, arguments ...string) {
	t.Helper()
	arguments = append([]string{"-C", root}, arguments...)
	if output, err := exec.Command("git", arguments...).CombinedOutput(); err != nil {
		t.Fatalf("git %s: %v: %s", strings.Join(arguments, " "), err, output)
	}
}

func writeFixtureFile(t *testing.T, path, contents string, mode fs.FileMode) {
	t.Helper()
	writeFixtureBytes(t, path, []byte(contents), mode)
}

func writeFixtureBytes(t *testing.T, path string, contents []byte, mode fs.FileMode) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, contents, mode); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(path, mode); err != nil {
		t.Fatal(err)
	}
}

func fixtureMachO(t *testing.T) []byte {
	t.Helper()
	return fixtureMachOFor(t, testAppArchitecture, 14<<16)
}

func fixtureMachOFor(t *testing.T, architecture string, minimum uint32) []byte {
	t.Helper()
	cpu := macho.CpuAmd64
	if architecture == "arm64" {
		cpu = macho.CpuArm64
	} else if architecture != "amd64" {
		t.Fatalf("unsupported fixture architecture %s", architecture)
	}
	buffer := new(bytes.Buffer)
	for _, value := range []uint32{
		macho.Magic64,
		uint32(cpu),
		0,
		uint32(macho.TypeExec),
		2,
		96,
		0,
		0,
		0x19,
		72,
	} {
		if err := binary.Write(buffer, binary.LittleEndian, value); err != nil {
			t.Fatal(err)
		}
	}
	var name [16]byte
	copy(name[:], "__TEXT")
	if err := binary.Write(buffer, binary.LittleEndian, name); err != nil {
		t.Fatal(err)
	}
	for _, value := range []uint64{0, 4096, 0, 128} {
		if err := binary.Write(buffer, binary.LittleEndian, value); err != nil {
			t.Fatal(err)
		}
	}
	for _, value := range []uint32{5, 5, 0, 0} {
		if err := binary.Write(buffer, binary.LittleEndian, value); err != nil {
			t.Fatal(err)
		}
	}
	for _, value := range []uint32{0x32, 24, 1, minimum, 27 << 16, 0} {
		if err := binary.Write(buffer, binary.LittleEndian, value); err != nil {
			t.Fatal(err)
		}
	}
	return buffer.Bytes()
}

func assertPaths(t *testing.T, root string, files []File, want []string) {
	t.Helper()
	gotFiles := make([]string, len(files))
	for index, file := range files {
		gotFiles[index] = file.Path
	}
	if !reflect.DeepEqual(gotFiles, want) {
		t.Fatalf("staged file list = %q; want %q", gotFiles, want)
	}
	gotTree := walkFiles(t, root)
	if !reflect.DeepEqual(gotTree, want) {
		t.Fatalf("staged tree = %q; want %q", gotTree, want)
	}
}

func walkFiles(t *testing.T, root string) []string {
	t.Helper()
	var paths []string
	if err := filepath.WalkDir(root, func(path string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if entry.IsDir() {
			return nil
		}
		relative, err := filepath.Rel(root, path)
		if err != nil {
			return err
		}
		paths = append(paths, filepath.ToSlash(relative))
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	sort.Strings(paths)
	return paths
}

func assertFileContents(t *testing.T, path, want string) {
	t.Helper()
	if got := string(mustReadFile(t, path)); got != want {
		t.Fatalf("%s contents = %q; want %q", path, got, want)
	}
}

func mustReadFile(t *testing.T, path string) []byte {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return data
}

func readZip(t *testing.T, path string) map[string][]byte {
	t.Helper()
	reader, err := zip.OpenReader(path)
	if err != nil {
		t.Fatal(err)
	}
	defer reader.Close()
	files := make(map[string][]byte, len(reader.File))
	for _, entry := range reader.File {
		file, err := entry.Open()
		if err != nil {
			t.Fatal(err)
		}
		data, readErr := io.ReadAll(file)
		closeErr := file.Close()
		if err := errorsJoin(readErr, closeErr); err != nil {
			t.Fatal(err)
		}
		files[entry.Name] = data
	}
	return files
}

func readTarGzip(t *testing.T, path string) map[string][]byte {
	t.Helper()
	file, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer file.Close()
	gzipReader, err := gzip.NewReader(file)
	if err != nil {
		t.Fatal(err)
	}
	defer gzipReader.Close()
	reader := tar.NewReader(gzipReader)
	files := make(map[string][]byte)
	for {
		header, err := reader.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			t.Fatal(err)
		}
		data, err := io.ReadAll(reader)
		if err != nil {
			t.Fatal(err)
		}
		files[header.Name] = data
	}
	return files
}

func assertArchivePaths(t *testing.T, kind string, files map[string][]byte, want []string) {
	t.Helper()
	got := make([]string, 0, len(files))
	for path := range files {
		got = append(got, path)
	}
	sort.Strings(got)
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("%s paths = %q; want %q", kind, got, want)
	}
}

func errorsJoin(errs ...error) error {
	for _, err := range errs {
		if err != nil {
			return err
		}
	}
	return nil
}
