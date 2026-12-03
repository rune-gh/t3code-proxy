package cliproxy

import (
	"github.com/rune-oai/t3code-proxy/internal/config"
	"github.com/rune-oai/t3code-proxy/internal/home"
	"github.com/rune-oai/t3code-proxy/internal/kvstore"
	log "github.com/sirupsen/logrus"
)

func (s *Service) applyKVStoreConfig(cfg *config.Config) {
	if s == nil {
		if errShutdown := kvstore.ShutdownLocal(); errShutdown != nil {
			log.Errorf("failed to shutdown local kv store: %v", errShutdown)
		}
		return
	}
	s.kvStoreManaged.Store(true)
	if cfg == nil || cfg.Home.Enabled || home.Current() != nil || cfg.KVStore.Disabled {
		if s.coreManager != nil {
			s.coreManager.SetSessionAffinityPersistenceEnabled(false)
		}
		if errShutdown := kvstore.ShutdownLocal(); errShutdown != nil {
			log.Errorf("failed to shutdown local kv store: %v", errShutdown)
		}
		return
	}
	if errConfigure := kvstore.ConfigureLocal(true, cfg.EffectiveKVStorePath()); errConfigure != nil {
		if s.coreManager != nil {
			s.coreManager.SetSessionAffinityPersistenceEnabled(false)
		}
		return
	}
	if s.coreManager != nil {
		s.coreManager.SetSessionAffinityPersistenceEnabled(true)
	}
}

func (s *Service) shutdownKVStore() error {
	if s == nil {
		return nil
	}
	if s.coreManager != nil {
		s.coreManager.CloseSessionAffinityPersistence()
	}
	s.kvStoreManaged.Store(false)
	return kvstore.ShutdownLocal()
}
