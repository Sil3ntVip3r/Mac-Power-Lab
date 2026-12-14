package benchmark

import (
	"context"
	"crypto/sha256"
	"errors"
	"os"
	"os/exec"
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

func TestNativeWorkloadStatus(t *testing.T) {
	for _, kind := range []string{"cpu", "gpu"} {
		t.Run(kind, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
			defer cancel()
			bin := t.TempDir() + "/fake"
			args := []string{"-I../../native", "-o", bin}
			if kind == "gpu" {
				args = append(args, "-fobjc-arc", "-framework", "Foundation", "testdata/gpu.m")
			} else {
				args = append(args, "testdata/cpu.c")
			}
			if out, err := exec.CommandContext(ctx, "/usr/bin/clang", args...).CombinedOutput(); err != nil {
				t.Fatalf("%v: %s", err, out)
			}
			for _, mode := range []string{"-1", "-2", "-15", "0", "2"} {
				if kind == "gpu" && mode == "0" {
					continue
				}
				t.Run(mode, func(t *testing.T) {
					profile := "3"
					if kind == "gpu" {
						profile = "high"
					}
					cmd := exec.CommandContext(ctx, bin, "1", profile, mode)
					out, err := cmd.CombinedOutput()
					failure := mode == "0" || mode == "2"
					running := "0"
					if mode == "-1" {
						running = "1"
					}
					count := "3"
					if failure {
						count = mode
					}
					want := "created=" + count + " joined=" + count + " running=" + running
					diag := "Failed to create thread " + mode
					if kind == "gpu" {
						want = "submitted=3 waited=3 running=" + running
						diag = "GPU command error: injected"
						completed := "3"
						if failure {
							completed = "2"
						}
						if !strings.Contains(string(out), "Done. GPU command buffers completed: "+completed+"\n") {
							t.Errorf("incorrect count: %s", out)
						}
					}
					if cmd.ProcessState == nil || cmd.ProcessState.ExitCode() < 0 || (err != nil) != failure || !strings.Contains(string(out), want) || (failure && !strings.Contains(string(out), diag)) {
						t.Fatalf("exit %v want %s: %s", err, want, out)
					}
				})
			}
		})
	}
}

func TestMemoryAdmissionNative(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	bin := t.TempDir() + "/fake"
	if out, err := exec.CommandContext(ctx, "/usr/bin/clang", "-I../../native", "testdata/memory.c", "-o", bin).CombinedOutput(); err != nil {
		t.Fatalf("%v: %s", err, out)
	}
	for _, seconds := range []string{"-1", "0.5", "1s", "NaN", "inf", "1e999", "86401"} {
		cmd := exec.CommandContext(ctx, bin, seconds, "128")
		out, err := cmd.CombinedOutput()
		if err == nil || cmd.ProcessState == nil || cmd.ProcessState.ExitCode() != 1 || strings.Contains(string(out), "allocation=") {
			t.Errorf("invalid seconds %q: %v %s", seconds, err, out)
		}
	}
	for _, arg := range []string{"64", "1", "127", "-1", "-0", "", "128x", " 128", "128.5", "262145", "17592186044416", "18446744073709551616"} {
		cmd := exec.CommandContext(ctx, bin, "1", arg)
		out, err := cmd.CombinedOutput()
		if err == nil || cmd.ProcessState == nil || cmd.ProcessState.ExitCode() != 1 || strings.Contains(string(out), "allocation=") {
			t.Errorf("invalid %q: %v %s", arg, err, out)
		}
	}
	for arg, want := range map[string]string{"0": "2147483648", "128": "134217728", "4096": "4294967296", "262144": "274877906944", "": "2147483648"} {
		args := []string{"1.5"}
		if arg != "" {
			args = append(args, arg)
		}
		out, err := exec.CommandContext(ctx, bin, args...).CombinedOutput()
		if err != nil || !strings.Contains(string(out), "allocation="+want+"\n") {
			t.Errorf("%q: %v %s", arg, err, out)
		}
	}
}
