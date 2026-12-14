// Package nativebin validates macOS executables bundled as native workloads.
package nativebin

import (
	"debug/macho"
	"errors"
	"fmt"
	"os"
	"strconv"
	"strings"
)

const maxExecutableSize = int64(512 << 20)

const (
	loadCommandVersionMinMacOSX macho.LoadCmd = 0x24
	loadCommandBuildVersion     macho.LoadCmd = 0x32
	buildPlatformMacOS          uint32        = 1
)

// ValidateMachOExecutable requires a regular, executable Mach-O image with a
// runnable slice for the requested Go architecture.
func ValidateMachOExecutable(path, architecture, maximumMinimumMacOS string) error {
	wantCPU, err := cpuForArchitecture(architecture)
	if err != nil {
		return err
	}
	maximumMinimum, err := encodeVersion(maximumMinimumMacOS)
	if err != nil {
		return fmt.Errorf("invalid maximum macOS minimum %q: %w", maximumMinimumMacOS, err)
	}

	initial, err := os.Lstat(path)
	if err != nil {
		return err
	}
	if !initial.Mode().IsRegular() {
		return errors.New("not a regular file")
	}
	if initial.Mode().Perm()&0o111 == 0 {
		return errors.New("not executable")
	}
	if initial.Size() == 0 {
		return errors.New("empty executable")
	}
	if initial.Size() > maxExecutableSize {
		return fmt.Errorf("executable exceeds %d-byte limit", maxExecutableSize)
	}

	file, err := os.Open(path)
	if err != nil {
		return err
	}
	defer file.Close()
	opened, err := file.Stat()
	if err != nil {
		return err
	}
	if !opened.Mode().IsRegular() || !os.SameFile(initial, opened) {
		return errors.New("executable identity changed while opened")
	}

	fat, fatErr := macho.NewFatFile(file)
	if fatErr == nil {
		for _, image := range fat.Arches {
			if image.Cpu != wantCPU {
				continue
			}
			return validateImage(image.File, wantCPU, maximumMinimum)
		}
		return fmt.Errorf("universal executable has no %s slice", architecture)
	}
	if !errors.Is(fatErr, macho.ErrNotFat) {
		return fmt.Errorf("invalid Mach-O executable: %w", fatErr)
	}

	thin, err := macho.NewFile(file)
	if err != nil {
		return fmt.Errorf("invalid Mach-O executable: %w", err)
	}
	return validateImage(thin, wantCPU, maximumMinimum)
}

func cpuForArchitecture(architecture string) (macho.Cpu, error) {
	switch architecture {
	case "arm64":
		return macho.CpuArm64, nil
	case "amd64":
		return macho.CpuAmd64, nil
	default:
		return 0, fmt.Errorf("unsupported macOS architecture %q", architecture)
	}
}

func validateImage(file *macho.File, wantCPU macho.Cpu, maximumMinimum uint32) error {
	if file.Cpu != wantCPU {
		return fmt.Errorf("Mach-O CPU is %s, want %s", file.Cpu, wantCPU)
	}
	if file.Type != macho.TypeExec {
		return fmt.Errorf("Mach-O type is %s, want executable", file.Type)
	}
	text := file.Segment("__TEXT")
	if text == nil || text.Filesz == 0 {
		return errors.New("Mach-O executable has no nonempty __TEXT segment")
	}
	minimum, err := macOSMinimum(file)
	if err != nil {
		return err
	}
	if minimum > maximumMinimum {
		return fmt.Errorf(
			"Mach-O minimum macOS is %s, exceeds supported %s",
			formatVersion(minimum),
			formatVersion(maximumMinimum),
		)
	}
	return nil
}

func macOSMinimum(file *macho.File) (uint32, error) {
	var minimum uint32
	found := false
	for _, load := range file.Loads {
		raw := load.Raw()
		if len(raw) < 8 {
			return 0, errors.New("Mach-O contains a truncated load command")
		}
		command := macho.LoadCmd(file.ByteOrder.Uint32(raw[:4]))
		var candidate uint32
		switch command {
		case loadCommandBuildVersion:
			if len(raw) < 24 {
				return 0, errors.New("Mach-O contains a truncated build-version command")
			}
			if file.ByteOrder.Uint32(raw[8:12]) != buildPlatformMacOS {
				continue
			}
			candidate = file.ByteOrder.Uint32(raw[12:16])
		case loadCommandVersionMinMacOSX:
			if len(raw) < 16 {
				return 0, errors.New("Mach-O contains a truncated macOS-version command")
			}
			candidate = file.ByteOrder.Uint32(raw[8:12])
		default:
			continue
		}
		if found && minimum != candidate {
			return 0, errors.New("Mach-O contains conflicting minimum macOS versions")
		}
		minimum, found = candidate, true
	}
	if !found {
		return 0, errors.New("Mach-O executable has no macOS minimum-version command")
	}
	return minimum, nil
}

func encodeVersion(value string) (uint32, error) {
	parts := strings.Split(value, ".")
	if len(parts) < 1 || len(parts) > 3 {
		return 0, errors.New("version must contain one to three numeric components")
	}
	components := [3]uint64{}
	for index, part := range parts {
		if part == "" {
			return 0, errors.New("version contains an empty component")
		}
		component, err := strconv.ParseUint(part, 10, 16)
		if err != nil {
			return 0, errors.New("version contains a nonnumeric component")
		}
		components[index] = component
	}
	if components[1] > 255 || components[2] > 255 {
		return 0, errors.New("minor and patch components must not exceed 255")
	}
	return uint32(components[0]<<16 | components[1]<<8 | components[2]), nil
}

func formatVersion(value uint32) string {
	major := value >> 16
	minor := value >> 8 & 0xff
	patch := value & 0xff
	if patch == 0 {
		return fmt.Sprintf("%d.%d", major, minor)
	}
	return fmt.Sprintf("%d.%d.%d", major, minor, patch)
}
