package main

import (
	"flag"
	"fmt"
	"os"

	"github.com/Sil3ntVip3r/Mac-Power-Lab/internal/releasepack"
)

func main() {
	if err := run(os.Args[1:]); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}

func run(arguments []string) error {
	if len(arguments) == 1 {
		switch arguments[0] {
		case "version":
			fmt.Println(releasepack.Version())
			return nil
		case "minimum-macos":
			fmt.Println(releasepack.MinimumMacOS())
			return nil
		}
	}
	if len(arguments) == 0 {
		return usageError()
	}
	switch arguments[0] {
	case "stage":
		flags := flag.NewFlagSet("stage", flag.ContinueOnError)
		root := flags.String("root", "", "source tree root")
		destination := flags.String("destination", "", "fresh staging destination")
		profile := flags.String("profile", "", "source or app")
		architecture := flags.String("architecture", "", "app target architecture: arm64 or amd64")
		if err := flags.Parse(arguments[1:]); err != nil {
			return err
		}
		if flags.NArg() != 0 || *root == "" || *destination == "" || (*profile == string(releasepack.AppProfile) && *architecture == "") {
			return usageError()
		}
		_, err := releasepack.Stage(*root, *destination, releasepack.Profile(*profile), *architecture)
		return err
	case "archive":
		flags := flag.NewFlagSet("archive", flag.ContinueOnError)
		root := flags.String("root", "", "source tree root")
		output := flags.String("output", "", "archive output directory")
		if err := flags.Parse(arguments[1:]); err != nil {
			return err
		}
		if flags.NArg() != 0 || *root == "" || *output == "" {
			return usageError()
		}
		result, err := releasepack.CreateArchives(*root, *output)
		if err == nil {
			fmt.Printf("Release archives written to %s (%s).\n", *output, result.Name)
		}
		return err
	default:
		return usageError()
	}
}

func usageError() error {
	return fmt.Errorf("usage: releasepack version | minimum-macos | stage --profile app --architecture arm64|amd64 --root DIR --destination DIR | stage --profile source --root DIR --destination DIR | archive --root DIR --output DIR")
}
