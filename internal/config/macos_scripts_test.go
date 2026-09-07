package config

import (
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

func TestMacSecurityScriptsAreProjectScoped(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Unix paths")
	}
	root := filepath.Clean(filepath.Join("..", ".."))
	paths := []string{
		filepath.Join(root, "scripts", "prepare_macos_security.sh"),
		filepath.Join(root, "scripts", "build_macos.sh"),
		filepath.Join(root, "scripts", "build_swiftui_app.sh"),
	}
	for _, path := range paths {
		data, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		text := string(data)
		if strings.Contains(text, "spctl --master-disable") || strings.Contains(text, "spctl --global-disable") {
			t.Fatalf("%s disables Gatekeeper globally", path)
		}
	}
}

func TestBuildMacOSHasExecutionSmokeTest(t *testing.T) {
	root := filepath.Clean(filepath.Join("..", ".."))
	data, err := os.ReadFile(filepath.Join(root, "scripts", "build_macos.sh"))
	if err != nil {
		t.Fatal(err)
	}
	text := string(data)
	for _, required := range []string{"codesign --force --sign -", "./bin/macpowerlab version", "com.apple.quarantine"} {
		if !strings.Contains(text, required) {
			t.Fatalf("build_macos.sh missing %q", required)
		}
	}
}

func TestBuildGoSelectsHostNativeDefaultBinary(t *testing.T) {
	root := filepath.Clean(filepath.Join("..", ".."))
	buildScriptPath := filepath.Join(root, "scripts", "build_go.sh")
	buildScript, err := os.ReadFile(buildScriptPath)
	if err != nil {
		t.Fatal(err)
	}
	text := string(buildScript)
	for _, required := range []string{
		"Darwin:arm64",
		"Darwin:x86_64",
		"Linux:x86_64|Linux:amd64",
		"No host-native macpowerlab binary was built",
	} {
		if !strings.Contains(text, required) {
			t.Fatalf("build_go.sh missing host-binary selection %q", required)
		}
	}
	if strings.Contains(text, "cp bin/linux-amd64/macpowerlab bin/macpowerlab 2>/dev/null || true") {
		t.Fatal("build_go.sh still silently selects the Linux binary for every host")
	}

	zsh, err := exec.LookPath("zsh")
	if err != nil {
		t.Skip("zsh is required to exercise build_go.sh")
	}
	libScript, err := os.ReadFile(filepath.Join(root, "scripts", "lib.sh"))
	if err != nil {
		t.Fatal(err)
	}

	tests := []struct {
		name      string
		hostOS    string
		hostArch  string
		want      string
		wantError bool
	}{
		{name: "Apple Silicon", hostOS: "Darwin", hostArch: "arm64", want: "darwin-arm64"},
		{name: "Intel Mac", hostOS: "Darwin", hostArch: "x86_64", want: "darwin-amd64"},
		{name: "Linux AMD64", hostOS: "Linux", hostArch: "x86_64", want: "linux-amd64"},
		{name: "unsupported host", hostOS: "Linux", hostArch: "aarch64", wantError: true},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			fixture := t.TempDir()
			scriptDir := filepath.Join(fixture, "scripts")
			fakeBin := filepath.Join(fixture, "fake-bin")
			if err := os.MkdirAll(scriptDir, 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.MkdirAll(fakeBin, 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(scriptDir, "build_go.sh"), buildScript, 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(scriptDir, "lib.sh"), libScript, 0o755); err != nil {
				t.Fatal(err)
			}

			fakeGo := `#!/bin/sh
set -eu
output=
while [ "$#" -gt 0 ]; do
  if [ "$1" = "-o" ]; then
    shift
    output=$1
    break
  fi
  shift
done
[ -n "$output" ]
mkdir -p "$(dirname "$output")"
printf '%s-%s\n' "${GOOS:-}" "${GOARCH:-}" > "$output"
chmod +x "$output"
`
			if err := os.WriteFile(filepath.Join(fakeBin, "go"), []byte(fakeGo), 0o755); err != nil {
				t.Fatal(err)
			}
			fakeUname := `#!/bin/sh
set -eu
case "${1:-}" in
  -s) printf '%s\n' "$MPL_TEST_UNAME_S" ;;
  -m) printf '%s\n' "$MPL_TEST_UNAME_M" ;;
  *) exit 64 ;;
esac
`
			if err := os.WriteFile(filepath.Join(fakeBin, "uname"), []byte(fakeUname), 0o755); err != nil {
				t.Fatal(err)
			}

			command := exec.Command(zsh, filepath.Join(scriptDir, "build_go.sh"))
			command.Dir = fixture
			command.Env = appendWithoutPath(os.Environ(),
				"PATH="+fakeBin+":/usr/bin:/bin",
				"MPL_TEST_UNAME_S="+test.hostOS,
				"MPL_TEST_UNAME_M="+test.hostArch,
			)
			output, commandErr := command.CombinedOutput()
			if test.wantError {
				if commandErr == nil {
					t.Fatalf("build_go.sh accepted unsupported host %s/%s", test.hostOS, test.hostArch)
				}
				if _, err := os.Lstat(filepath.Join(fixture, "bin", "macpowerlab")); !os.IsNotExist(err) {
					t.Fatalf("unsupported host retained a default binary: %v", err)
				}
				return
			}
			if commandErr != nil {
				t.Fatalf("build_go.sh: %v: %s", commandErr, output)
			}
			defaultBinary, err := os.ReadFile(filepath.Join(fixture, "bin", "macpowerlab"))
			if err != nil {
				t.Fatal(err)
			}
			if got := strings.TrimSpace(string(defaultBinary)); got != test.want {
				t.Fatalf("default binary marker = %q; want %q", got, test.want)
			}
		})
	}
}

func appendWithoutPath(environment []string, values ...string) []string {
	filtered := make([]string, 0, len(environment)+len(values))
	for _, value := range environment {
		if !strings.HasPrefix(value, "PATH=") && !strings.HasPrefix(value, "MPL_TEST_UNAME_") {
			filtered = append(filtered, value)
		}
	}
	return append(filtered, values...)
}

func TestDiagnoseMacOSSecurityUsesSystemLogExecutable(t *testing.T) {
	root := filepath.Clean(filepath.Join("..", ".."))
	path := filepath.Join(root, "scripts", "diagnose_macos_security.sh")
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	text := string(data)
	if !strings.Contains(text, "/usr/bin/log show ") {
		t.Fatalf("%s must invoke the macOS log executable by absolute path", path)
	}
	for _, line := range strings.Split(text, "\n") {
		if strings.HasPrefix(strings.TrimSpace(line), "log show ") {
			t.Fatalf("%s uses bare log, which zsh resolves as a shell builtin", path)
		}
	}

	t.Run("zsh resolves bare log as a builtin", func(t *testing.T) {
		if runtime.GOOS != "darwin" {
			t.Skip("zsh builtin resolution is a macOS regression check")
		}
		output, err := exec.Command("/bin/zsh", "-f", "-c", "whence -w log").CombinedOutput()
		if err != nil {
			t.Fatalf("resolve log in zsh: %v: %s", err, output)
		}
		if !strings.Contains(string(output), "builtin") {
			t.Fatalf("expected zsh to resolve bare log as a builtin, got %q", output)
		}
	})
}

func TestDiagnoseMacOSSecurityPublishesPrivateOutputWithoutFollowingTarget(t *testing.T) {
	root := filepath.Clean(filepath.Join("..", ".."))
	path := filepath.Join(root, "scripts", "diagnose_macos_security.sh")
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	text := string(data)
	for _, required := range []string{
		"umask 077",
		`[[ ! -d "$OUT" ]]`,
		`TMP_OUT=$(mktemp "$OUT_DIR/.${OUT_NAME}.XXXXXXXX")`,
		`/usr/bin/tee "$TMP_OUT"`,
		`/bin/mv -fh "$TMP_OUT" "$OUT"`,
	} {
		if !strings.Contains(text, required) {
			t.Fatalf("%s missing private-output guard %q", path, required)
		}
	}
	if strings.Contains(text, `tee "$OUT"`) {
		t.Fatalf("%s writes directly through the caller-visible target", path)
	}
}
