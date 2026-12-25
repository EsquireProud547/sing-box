//go:build linux

package main

import (
	"github.com/sagernet/sing-box/experimental/naraboxroot"
	"github.com/sagernet/sing-box/log"

	"github.com/spf13/cobra"
)

var (
	naraboxConfigFile        string
	naraboxBaseDir           string
	naraboxWorkingDir        string
	naraboxTempDir           string
	naraboxUID               int
	naraboxGID               int
	naraboxLogMaxLines       int
	naraboxPIDFile           string
	naraboxOOMKillerEnabled  bool
	naraboxOOMKillerDisabled bool
	naraboxOOMMemoryLimit    uint64
)

var commandNaraboxRoot = &cobra.Command{
	Use:    "narabox-root",
	Short:  "Run sing-box as NaraBox root TUN daemon",
	Hidden: true,
	Run: func(cmd *cobra.Command, args []string) {
		configPath := naraboxConfigFile
		explicitFlag := naraboxConfigFile != "" || cmd.Flags().Changed("config-file")
		if !explicitFlag && cmd.Flags().Changed("config") && len(configPaths) > 0 {
			configPath = configPaths[0]
		}
		err := naraboxroot.Run(naraboxroot.Options{
			ConfigFile:        configPath,
			BaseDir:           naraboxBaseDir,
			WorkingDir:        naraboxWorkingDir,
			TempDir:           naraboxTempDir,
			UID:               naraboxUID,
			GID:               naraboxGID,
			LogMaxLines:       naraboxLogMaxLines,
			PIDFile:           naraboxPIDFile,
			OOMKillerEnabled:  naraboxOOMKillerEnabled,
			OOMKillerDisabled: naraboxOOMKillerDisabled,
			OOMMemoryLimit:    naraboxOOMMemoryLimit,
		})
		if err != nil {
			log.Fatal(err)
		}
	},
}

func init() {
	commandNaraboxRoot.Flags().StringVar(&naraboxConfigFile, "config-file", "", "path to compiled sing-box JSON configuration")
	commandNaraboxRoot.Flags().StringVar(&naraboxBaseDir, "base-dir", "", "base directory for command.sock")
	commandNaraboxRoot.Flags().StringVar(&naraboxWorkingDir, "working-dir", "", "working directory for cache and rule-sets")
	commandNaraboxRoot.Flags().StringVar(&naraboxTempDir, "temp-dir", "", "temporary directory")
	commandNaraboxRoot.Flags().IntVar(&naraboxUID, "uid", -1, "target Android app UID for socket and cache ownership")
	commandNaraboxRoot.Flags().IntVar(&naraboxGID, "gid", -1, "target Android app GID for socket and cache ownership")
	commandNaraboxRoot.Flags().IntVar(&naraboxLogMaxLines, "log-max-lines", 3000, "maximum retained log lines")
	commandNaraboxRoot.Flags().StringVar(&naraboxPIDFile, "pid-file", "", "optional PID file path")
	commandNaraboxRoot.Flags().BoolVar(&naraboxOOMKillerEnabled, "oom-killer-enabled", false, "enable sing-box OOM killer and memory pressure hooks")
	commandNaraboxRoot.Flags().BoolVar(&naraboxOOMKillerDisabled, "oom-killer-disabled", false, "keep OOM monitor/pressure active without killing")
	commandNaraboxRoot.Flags().Uint64Var(&naraboxOOMMemoryLimit, "oom-memory-limit", 0, "optional OOM memory limit in bytes")
	mainCommand.AddCommand(commandNaraboxRoot)
}
