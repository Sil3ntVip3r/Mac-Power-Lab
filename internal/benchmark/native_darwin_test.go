package benchmark

import (
	"context"
	"crypto/sha256"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"
)

func TestEnsureNativeRejectsExecutablePlaceholders(t *testing.T) {
	binDir := t.TempDir()
	for _, name := range nativeWorkloadNames {
		path := filepath.Join(binDir, name)
		if err := os.WriteFile(path, nil, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(path, 0o755); err != nil {
			t.Fatal(err)
		}
	}

	err := EnsureNative(context.Background(), filepath.Join(t.TempDir(), "missing-sources"), binDir)
	if err == nil || !strings.Contains(err.Error(), "invalid prebuilt native workloads") {
		t.Fatalf("EnsureNative error = %v; want invalid-prebuilt failure", err)
	}
	for _, name := range nativeWorkloadNames {
		info, err := os.Stat(filepath.Join(binDir, name))
		if err != nil {
			t.Fatal(err)
		}
		if info.Size() != 0 {
			t.Fatalf("%s placeholder was mutated", name)
		}
	}
}

func TestEnsureNativeAcceptsCurrentArchitecturePrebuiltWithoutMutation(t *testing.T) {
	executable, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(executable)
	if err != nil {
		t.Fatal(err)
	}
	wantDigest := sha256.Sum256(data)
	binDir := t.TempDir()
	for _, name := range nativeWorkloadNames {
		path := filepath.Join(binDir, name)
		if err := os.WriteFile(path, data, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(path, 0o755); err != nil {
			t.Fatal(err)
		}
	}

	if err := EnsureNative(context.Background(), filepath.Join(t.TempDir(), "missing-sources"), binDir); err != nil {
		t.Fatal(err)
	}
	for _, name := range nativeWorkloadNames {
		got, err := os.ReadFile(filepath.Join(binDir, name))
		if err != nil {
			t.Fatal(err)
		}
		if gotDigest := sha256.Sum256(got); gotDigest != wantDigest {
			t.Fatalf("%s prebuilt workload was mutated", name)
		}
	}
}

func TestBuildNativeDoesNotTreatPrebuiltFilesAsBuildSuccess(t *testing.T) {
	executable, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(executable)
	if err != nil {
		t.Fatal(err)
	}
	binDir := t.TempDir()
	for _, name := range nativeWorkloadNames {
		path := filepath.Join(binDir, name)
		if err := os.WriteFile(path, data, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(path, 0o755); err != nil {
			t.Fatal(err)
		}
	}

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := BuildNative(ctx, filepath.Join(t.TempDir(), "missing-sources"), binDir); err == nil {
		t.Fatal("BuildNative accepted prebuilt files instead of forcing compilation")
	}
}

func TestBuildNativeCompileFailurePreservesExistingSet(t *testing.T) {
	executable, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(executable)
	if err != nil {
		t.Fatal(err)
	}
	binDir := filepath.Join(t.TempDir(), "native-bin")
	if err := os.Mkdir(binDir, 0o755); err != nil {
		t.Fatal(err)
	}
	wantDigests := make(map[string][sha256.Size]byte, len(nativeWorkloadNames))
	for _, name := range nativeWorkloadNames {
		path := filepath.Join(binDir, name)
		if err := os.WriteFile(path, data, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(path, 0o755); err != nil {
			t.Fatal(err)
		}
		wantDigests[name] = sha256.Sum256(data)
	}

	nativeDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(nativeDir, "cpu_stress.c"), []byte("int main(void) { return 0; }\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(nativeDir, "memory_stress.c"), []byte("int main(void) { return 0; }\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if err := BuildNative(ctx, nativeDir, binDir); err == nil {
		t.Fatal("BuildNative succeeded without the GPU source")
	}
	for _, name := range nativeWorkloadNames {
		got, err := os.ReadFile(filepath.Join(binDir, name))
		if err != nil {
			t.Fatal(err)
		}
		if digest := sha256.Sum256(got); digest != wantDigests[name] {
			t.Fatalf("%s changed after a staged compilation failure", name)
		}
	}
}

func TestPublishNativeWorkloadsRollsBackRenameFailure(t *testing.T) {
	parent := t.TempDir()
	binDir := filepath.Join(parent, "native")
	stagingDir := filepath.Join(parent, "staging")
	if err := os.Mkdir(binDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(stagingDir, 0o755); err != nil {
		t.Fatal(err)
	}
	want := make(map[string][]byte, len(nativeWorkloadNames))
	for _, name := range nativeWorkloadNames {
		want[name] = []byte("old-" + name)
		if err := os.WriteFile(filepath.Join(binDir, name), want[name], 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(stagingDir, name), []byte("new-"+name), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	binInfo, err := os.Lstat(binDir)
	if err != nil {
		t.Fatal(err)
	}
	renameCalls := 0
	injectedRename := func(oldPath, newPath string) error {
		renameCalls++
		if renameCalls == 5 {
			return errors.New("injected publication failure")
		}
		return os.Rename(oldPath, newPath)
	}
	if err := publishNativeWorkloads(binDir, stagingDir, binInfo, injectedRename); err == nil {
		t.Fatal("publishNativeWorkloads ignored an injected rename failure")
	}
	for _, name := range nativeWorkloadNames {
		got, err := os.ReadFile(filepath.Join(binDir, name))
		if err != nil {
			t.Fatal(err)
		}
		if !reflect.DeepEqual(got, want[name]) {
			t.Fatalf("%s contents after rollback = %q; want %q", name, got, want[name])
		}
	}
	entries, err := os.ReadDir(parent)
	if err != nil {
		t.Fatal(err)
	}
	for _, entry := range entries {
		if strings.HasPrefix(entry.Name(), ".native-backup-") {
			t.Fatalf("rollback retained backup directory %q", entry.Name())
		}
	}
}
