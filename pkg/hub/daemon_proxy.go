package hub

import (
	"context"
	"os"

	"github.com/yookoala/golemmus/pkg/config"
	"github.com/yookoala/golemmus/pkg/proxy"
)

// applyDaemonProxyConfig gives the daemon's loaded config the provider-proxy
// wiring the client hub path used to do itself: the --proxy-url /
// --proxy-api-key flags (or their env fallbacks, or the config file's own
// proxy_url) replace the config file's providers with the proxy-supplied ones
// through proxy.FetchConfig, keeping the file's database and session
// sections. A daemon without proxy settings keeps its loaded config as-is.
func applyDaemonProxyConfig(ctx context.Context, cfg *config.Config, proxyURL, proxyAPIKey string) (*config.Config, error) {
	if proxyURL == "" {
		proxyURL = os.Getenv("GOLEMMUS_PROXY_URL")
	}
	if proxyAPIKey == "" {
		proxyAPIKey = os.Getenv("GOLEMMUS_PROXY_API_KEY")
	}
	if cfg != nil {
		if proxyURL == "" {
			proxyURL = cfg.ProxyURL
		}
		if proxyAPIKey == "" {
			proxyAPIKey = cfg.APIKey
		}
	}
	if proxyURL == "" {
		return cfg, nil
	}
	proxyConfig, err := proxy.FetchConfig(ctx, nil, proxyURL, proxyAPIKey)
	if err != nil {
		return nil, err
	}
	if cfg == nil {
		return proxyConfig, nil
	}
	proxyConfig.Database = cfg.Database
	proxyConfig.Session = cfg.Session
	return proxyConfig, nil
}
