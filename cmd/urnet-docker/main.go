// Command urnet-docker is the docker-container variant of urnet-tools.
//
// It manages URnetwork providers deployed as docker containers: discovery
// reads each container's in-container JWT to identify the account, targeting
// works by container name / network name, and provider-internal operations
// are delegated to the container's own urnet-tools via docker exec. Keeping
// this separate from urnet-tools makes it unambiguous which deployment kind
// each tool controls (process/systemd vs container).
package main

import (
	"fmt"
	"os"
	"strings"

	"github.com/urnetwork/connect/internal/urnettools"
)

// Version is stamped at release build time (-X main.Version=...). Keep the
// var: release.yml's ldflags require it.
var Version = "dev"

func main() {
	urnettools.ToolVersion = Version
	if err := urnettools.RunDocker(argsForInvocation(os.Args[0], os.Args[1:])); err != nil {
		// a scripted exit carries only a code, so it has nothing to print
		if err.Error() != "" {
			fmt.Fprintf(os.Stderr, "urnet-docker: %v\n", err)
		}
		if s, ok := err.(urnettools.StatusBriefExit); ok {
			os.Exit(s.ExitCode())
		}
		os.Exit(1)
	}
}

// argsForInvocation maps the installer links urtop and urlogs to commands.
// It reads the invocation name because os.Executable follows the link.
func argsForInvocation(argv0 string, args []string) []string {
	// Split on both separators by hand because filepath.Base only knows the
	// host separator and Windows paths must behave the same in tests.
	name := argv0
	if i := strings.LastIndexAny(name, `/\`); i >= 0 {
		name = name[i+1:]
	}
	name = strings.TrimSuffix(strings.ToLower(name), ".exe")
	switch name {
	case "urtop":
		return append([]string{"top"}, args...)
	case "urlogs":
		return append([]string{"logs"}, args...)
	}
	return append([]string{}, args...)
}
