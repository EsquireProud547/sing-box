//go:build linux

package main

import (
	"github.com/sagernet/sing-box/experimental/naraboxroot"
	"github.com/sagernet/sing-box/log"

	"github.com/spf13/cobra"
)

var (
	naraboxConfigFile         string
	naraboxReloadFifo         string
	naraboxFallbackConfigFile string
	naraboxBaseDir            string
	naraboxWorkingDir         string
	naraboxTempDir            string
	naraboxUID                int
	naraboxGID                int
	naraboxLogMaxLines        int
	naraboxPIDFile            string
	naraboxStderrLog          string
	naraboxOOMKillerEnabled   bool
	naraboxOOMKillerDisabled  bool
	naraboxOOMMemoryLimit     uint64
	naraboxBlockIPv6Data      bool
)

var commandNaraboxRoot = &cobra.Command{
	Use:              "narabox-root",
	Short:            "Run sing-box as NaraBox root TUN daemon",
	Hidden:           true,
	PersistentPreRun: func(*cobra.Command, []string) {},
	Run: func(cmd *cobra.Command, args []string) {
		configPath := naraboxConfigFile
		explicitFlag := naraboxConfigFile != "" || cmd.Flags().Changed("config-file")
		if !explicitFlag && cmd.Flags().Changed("config") && len(configPaths) > 0 {
			configPath = configPaths[0]
		}
		err := naraboxroot.Run(naraboxroot.Options{
			ConfigFile:         configPath,
			ReloadFifo:         naraboxReloadFifo,
			FallbackConfigFile: naraboxFallbackConfigFile,
			BaseDir:            naraboxBaseDir,
			WorkingDir:         naraboxWorkingDir,
			TempDir:            naraboxTempDir,
			UID:                naraboxUID,
			GID:                naraboxGID,
			LogMaxLines:        naraboxLogMaxLines,
			PIDFile:            naraboxPIDFile,
			StderrLog:          naraboxStderrLog,
			OOMKillerEnabled:   naraboxOOMKillerEnabled,
			OOMKillerDisabled:  naraboxOOMKillerDisabled,
			OOMMemoryLimit:     naraboxOOMMemoryLimit,
			BlockIPv6Data:      naraboxBlockIPv6Data,
		})
		if err != nil {
			log.Fatal(err)
		}
	},
}

func init() {
	commandNaraboxRoot.Flags().StringVar(&naraboxConfigFile, "config-file", "", "path to compiled sing-box JSON configuration")
	commandNaraboxRoot.Flags().StringVar(&naraboxReloadFifo, "reload-fifo", "", "optional FIFO path for zero-disk reload config delivery")
	commandNaraboxRoot.Flags().StringVar(&naraboxFallbackConfigFile, "fallback-config-file", "", "optional ephemeral fallback file when reload FIFO is unavailable")
	commandNaraboxRoot.Flags().StringVar(&naraboxBaseDir, "base-dir", "", "base directory for command.sock")
	commandNaraboxRoot.Flags().StringVar(&naraboxWorkingDir, "working-dir", "", "working directory for cache and rule-sets")
	commandNaraboxRoot.Flags().StringVar(&naraboxTempDir, "temp-dir", "", "temporary directory")
	commandNaraboxRoot.Flags().IntVar(&naraboxUID, "uid", -1, "target Android app UID for socket and cache ownership")
	commandNaraboxRoot.Flags().IntVar(&naraboxGID, "gid", -1, "target Android app GID for socket and cache ownership")
	commandNaraboxRoot.Flags().IntVar(&naraboxLogMaxLines, "log-max-lines", 3000, "maximum retained log lines")
	commandNaraboxRoot.Flags().StringVar(&naraboxPIDFile, "pid-file", "", "optional PID file path")
	commandNaraboxRoot.Flags().StringVar(&naraboxStderrLog, "stderr-log", "", "optional stderr/stdout log file path opened safely with O_NOFOLLOW")
	commandNaraboxRoot.Flags().BoolVar(&naraboxOOMKillerEnabled, "oom-killer-enabled", false, "enable sing-box OOM killer and memory pressure hooks")
	commandNaraboxRoot.Flags().BoolVar(&naraboxOOMKillerDisabled, "oom-killer-disabled", false, "keep OOM monitor/pressure active without killing")
	commandNaraboxRoot.Flags().Uint64Var(&naraboxOOMMemoryLimit, "oom-memory-limit", 0, "optional OOM memory limit in bytes")
	commandNaraboxRoot.Flags().BoolVar(&naraboxBlockIPv6Data, "block-ipv6-data", false, "block non-DNS IPv6 outbound traffic when IPv6 TUN is disabled")
	mainCommand.AddCommand(commandNaraboxRoot)
}
