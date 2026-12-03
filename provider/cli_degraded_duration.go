package main

import (
	"slices"
	"strings"

	"github.com/docopt/docopt-go"
)

// liftDegradedDuration turns `proxy remove-dead --degraded=<duration>` into the
// bare flag and returns the duration. docopt-go cannot take a value on a flag
// declared as --degraded[=<duration>], so the documented spelling would be
// refused. Every other command line is returned unchanged.
func liftDegradedDuration(args []string) ([]string, string) {
	if !slices.Contains(args, "proxy") || !slices.Contains(args, "remove-dead") {
		return args, ""
	}
	out := slices.Clone(args)
	duration := ""
	for i, arg := range out {
		// Everything after -- is a literal argument for the command being
		// run, so it is left exactly as it is.
		if arg == "--" {
			break
		}
		if value, ok := strings.CutPrefix(arg, "--degraded="); ok && value != "" {
			out[i] = "--degraded"
			duration = value
		}
	}
	return out, duration
}

// restoreDegradedDuration puts the lifted duration back into the options.
func restoreDegradedDuration(opts docopt.Opts, duration string) {
	if duration != "" {
		opts["--degraded"] = duration
	}
}

// parseProviderArgs parses the provider command line, lifting the documented
// `--degraded=<duration>` spelling of `proxy remove-dead` out before docopt
// sees it and putting the value back into the options afterwards.
func parseProviderArgs(usage string, argv []string) (docopt.Opts, error) {
	args, degradedDuration := liftDegradedDuration(argv)
	opts, err := docopt.ParseArgs(usage, args, RequireVersion())
	if err != nil {
		return nil, err
	}
	restoreDegradedDuration(opts, degradedDuration)
	return opts, nil
}
