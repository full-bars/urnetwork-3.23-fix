//go:build !unix

package urnettools

import "github.com/spf13/cobra"

func newRootToolCmd() *cobra.Command {
	return &cobra.Command{Use: "__root-tool", Hidden: true, RunE: func(*cobra.Command, []string) error { return nil }}
}
