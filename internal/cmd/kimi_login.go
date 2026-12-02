package cmd

import (
	"context"
	"fmt"

	"github.com/rune-oai/t3code-proxy/internal/config"
	sdkAuth "github.com/rune-oai/t3code-proxy/sdk/auth"
	log "github.com/sirupsen/logrus"
)

// DoKimiLogin triggers the OAuth device flow for Kimi (Moonshot AI) and saves tokens.
// It initiates the device flow authentication, displays the verification URL for the user,
// and waits for authorization before saving the tokens.
//
// Parameters:
//   - cfg: The application configuration containing proxy and auth directory settings
//   - options: Login options including browser behavior settings
func DoKimiLogin(cfg *config.Config, options *LoginOptions) int {
	return doKimiLoginWithProvider(cfg, options, "kimi", "Kimi")
}

// DoKimiAILogin triggers the OAuth device flow for Kimi.ai (Moonshot AI) and saves tokens.
//
// Parameters:
//   - cfg: The application configuration containing proxy and auth directory settings
//   - options: Login options including browser behavior settings
func DoKimiAILogin(cfg *config.Config, options *LoginOptions) int {
	return doKimiLoginWithProvider(cfg, options, "kimi-ai", "Kimi.ai")
}

func doKimiLoginWithProvider(cfg *config.Config, options *LoginOptions, provider string, displayName string) int {
	if options == nil {
		options = &LoginOptions{}
	}

	manager := newAuthManager()
	authOpts := &sdkAuth.LoginOptions{
		NoBrowser: options.NoBrowser,
		Metadata:  map[string]string{},
		Prompt:    options.Prompt,
		ProxyURL:  options.ProxyURL,
	}

	record, savedPath, err := manager.Login(context.Background(), provider, cfg, authOpts)
	if err != nil {
		log.Errorf("%s authentication failed: %v", displayName, err)
		return 1
	}

	if savedPath != "" {
		fmt.Printf("Authentication saved to %s\n", savedPath)
	}
	if record != nil && record.Label != "" {
		fmt.Printf("Authenticated as %s\n", record.Label)
	}
	fmt.Printf("%s authentication successful!\n", displayName)
	return 0
}
