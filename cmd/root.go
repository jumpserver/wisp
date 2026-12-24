package cmd

import (
	"fmt"
	"net"
	"path/filepath"
	"time"

	"github.com/spf13/cobra"

	"github.com/jumpserver/wisp/cmd/common"
	"github.com/jumpserver/wisp/cmd/impl"
	"github.com/jumpserver/wisp/pkg/config"
	"github.com/jumpserver/wisp/pkg/logger"
	"github.com/jumpserver/wisp/pkg/process"
)

var (
	cfgFile string
)

func init() {
	rootCmd.PersistentFlags().StringVar(&cfgFile, "config", "config.yml", "config file")
}

func initConfig() {
	config.Setup(cfgFile)
}

func initLogger() {
	conf := config.Get()
	logFilePath := filepath.Join(conf.LogFolderPath, "wisp.log")
	logger.Setup(conf.LogLevel, logFilePath)
}

var rootCmd = &cobra.Command{
	Use:   "wisp",
	Short: "wisp is a grpc server to proxy JumpServer HTTP APIs",
	Long:  `A grpc server make easy to work with JumpServer HTTP APIs.`,
	RunE: func(cmd *cobra.Command, args []string) error {
		cmd.SilenceUsage, cmd.SilenceErrors = true, true
		initConfig()
		initLogger()
		conf := config.Get()
		addr := net.JoinHostPort(conf.BindHost, conf.BindPort)
		apiClient := common.MustJMService(&conf)
		cfg, err := apiClient.GetTerminalConfig()
		if err != nil {
			return fmt.Errorf("get terminal config: %w", err)
		}
		uploader := common.NewUploader(apiClient, &cfg)
		{
			uploader.Start()
			defer uploader.Stop()
		}
		beat := common.NewBeatService(apiClient, conf.DataFolderPath)
		{
			go beat.KeepHeartBeat()
			go beat.KeepCheckTokens()
		}
		ctx := common.GetSignalCtx()
		grpcImplSrv := impl.NewJMServer(apiClient, uploader, beat, conf.ForwardBindHost)
		srv := NewServer(addr, grpcImplSrv)
		{
			go RunServer(ctx, srv)
			time.Sleep(time.Second)
		}
		if conf.ExecuteProgram != "" {
			logger.Infof("start subprocess: %s", conf.ExecuteProgram)
			// Return child errors only after pending RPCs and the uploader drain.
			err = process.NewContext(ctx, conf.RootPath, conf.ExecuteProgram).Start()
			srv.Stop()
		}
		srv.Wait()
		return err
	}}

func Execute() {
	if err := rootCmd.Execute(); err != nil {
		logger.Fatal(err)
	}
}
