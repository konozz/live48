package cmd

import (
	"fmt"
	"os"

	"github.com/spf13/cobra"
)

var cfgFile string

var rootCmd = &cobra.Command{
	Use:   "live48",
	Short: "live48 is a CLI application",
	Long:  "live48 is a CLI application built with Cobra.",
	Run: func(cmd *cobra.Command, args []string) {
		fmt.Fprintln(cmd.OutOrStdout(), "live48")
	},
}

// Execute runs the root command.
func Execute() {
	rootCmd.SetArgs(normalizeArgs(os.Args[1:]))
	if err := rootCmd.Execute(); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}

func init() {
	rootCmd.PersistentFlags().StringVar(&outputDirFlag, "output-dir", "", "download parent (default: LIVE48_OUTPUT_DIR or ~/Downloads)")
	rootCmd.PersistentFlags().StringVar(&cfgFile, "config", "", "config file")
}

func normalizeArgs(args []string) []string {
	normalized := make([]string, len(args))
	copy(normalized, args)
	for i, arg := range normalized {
		if arg == "-test" {
			normalized[i] = "--test"
		}
	}
	return normalized
}
