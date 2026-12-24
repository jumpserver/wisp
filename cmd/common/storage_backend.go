package common

import (
	"github.com/jumpserver/koko/sdk-go/model"
	"github.com/jumpserver/koko/sdk-go/service"
	"github.com/jumpserver/koko/sdk-go/storage"
)

func NewCommandBackend(apiClient *service.JMService, cfg *model.TerminalConfig) storage.CommandStorage {
	return storage.NewCommandStorage(apiClient, cfg)
}

func NewReplayBackend(apiClient *service.JMService, cfg *model.ReplayConfig) storage.ReplayStorage {
	return storage.NewReplayStorage(apiClient, *cfg)
}
