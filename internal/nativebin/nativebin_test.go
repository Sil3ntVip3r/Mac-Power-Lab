package nativebin

import (
	"bytes"
	"debug/macho"
	"encoding/binary"
	"os"
	"path/filepath"
	"runtime"
	"testing"
)

func TestValidateMachOExecutable(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Unix executable modes and symlinks")
	}

	t.Run("thin executable", func(t *testing.T) {
		path := writeMachOFixture(t, thinMachO(t, macho.CpuArm64, macho.TypeExec, true))
		if err := ValidateMachOExecutable(path, "arm64", "14.0"); err != nil {
			t.Fatal(err)
		}
	})

	t.Run("universal executable", func(t *testing.T) {
		path := writeMachOFixture(t, fatMachO(t,
			thinMachO(t, macho.CpuArm64, macho.TypeExec, true),
			thinMachO(t, macho.CpuAmd64, macho.TypeExec, true),
		))
		for _, architecture := range []string{"arm64", "amd64"} {
			if err := ValidateMachOExecutable(path, architecture, "14.0"); err != nil {
				t.Fatalf("%s: %v", architecture, err)
			}
		}
	})

	tests := []struct {
		name         string
		data         []byte
		mode         os.FileMode
		architecture string
	}{
		{name: "empty", mode: 0o755, architecture: "arm64"},
		{name: "text", data: []byte("not a binary\n"), mode: 0o755, architecture: "arm64"},
		{name: "not executable", data: thinMachO(t, macho.CpuArm64, macho.TypeExec, true), mode: 0o644, architecture: "arm64"},
		{name: "wrong architecture", data: thinMachO(t, macho.CpuAmd64, macho.TypeExec, true), mode: 0o755, architecture: "arm64"},
		{name: "wrong file type", data: thinMachO(t, macho.CpuArm64, macho.TypeDylib, true), mode: 0o755, architecture: "arm64"},
		{name: "missing text segment", data: thinMachO(t, macho.CpuArm64, macho.TypeExec, false), mode: 0o755, architecture: "arm64"},
		{name: "missing minimum version", data: thinMachOWithMinimum(t, macho.CpuArm64, macho.TypeExec, true, 0, false), mode: 0o755, architecture: "arm64"},
		{name: "minimum version too new", data: thinMachOWithMinimum(t, macho.CpuArm64, macho.TypeExec, true, 27<<16, true), mode: 0o755, architecture: "arm64"},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "workload")
			if err := os.WriteFile(path, test.data, test.mode); err != nil {
				t.Fatal(err)
			}
			if err := os.Chmod(path, test.mode); err != nil {
				t.Fatal(err)
			}
			if err := ValidateMachOExecutable(path, test.architecture, "14.0"); err == nil {
				t.Fatal("validation unexpectedly succeeded")
			}
		})
	}

	t.Run("symlink", func(t *testing.T) {
		target := writeMachOFixture(t, thinMachO(t, macho.CpuArm64, macho.TypeExec, true))
		link := filepath.Join(t.TempDir(), "workload")
		if err := os.Symlink(target, link); err != nil {
			t.Fatal(err)
		}
		if err := ValidateMachOExecutable(link, "arm64", "14.0"); err == nil {
			t.Fatal("validation accepted a symlink")
		}
	})

	if err := ValidateMachOExecutable(writeMachOFixture(t, thinMachO(t, macho.CpuArm64, macho.TypeExec, true)), "mips64", "14.0"); err == nil {
		t.Fatal("validation accepted an unsupported architecture")
	}
	if err := ValidateMachOExecutable(writeMachOFixture(t, thinMachO(t, macho.CpuArm64, macho.TypeExec, true)), "arm64", "not-a-version"); err == nil {
		t.Fatal("validation accepted an invalid maximum macOS version")
	}
}

func writeMachOFixture(t *testing.T, data []byte) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "workload")
	if err := os.WriteFile(path, data, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(path, 0o755); err != nil {
		t.Fatal(err)
	}
	return path
}

func thinMachO(t *testing.T, cpu macho.Cpu, fileType macho.Type, withText bool) []byte {
	t.Helper()
	return thinMachOWithMinimum(t, cpu, fileType, withText, 14<<16, true)
}

func thinMachOWithMinimum(
	t *testing.T,
	cpu macho.Cpu,
	fileType macho.Type,
	withText bool,
	minimum uint32,
	withMinimum bool,
) []byte {
	t.Helper()
	buffer := new(bytes.Buffer)
	ncmd, commandBytes := uint32(0), uint32(0)
	if withText {
		ncmd++
		commandBytes += 72
	}
	if withMinimum {
		ncmd++
		commandBytes += 24
	}
	values := []uint32{
		macho.Magic64,
		uint32(cpu),
		0,
		uint32(fileType),
		ncmd,
		commandBytes,
		0,
		0,
	}
	for _, value := range values {
		if err := binary.Write(buffer, binary.LittleEndian, value); err != nil {
			t.Fatal(err)
		}
	}
	if withText {
		for _, value := range []uint32{0x19, 72} {
			if err := binary.Write(buffer, binary.LittleEndian, value); err != nil {
				t.Fatal(err)
			}
		}
		var name [16]byte
		copy(name[:], "__TEXT")
		if err := binary.Write(buffer, binary.LittleEndian, name); err != nil {
			t.Fatal(err)
		}
		fileSize := uint64(32 + commandBytes)
		for _, value := range []uint64{0, 4096, 0, fileSize} {
			if err := binary.Write(buffer, binary.LittleEndian, value); err != nil {
				t.Fatal(err)
			}
		}
		for _, value := range []uint32{5, 5, 0, 0} {
			if err := binary.Write(buffer, binary.LittleEndian, value); err != nil {
				t.Fatal(err)
			}
		}
	}
	if withMinimum {
		for _, value := range []uint32{0x32, 24, 1, minimum, 27 << 16, 0} {
			if err := binary.Write(buffer, binary.LittleEndian, value); err != nil {
				t.Fatal(err)
			}
		}
	}
	return buffer.Bytes()
}

func fatMachO(t *testing.T, images ...[]byte) []byte {
	t.Helper()
	if len(images) != 2 {
		t.Fatalf("fat fixture requires two images, got %d", len(images))
	}
	const firstOffset = 4096
	secondOffset := firstOffset + 4096
	result := make([]byte, secondOffset+len(images[1]))
	buffer := bytes.NewBuffer(result[:0])
	for _, value := range []uint32{macho.MagicFat, uint32(len(images))} {
		if err := binary.Write(buffer, binary.BigEndian, value); err != nil {
			t.Fatal(err)
		}
	}
	arches := []struct {
		cpu    macho.Cpu
		offset int
		size   int
	}{
		{cpu: macho.CpuArm64, offset: firstOffset, size: len(images[0])},
		{cpu: macho.CpuAmd64, offset: secondOffset, size: len(images[1])},
	}
	for _, arch := range arches {
		for _, value := range []uint32{uint32(arch.cpu), 0, uint32(arch.offset), uint32(arch.size), 12} {
			if err := binary.Write(buffer, binary.BigEndian, value); err != nil {
				t.Fatal(err)
			}
		}
	}
	copy(result[firstOffset:], images[0])
	copy(result[secondOffset:], images[1])
	return result
}
